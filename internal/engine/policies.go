package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"optid/internal/config"
	"optid/internal/metrics"
	"optid/internal/settings"
)

// Input is everything a policy may consult.
type Input struct {
	Root     string
	Cfg      *config.Config
	Sample   *metrics.Sample
	Procs    func() []metrics.Proc // scans on demand
	Get      func(target string) (string, error)
	Workload string
	// RunDelays snapshots CPU waiting of threads outside the given processes.
	RunDelays func(skip func(name string) bool) map[int]metrics.RunDelay
}

// policy proposes changes when its resource is under sustained pressure.
// No changes means ineligible; the reason explains either outcome.
type policy struct {
	name string
	res  int
	cfg  *config.Policy
	plan func(*Input) (changes []settings.Change, reason string)
	// yield lists processes made to give way. System-wide PSI cannot show the
	// benefit, since they wait instead, so everyone else's waiting is measured.
	yield []string
}

func policies(c *config.Config) []policy {
	p := &c.Policies
	return []policy{
		{"swappiness", metrics.Mem, &p.Swappiness.Policy, planSwappiness, nil},
		{"page_cluster", metrics.Mem, &p.PageCluster, planPageCluster, nil},
		{"governor", metrics.CPU, &p.Governor.Policy, planGovernor, nil},
		{"nice", metrics.CPU, &p.Nice.Policy, planNice, p.Nice.Processes},
		{"io_priority", metrics.IO, &p.IOPriority.Policy, planIOPriority, nil},
		{"cgroup_memory", metrics.Mem, &p.CgroupMemory.Policy, planCgroup, nil},
	}
}

func planSwappiness(in *Input) ([]settings.Change, string) {
	const target = "sysctl:vm.swappiness"
	s := in.Sample
	if !s.ZramOnly() {
		return nil, "swap is absent or disk-backed; favouring it would add disk I/O"
	}
	cur, err := in.Get(target)
	if err != nil {
		return nil, err.Error()
	}
	n, _ := strconv.Atoi(cur)
	want := in.Cfg.Policies.Swappiness.Target
	switch {
	case n >= want:
		return nil, fmt.Sprintf("swappiness is already %d", n)
	case s.Pressure[metrics.CPU].Some.Avg10 > in.Cfg.Thresholds.CPU:
		return nil, "CPU is contended and zram compression costs CPU"
	case s.Rates.RefaultFile <= s.Rates.RefaultAnon:
		return nil, "file refaults do not dominate, so swapping more would not help"
	}
	return []settings.Change{{Target: target, Value: strconv.Itoa(want)}},
		fmt.Sprintf("file pages are refaulting (%.0f/s, anonymous %.0f/s) while swap is cheap zram", s.Rates.RefaultFile, s.Rates.RefaultAnon)
}

func planPageCluster(in *Input) ([]settings.Change, string) {
	const target = "sysctl:vm.page-cluster"
	if !in.Sample.ZramOnly() {
		return nil, "swap is absent or disk-backed, where readahead helps"
	}
	cur, err := in.Get(target)
	if err != nil {
		return nil, err.Error()
	}
	if cur == "0" {
		return nil, "swap readahead is already off"
	}
	if in.Sample.Rates.SwapInPages < 50 {
		return nil, "little is being swapped in"
	}
	return []settings.Change{{Target: target, Value: "0"}},
		fmt.Sprintf("swapping in %.0f pages/s from zram, which has no seek cost to amortise", in.Sample.Rates.SwapInPages)
}

func planGovernor(in *Input) ([]settings.Change, string) {
	want := in.Cfg.Policies.Governor.Target
	s := in.Sample
	if s.TempC >= in.Cfg.Thresholds.TemperatureC-10 || s.Throttles > 0 {
		return nil, "CPU is near its thermal limit"
	}
	dirs, _ := filepath.Glob(in.Root + "/sys/devices/system/cpu/cpufreq/policy*")
	var out []settings.Change
	for _, d := range dirs {
		t := "governor:" + filepath.Base(d)
		if cur, err := in.Get(t); err == nil && cur != want {
			out = append(out, settings.Change{Target: t, Value: want})
		}
	}
	if len(out) == 0 {
		return nil, "no CPU needs or supports a switch to governor " + want
	}
	return out, fmt.Sprintf("sustained CPU contention at %.0f°C with thermal headroom", s.TempC)
}

const maxTasks = 512

// tasks proposes value for every thread of the configured processes, because
// Linux priorities are per thread.
func tasks(in *Input, kind string, cfg *config.ProcessPolicy, value string, worse func(cur int) bool) []settings.Change {
	var out []settings.Change
	for _, p := range in.Procs() {
		if p.PID == 1 || p.PID == os.Getpid() || !config.Match(cfg.Processes, p.Name) || config.Match(in.Cfg.Exclude, p.Name) {
			continue
		}
		for _, t := range metrics.Threads(in.Root, p.PID) {
			if t.Policy != 0 && t.Policy != 3 {
				continue
			}
			target := fmt.Sprintf("%s:%d/%d/%d", kind, p.PID, t.TID, t.Start)
			cur, err := in.Get(target)
			if err != nil {
				continue
			}
			if n, err := strconv.Atoi(cur); err == nil && worse(n) {
				out = append(out, settings.Change{Target: target, Value: value})
			}
			if len(out) == maxTasks {
				return out
			}
		}
	}
	return out
}

func planNice(in *Input) ([]settings.Change, string) {
	c := &in.Cfg.Policies.Nice
	out := tasks(in, "nice", c, strconv.Itoa(c.Level), func(n int) bool { return n < c.Level })
	if len(out) == 0 {
		return nil, "no configured background process is running at normal priority"
	}
	return out, fmt.Sprintf("CPU contention; %d configured background threads can yield", len(out))
}

func planIOPriority(in *Input) ([]settings.Change, string) {
	// Only these schedulers honour I/O priority; elsewhere it would be placebo.
	var busy *metrics.Disk
	for i := range in.Sample.Disks {
		if d := &in.Sample.Disks[i]; busy == nil || d.UtilPercent > busy.UtilPercent {
			busy = d
		}
	}
	if busy == nil || (busy.Scheduler != "bfq" && busy.Scheduler != "mq-deadline") {
		return nil, "the busiest disk's I/O scheduler ignores priorities"
	}
	c := &in.Cfg.Policies.IOPriority
	out := tasks(in, "ioprio", c, settings.IOPriority(c.Level), func(n int) bool {
		class := n >> 13
		return class == 0 || (class == 2 && n&7 < c.Level)
	})
	if len(out) == 0 {
		return nil, "no configured background process is running at normal I/O priority"
	}
	return out, fmt.Sprintf("%s (%s) is contended; %d configured background threads can yield", busy.Name, busy.Kind, len(out))
}

func planCgroup(in *Input) ([]settings.Change, string) {
	if _, err := os.Stat(in.Root + "/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return nil, "cgroup v2 is not mounted at /sys/fs/cgroup"
	}
	var out []settings.Change
	for _, g := range in.Cfg.Policies.CgroupMemory.Groups {
		use, err := os.ReadFile(in.Root + "/sys/fs/cgroup/" + g.Path + "/memory.current")
		if err != nil {
			continue
		}
		// Squeeze by at most a tenth: a sudden large cut stalls the group.
		limit := g.HighMiB << 20
		n, _ := strconv.ParseUint(string(use[:max(0, len(use)-1)]), 10, 64)
		if n <= limit {
			continue
		}
		page := uint64(os.Getpagesize())
		limit = max(limit, n/10*9) / page * page
		out = append(out, settings.Change{Target: "memory.high:" + g.Path, Value: strconv.FormatUint(limit, 10)})
	}
	if len(out) == 0 {
		return nil, "no configured cgroup exceeds its soft limit"
	}
	return out, fmt.Sprintf("memory pressure; %d configured cgroups exceed their soft limit", len(out))
}
