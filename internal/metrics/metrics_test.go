package metrics

import (
	"os"
	"path/filepath"
	"testing"
)

func put(t *testing.T, root, name, data string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPressure(t *testing.T) {
	var p Pressure
	parsePressure([]byte("some avg10=1.50 avg60=2.00 avg300=0.25 total=123\nfull avg10=0.50 avg60=0.00 avg300=0.00 total=45\n"), &p)
	if !p.Available || p.Some != (Stall{1.5, 2, 0.25, 123}) || p.Full.TotalUS != 45 {
		t.Fatalf("%+v", p)
	}
	parsePressure([]byte("some avg10=1.00 avg60=0.00 avg300=0.00 total=9\n"), &p) // old kernels: no cpu full
	if p.Full != (Stall{}) || p.Some.TotalUS != 9 {
		t.Fatalf("%+v", p)
	}
	parsePressure([]byte("garbage"), &p)
	if p.Available {
		t.Fatal("garbage accepted")
	}
}

func TestPIDStat(t *testing.T) {
	const tail = " S 1 1 1 0 -1 4194304 5 0 7 0 11 13 0 0 20 0 3 0 999 1000 250 0 0 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0"
	s, ok := parsePIDStat([]byte("42 (a) b (c))" + tail + " 0 0"))
	if !ok || string(s.comm) != "a) b (c)" || s.ticks != 24 || s.major != 7 || s.start != 999 || s.rssPages != 250 || s.policy != 0 || s.kernel {
		t.Fatalf("%v %+v", ok, s)
	}
	for _, bad := range []string{"", "42", "42 (x) S 1", "42 )x("} {
		if _, ok := parsePIDStat([]byte(bad)); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSwaps(t *testing.T) {
	sw := parseSwaps([]byte("Filename Type Size Used Priority\n/dev/zram0 partition 1000 10 100\n"), nil)
	s := Sample{Swaps: sw}
	if len(sw) != 1 || !s.ZramOnly() || sw[0].Used != 10240 {
		t.Fatalf("%+v", sw)
	}
	s.Swaps = parseSwaps([]byte("Filename\n/dev/zram0 partition 1 0 100\n/dev/sda2 partition 1 0 -2\n"), nil)
	if s.ZramOnly() || s.Swaps[1].Priority != -2 {
		t.Fatalf("%+v", s.Swaps)
	}
	if (&Sample{}).ZramOnly() {
		t.Fatal("no swap is not zram-only")
	}
}

func TestZramSavings(t *testing.T) {
	z := Zram{Original: 856064, MemUsed: 1081344}
	if z.Saved() >= 0 || z.Ratio() >= 1 {
		t.Fatal("overhead must show as negative savings")
	}
}

func TestCollect(t *testing.T) {
	r := t.TempDir()
	put(t, r, "proc/stat", "cpu 100 0 0 100 0 0 0 0\ncpu0 100 0 0 100 0 0 0 0\nctxt 1000\nprocs_running 2\n")
	put(t, r, "proc/meminfo", "MemTotal: 1000 kB\nMemAvailable: 400 kB\nSwapTotal: 100 kB\nSwapFree: 50 kB\n")
	put(t, r, "proc/vmstat", "pswpin 0\npgfault 100\npgmajfault 10\n")
	put(t, r, "proc/diskstats", " 8 0 sda 10 0 100 50 0 0 0 0 0 100 50 0 0\n 8 1 sda1 10 0 100 50 0 0 0 0 0 100 50\n")
	put(t, r, "sys/block/sda/queue/rotational", "1\n")
	put(t, r, "sys/block/sda/queue/scheduler", "none [bfq]\n")
	put(t, r, "sys/block/zram0/mm_stat", " 4096 1024 2048 0 0 0 0 0 0\n")
	put(t, r, "sys/class/hwmon/hwmon0/name", "k10temp\n")
	put(t, r, "sys/class/hwmon/hwmon0/temp1_input", "55500\n")

	c := NewCollector(r)
	s, err := c.Collect() // no PSI, loadavg or cpufreq: must still work
	if err != nil {
		t.Fatal(err)
	}
	if s.CPUPercent != 0 || s.Pressure[Mem].Available || s.TempC != 55.5 || s.Zram.Ratio() != 2 {
		t.Fatalf("%+v", s)
	}
	if len(s.Disks) != 1 || s.Disks[0].Kind != "hdd" || s.Disks[0].Scheduler != "bfq" {
		t.Fatalf("%+v", s.Disks)
	}
	put(t, r, "proc/stat", "cpu 175 0 0 125 0 0 0 0\ncpu0 175 0 0 125 0 0 0 0\nctxt 2000\nprocs_running 2\n")
	put(t, r, "proc/vmstat", "pswpin 5\npgfault 300\npgmajfault 20\n")
	put(t, r, "proc/diskstats", " 8 0 sda 20 0 300 150 0 0 0 0 0 200 50 0 0\n")
	if s, err = c.Collect(); err != nil {
		t.Fatal(err)
	}
	if s.CPUPercent != 75 || s.PerCore[0] != 75 || s.Rates.ContextSwitch <= 0 || s.Rates.SwapInPages <= 0 {
		t.Fatalf("%+v", s)
	}
	if d := s.Disks[0]; d.ReadLatencyMS != 10 || d.ReadBps <= 0 {
		t.Fatalf("%+v", d)
	}
	// Counters going backwards must not produce huge rates.
	put(t, r, "proc/vmstat", "pswpin 0\npgfault 0\npgmajfault 0\n")
	if s, _ = c.Collect(); s.Rates.SwapInPages != 0 || s.Rates.MinorFaults != 0 {
		t.Fatalf("%+v", s.Rates)
	}
}

func TestProcesses(t *testing.T) {
	r := t.TempDir()
	put(t, r, "proc/uptime", "100.0 0\n")
	line := func(ticks string) string {
		return "42 (my app) S 1 1 1 0 -1 4194304 5 0 7 0 " + ticks + " 0 0 0 20 0 3 0 5000 1000 250 0 0 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0\n"
	}
	put(t, r, "proc/42/stat", line("2500"))
	c := NewCollector(r)
	p := c.Processes(false)
	if len(p) != 1 || p[0].Name != "my app" || p[0].CPU != 50 {
		t.Fatalf("%+v", p)
	}
	if p = c.Processes(false); p[0].CPU != 0 {
		t.Fatalf("no ticks used, got %v", p[0].CPU)
	}
	os.RemoveAll(filepath.Join(r, "proc/42"))
	if p = c.Processes(false); len(p) != 0 || len(c.procOld) != 0 {
		t.Fatal("dead process retained")
	}
}

func BenchmarkCollect(b *testing.B) {
	c := NewCollector("")
	b.ReportAllocs()
	for b.Loop() {
		c.Collect()
	}
}

func BenchmarkProcesses(b *testing.B) {
	c := NewCollector("")
	b.ReportAllocs()
	for b.Loop() {
		c.Processes(false)
	}
}

func TestWaitPercent(t *testing.T) {
	a := map[int]RunDelay{1: {0, 0}, 2: {5e9, 0}, 3: {0, 0}}
	b := map[int]RunDelay{1: {1e9, 3e9}, 2: {1, 0}} // 2 was reused, 3 exited
	if p, ok := WaitPercent(a, b); !ok || p != 75 {
		t.Fatal(p, ok)
	}
	if _, ok := WaitPercent(a, a); ok {
		t.Fatal("idle threads are not evidence")
	}
}

func TestFirstThrottle(t *testing.T) {
	r := t.TempDir()
	const count = "sys/devices/system/cpu/cpu0/thermal_throttle/core_throttle_count"
	put(t, r, count, "0\n")
	c := NewCollector(r)
	c.discover()
	c.thermal()
	put(t, r, count, "3\n")
	if c.thermal(); c.s.Throttles != 3 {
		t.Fatal(c.s.Throttles)
	}
}
