package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"optid/internal/config"
	"optid/internal/metrics"
	"optid/internal/settings"
)

// planInput is a fake host whose targets hold the given values.
func planInput(t *testing.T, values map[string]string) *Input {
	c := config.Default()
	return &Input{Root: t.TempDir(), Cfg: &c, Sample: &metrics.Sample{}, Get: func(target string) (string, error) {
		if v, ok := values[target]; ok {
			return v, nil
		}
		return "", errors.New("no such target")
	}}
}

func put(t *testing.T, in *Input, name, v string) {
	t.Helper()
	p := filepath.Join(in.Root, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(v+"\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
}

func wantPlan(t *testing.T, plan func(*Input) ([]settings.Change, string), in *Input, want ...settings.Change) {
	t.Helper()
	got, reason := plan(in)
	slices.SortFunc(got, func(a, b settings.Change) int { return strings.Compare(a.Target, b.Target) })
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v (%s)", got, want, reason)
	}
	if reason == "" {
		t.Fatal("no reason given")
	}
}

func TestPlanPageCluster(t *testing.T) {
	const target = "sysctl:vm.page-cluster"
	values := map[string]string{target: "3"}
	in := planInput(t, values)
	in.Sample.Swaps = []metrics.Swap{{Zram: true}}
	in.Sample.Rates.SwapInPages = 50
	wantPlan(t, planPageCluster, in, settings.Change{Target: target, Value: "0"})

	in.Sample.Rates.SwapInPages = 49
	wantPlan(t, planPageCluster, in)
	in.Sample.Rates.SwapInPages = 50
	in.Sample.Swaps = append(in.Sample.Swaps, metrics.Swap{})
	wantPlan(t, planPageCluster, in) // disk swap too
	in.Sample.Swaps = in.Sample.Swaps[:1]
	values[target] = "0"
	wantPlan(t, planPageCluster, in)
	delete(values, target)
	wantPlan(t, planPageCluster, in)
}

func TestPlanGovernor(t *testing.T) {
	in := planInput(t, map[string]string{"governor:policy0": "powersave", "governor:policy1": "performance"})
	for i := range 3 { // policy2 is unreadable
		put(t, in, fmt.Sprintf("sys/devices/system/cpu/cpufreq/policy%d/x", i), "")
	}
	limit := in.Cfg.Thresholds.TemperatureC - 10
	in.Sample.TempC = limit - 1
	wantPlan(t, planGovernor, in, settings.Change{Target: "governor:policy0", Value: "performance"})

	in.Sample.Throttles = 1
	wantPlan(t, planGovernor, in)
	in.Sample.Throttles, in.Sample.TempC = 0, limit
	wantPlan(t, planGovernor, in)
	in.Sample.TempC, in.Cfg.Policies.Governor.Target = 0, "powersave"
	wantPlan(t, planGovernor, in, settings.Change{Target: "governor:policy1", Value: "powersave"})
}

// taskInput has one thread per process, whose ID is its PID and start time 777.
func taskInput(t *testing.T, values map[string]string, names map[int]string) *Input {
	in := planInput(t, values)
	var procs []metrics.Proc
	for pid, name := range names {
		policy := 0
		if name == "realtime" {
			policy = 1
		}
		put(t, in, fmt.Sprintf("proc/%d/task/%d/stat", pid, pid), fmt.Sprintf(
			"%d (%s) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 777 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 %d 0", pid, name, policy))
		procs = append(procs, metrics.Proc{PID: pid, Name: name})
	}
	in.Procs = func() []metrics.Proc { return procs }
	return in
}

func TestPlanNice(t *testing.T) {
	names := map[int]string{1: "bg", 10: "bg", 11: "bg", 12: "other", 13: "bg-keep", 14: "realtime", 15: "bg", os.Getpid(): "bg"}
	values := map[string]string{}
	for pid := range names {
		values[fmt.Sprintf("nice:%d/%d/777", pid, pid)] = "0"
	}
	values["nice:11/11/777"] = "10" // already low
	delete(values, "nice:15/15/777")
	in := taskInput(t, values, names)
	in.Cfg.Policies.Nice.Processes = []string{"bg*", "realtime"}
	in.Cfg.Exclude = []string{"bg-keep"}
	wantPlan(t, planNice, in, settings.Change{Target: "nice:10/10/777", Value: "10"})

	in.Cfg.Policies.Nice.Processes = nil
	wantPlan(t, planNice, in)
}

func TestPlanNiceBounded(t *testing.T) {
	in := taskInput(t, nil, map[int]string{10: "bg"})
	stat, _ := os.ReadFile(in.Root + "/proc/10/task/10/stat")
	for i := range maxTasks + 10 {
		put(t, in, fmt.Sprintf("proc/10/task/%d/stat", 100+i), string(stat))
	}
	in.Get = func(string) (string, error) { return "0", nil }
	in.Cfg.Policies.Nice.Processes = []string{"bg"}
	if got, _ := planNice(in); len(got) != maxTasks {
		t.Fatal(len(got))
	}
}

func TestPlanIOPriority(t *testing.T) {
	values := map[string]string{
		"ioprio:10/10/777": "0",                     // none
		"ioprio:11/11/777": strconv.Itoa(2<<13 | 4), // best effort, normal
		"ioprio:12/12/777": settings.IOPriority(7),  // already low
		"ioprio:13/13/777": strconv.Itoa(1<<13 | 4), // real time
		"ioprio:14/14/777": strconv.Itoa(3 << 13),   // idle
	}
	in := taskInput(t, values, map[int]string{10: "bg", 11: "bg", 12: "bg", 13: "bg", 14: "bg"})
	in.Cfg.Policies.IOPriority.Processes = []string{"bg"}
	in.Sample.Disks = []metrics.Disk{{Scheduler: "none", UtilPercent: 10}, {Scheduler: "bfq", UtilPercent: 90}}
	low := settings.IOPriority(7)
	wantPlan(t, planIOPriority, in, settings.Change{Target: "ioprio:10/10/777", Value: low}, settings.Change{Target: "ioprio:11/11/777", Value: low})

	in.Sample.Disks[0].UtilPercent = 100 // the busiest disk decides
	wantPlan(t, planIOPriority, in)
}

func TestPlanCgroup(t *testing.T) {
	in := planInput(t, nil)
	in.Cfg.Policies.CgroupMemory.Groups = []config.Cgroup{
		{Path: "near", HighMiB: 950}, {Path: "far", HighMiB: 100}, {Path: "under", HighMiB: 1000}, {Path: "missing", HighMiB: 100}}
	for _, g := range []string{"near", "far", "under"} {
		put(t, in, "sys/fs/cgroup/"+g+"/memory.current", strconv.Itoa(1000<<20))
	}
	wantPlan(t, planCgroup, in) // no cgroup v2
	put(t, in, "sys/fs/cgroup/cgroup.controllers", "memory")
	wantPlan(t, planCgroup, in, // cut by at most a tenth
		settings.Change{Target: "memory.high:far", Value: strconv.Itoa(900 << 20)},
		settings.Change{Target: "memory.high:near", Value: strconv.Itoa(950 << 20)})
}

func TestAnalyze(t *testing.T) {
	c := config.Default()
	var h History
	if got := Analyze(&c, &h, &metrics.Sample{}, nil); got != nil {
		t.Fatal("findings on a healthy system:", got)
	}
	s := &metrics.Sample{Throttles: 2}
	for i := range s.Pressure {
		s.Pressure[i].Some.Avg10, s.Pressure[i].Full.Avg10 = 50, 50
	}
	s.Rates.SwapInPages, s.Rates.SwapOutPages = 200, 200
	s.Disks = []metrics.Disk{{Name: "sda", Kind: "hdd", ReadLatencyMS: 39}, {Name: "nvme0n1", Kind: "nvme", WriteLatencyMS: 5}}
	var got []string
	for _, f := range Analyze(&c, &h, s, []metrics.Proc{{Name: "a", RSS: 1 << 30}, {Name: "b", CPU: 90, IOBps: 2 << 20}}) {
		got = append(got, f.Kind+" "+strings.Fields(f.Detail)[0])
	}
	want := []string{"memory-contention tasks", "memory-heavy-process a", "thrashing swapping", "cpu-contention tasks", "cpu-heavy-process b",
		"thermal-throttling 2", "io-contention tasks", "slow-disk nvme0n1", "io-heavy-process b"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}
