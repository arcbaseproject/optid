// Package config loads and validates the JSON configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
)

const DefaultPath = "/etc/optid/config.json"

// All durations are whole seconds; all thresholds are PSI percentages.
type Config struct {
	DryRun     bool       `json:"dry_run"`
	LogLevel   string     `json:"log_level"`
	PSIEvents  bool       `json:"psi_events"`
	Intervals  Intervals  `json:"intervals"`
	Thresholds Thresholds `json:"thresholds"`
	Analysis   Analysis   `json:"analysis"`
	Evaluation Evaluation `json:"evaluation"`
	Policies   Policies   `json:"policies"`
	// Exclude lists process-name globs no policy may touch and no workload may match.
	Exclude []string `json:"exclude"`
	// Workloads adds profiles; one named like a built-in replaces it.
	Workloads []Workload `json:"workloads"`
	// WorkloadDwell is how long a new class must win before it is adopted.
	WorkloadDwell int `json:"workload_dwell"`
}

type Intervals struct {
	Idle        int `json:"idle"`
	Normal      int `json:"normal"`
	Intensive   int `json:"intensive"`
	ProcessScan int `json:"process_scan"`
}

type Thresholds struct {
	Memory       float64 `json:"memory"`
	CPU          float64 `json:"cpu"`
	IO           float64 `json:"io"`
	TemperatureC float64 `json:"temperature_c"`
}

type Analysis struct {
	Memory     bool `json:"memory"`
	Prediction bool `json:"prediction"`
	CPU        bool `json:"cpu"`
	IO         bool `json:"io"`
	Processes  bool `json:"processes"`
}

type Evaluation struct {
	Baseline           int     `json:"baseline"`
	Stabilize          int     `json:"stabilize"`
	Measure            int     `json:"measure"`
	ImprovementPercent float64 `json:"improvement_percent"`
	RegressionPercent  float64 `json:"regression_percent"`
	// MinChange is the absolute stall change (percentage points) below which a difference is noise.
	MinChange float64 `json:"min_change"`
	// CPUTolerance (points) and RateTolerance (%) bound workload drift between windows.
	CPUTolerance  float64 `json:"cpu_tolerance"`
	RateTolerance float64 `json:"rate_tolerance"`
	// Control trials change nothing, showing how pressure evolves on its own.
	MinControls     int     `json:"min_controls"`
	ControlFraction float64 `json:"control_fraction"`
}

type Policy struct {
	Enabled   bool     `json:"enabled"`
	Enter     float64  `json:"enter"`
	Exit      float64  `json:"exit"`
	Sustain   int      `json:"sustain"`
	Cooldown  int      `json:"cooldown"`
	Workloads []string `json:"workloads"` // empty: any
}

type SwappinessPolicy struct {
	Policy
	Target int `json:"target"`
}

type GovernorPolicy struct {
	Policy
	Target string `json:"target"`
}

type ProcessPolicy struct {
	Policy
	Processes []string `json:"processes"`
	Level     int      `json:"level"`
}

type CgroupPolicy struct {
	Policy
	Groups []Cgroup `json:"groups"`
}

type Cgroup struct {
	Path    string `json:"path"` // relative to /sys/fs/cgroup
	HighMiB uint64 `json:"high_mib"`
}

type Policies struct {
	Swappiness   SwappinessPolicy `json:"swappiness"`
	PageCluster  Policy           `json:"page_cluster"`
	Governor     GovernorPolicy   `json:"governor"`
	Nice         ProcessPolicy    `json:"nice"`
	IOPriority   ProcessPolicy    `json:"io_priority"`
	CgroupMemory CgroupPolicy     `json:"cgroup_memory"`
}

// Workload is a process-based profile. A matching busy process is only part of
// the evidence; the system-wide minimums supply the rest.
type Workload struct {
	Name          string   `json:"name"`
	Processes     []string `json:"processes"`
	MinProcessCPU float64  `json:"min_process_cpu"` // percent of one core
	MinSystemCPU  float64  `json:"min_system_cpu"`  // percent of all cores
	MinSwitchRate float64  `json:"min_switch_rate"` // context switches/s
	MinFaultRate  float64  `json:"min_fault_rate"`  // page faults/s
	Interval      int      `json:"interval"`        // polling interval, 0: intensive
}

// BaseWorkloads are the classes derived from metrics alone.
var BaseWorkloads = []string{"idle", "normal", "cpu-intensive", "memory-intensive", "io-intensive", "mixed"}

func builtinWorkloads() []Workload {
	return []Workload{
		{
			Name:          "gaming",
			Processes:     []string{"*.exe", "gamescope*", "wine64-preload*", "factorio", "dota2", "cs2", "hl2_linux", "java-minecraft"},
			MinProcessCPU: 25, MinSwitchRate: 5000,
		},
		{
			Name:          "compilation",
			Processes:     []string{"cc1", "cc1plus", "clang*", "rustc", "ld", "ld.*", "lto1*", "ninja", "make", "cargo", "compile", "link", "javac", "ghc*"},
			MinProcessCPU: 10, MinSystemCPU: 25, MinFaultRate: 5000,
		},
	}
}

func Default() Config {
	pol := func(enter, exit float64) Policy {
		return Policy{Enter: enter, Exit: exit, Sustain: 30, Cooldown: 300}
	}
	return Config{
		DryRun:        true,
		LogLevel:      "info",
		PSIEvents:     true,
		Intervals:     Intervals{Idle: 10, Normal: 5, Intensive: 2, ProcessScan: 15},
		Thresholds:    Thresholds{Memory: 5, CPU: 10, IO: 5, TemperatureC: 95},
		Analysis:      Analysis{Memory: true, Prediction: true, CPU: true, IO: true, Processes: true},
		WorkloadDwell: 15,
		Evaluation: Evaluation{
			Baseline: 30, Stabilize: 15, Measure: 30,
			ImprovementPercent: 20, RegressionPercent: 15, MinChange: 1,
			CPUTolerance: 25, RateTolerance: 75,
			MinControls: 3, ControlFraction: 0.25,
		},
		Policies: Policies{
			Swappiness:   SwappinessPolicy{pol(5, 1), 150},
			PageCluster:  pol(5, 1),
			Governor:     GovernorPolicy{pol(20, 5), "performance"},
			Nice:         ProcessPolicy{Policy: pol(20, 5), Level: 10},
			IOPriority:   ProcessPolicy{Policy: pol(10, 2), Level: 7},
			CgroupMemory: CgroupPolicy{Policy: pol(10, 2)},
		},
		Exclude: []string{"systemd*", "runit*", "runsv*", "dbus*", "Xorg", "Xwayland", "pipewire*", "wireplumber"},
	}
}

// Load reads path; an empty path means DefaultPath, falling back to defaults
// when that file does not exist.
func Load(name string) (Config, error) {
	c := Default()
	explicit := name != ""
	if !explicit {
		name = DefaultPath
	}
	f, err := os.Open(name)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return c, c.finish()
	}
	if err != nil {
		return c, err
	}
	defer f.Close()
	if os.Geteuid() == 0 {
		st, err := f.Stat()
		if err != nil {
			return c, err
		}
		if st.Mode().Perm()&0o022 != 0 {
			return c, fmt.Errorf("%s is group- or world-writable; refusing to use it as root", name)
		}
	}
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", name, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return c, fmt.Errorf("%s: unexpected data after configuration object", name)
	}
	if err := c.finish(); err != nil {
		return c, fmt.Errorf("%s: %w", name, err)
	}
	return c, nil
}

// finish merges built-in workloads and validates.
func (c *Config) finish() error {
	seen := map[string]bool{}
	for _, w := range c.Workloads {
		if w.Name == "" || seen[w.Name] || slices.Contains(BaseWorkloads, w.Name) {
			return fmt.Errorf("workloads: name %q is empty, duplicated or reserved", w.Name)
		}
		seen[w.Name] = true
	}
	for _, b := range builtinWorkloads() {
		if !seen[b.Name] {
			c.Workloads = append(c.Workloads, b)
		}
	}
	return c.validate()
}

func (c *Config) validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	num := func(name string, v, lo, hi float64) {
		if !(v >= lo && v <= hi) {
			bad("%s: %v is outside %v..%v", name, v, lo, hi)
		}
	}
	globs := func(name string, list []string) {
		for _, g := range list {
			if _, err := path.Match(g, ""); err != nil || g == "" {
				bad("%s: invalid pattern %q", name, g)
			}
		}
	}

	if !slices.Contains([]string{"debug", "info", "warn"}, c.LogLevel) {
		bad("log_level: %q is not debug, info or warn", c.LogLevel)
	}
	num("intervals.idle", float64(c.Intervals.Idle), 1, 300)
	num("intervals.normal", float64(c.Intervals.Normal), 1, 300)
	num("intervals.intensive", float64(c.Intervals.Intensive), 1, 300)
	num("intervals.process_scan", float64(c.Intervals.ProcessScan), 2, 3600)
	num("workload_dwell", float64(c.WorkloadDwell), 0, 600)
	num("thresholds.memory", c.Thresholds.Memory, 0.1, 100)
	num("thresholds.cpu", c.Thresholds.CPU, 0.1, 100)
	num("thresholds.io", c.Thresholds.IO, 0.1, 100)
	num("thresholds.temperature_c", c.Thresholds.TemperatureC, 40, 120)

	e := c.Evaluation
	num("evaluation.baseline", float64(e.Baseline), 5, 300)
	num("evaluation.stabilize", float64(e.Stabilize), 0, 300)
	num("evaluation.measure", float64(e.Measure), 5, 300)
	num("evaluation.improvement_percent", e.ImprovementPercent, 1, 100)
	num("evaluation.regression_percent", e.RegressionPercent, 1, 1000)
	num("evaluation.min_change", e.MinChange, 0.1, 100)
	num("evaluation.cpu_tolerance", e.CPUTolerance, 1, 100)
	num("evaluation.rate_tolerance", e.RateTolerance, 1, 1000)
	num("evaluation.min_controls", float64(e.MinControls), 1, 20)
	num("evaluation.control_fraction", e.ControlFraction, 0, 0.9)

	names := slices.Clone(BaseWorkloads)
	for _, w := range c.Workloads {
		names = append(names, w.Name)
		p := "workloads." + w.Name
		if len(w.Processes) == 0 {
			bad("%s: processes is empty", p)
		}
		globs(p, w.Processes)
		num(p+".min_process_cpu", w.MinProcessCPU, 0, 100000)
		num(p+".min_system_cpu", w.MinSystemCPU, 0, 100)
		num(p+".min_switch_rate", w.MinSwitchRate, 0, 1e9)
		num(p+".min_fault_rate", w.MinFaultRate, 0, 1e9)
		num(p+".interval", float64(w.Interval), 0, 300)
	}
	globs("exclude", c.Exclude)

	P := &c.Policies
	for _, x := range []struct {
		name string
		p    *Policy
	}{
		{"swappiness", &P.Swappiness.Policy}, {"page_cluster", &P.PageCluster},
		{"governor", &P.Governor.Policy}, {"nice", &P.Nice.Policy},
		{"io_priority", &P.IOPriority.Policy}, {"cgroup_memory", &P.CgroupMemory.Policy},
	} {
		n := "policies." + x.name
		num(n+".enter", x.p.Enter, 0.1, 100)
		num(n+".exit", x.p.Exit, 0, 100)
		if x.p.Exit >= x.p.Enter {
			bad("%s: exit must be below enter", n)
		}
		num(n+".sustain", float64(x.p.Sustain), 1, 3600)
		num(n+".cooldown", float64(x.p.Cooldown), 10, 86400)
		for _, w := range x.p.Workloads {
			if !slices.Contains(names, w) {
				bad("%s: unknown workload %q", n, w)
			}
		}
	}
	num("policies.swappiness.target", float64(P.Swappiness.Target), 0, 200)
	if !slices.Contains([]string{"performance", "schedutil", "ondemand", "conservative", "powersave"}, P.Governor.Target) {
		bad("policies.governor.target: unsupported governor %q", P.Governor.Target)
	}
	globs("policies.nice.processes", P.Nice.Processes)
	globs("policies.io_priority.processes", P.IOPriority.Processes)
	num("policies.nice.level", float64(P.Nice.Level), 1, 19)
	num("policies.io_priority.level", float64(P.IOPriority.Level), 5, 7)
	if P.Nice.Enabled && len(P.Nice.Processes) == 0 {
		bad("policies.nice: enabled but processes is empty")
	}
	if P.IOPriority.Enabled && len(P.IOPriority.Processes) == 0 {
		bad("policies.io_priority: enabled but processes is empty")
	}
	if P.CgroupMemory.Enabled && len(P.CgroupMemory.Groups) == 0 {
		bad("policies.cgroup_memory: enabled but groups is empty")
	}
	for _, g := range P.CgroupMemory.Groups {
		if !filepath.IsLocal(g.Path) || filepath.Clean(g.Path) != g.Path || g.Path == "." {
			bad("policies.cgroup_memory: path %q must be a clean path relative to /sys/fs/cgroup", g.Path)
		}
		num("policies.cgroup_memory high_mib", float64(g.HighMiB), 64, 1<<24)
	}
	return errors.Join(errs...)
}

// Match reports whether name matches any glob.
func Match(globs []string, name string) bool {
	for _, g := range globs {
		if ok, _ := path.Match(g, name); ok {
			return true
		}
	}
	return false
}
