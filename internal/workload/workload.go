// Package workload classifies what the system is doing.
package workload

import (
	"time"

	"optid/internal/config"
	"optid/internal/metrics"
)

type State struct {
	Name       string    `json:"name"`
	Confidence float64   `json:"confidence"` // 0..1
	Since      time.Time `json:"since"`
}

type Classifier struct {
	cfg       *config.Config
	state     State
	candidate string
	since     time.Time
	evidence  []float64 // per configured workload, from the last process scan
}

func New(cfg *config.Config) *Classifier {
	return &Classifier{cfg: cfg, state: State{Name: "normal"}, evidence: make([]float64, len(cfg.Workloads))}
}

// Scan updates process evidence. Processes are scanned less often than metrics.
func (c *Classifier) Scan(procs []metrics.Proc) {
	for i := range c.cfg.Workloads {
		w := &c.cfg.Workloads[i]
		cpu, found := 0.0, false
		for j := range procs {
			p := &procs[j]
			if config.Match(w.Processes, p.Name) && !config.Match(c.cfg.Exclude, p.Name) {
				cpu += p.CPU
				found = true
			}
		}
		c.evidence[i] = 0
		if found {
			c.evidence[i] = ratio(cpu, w.MinProcessCPU)
		}
	}
}

// Update folds in a sample. A new class is adopted only after it wins for the
// dwell time, so brief spikes do not switch profiles.
func (c *Classifier) Update(s *metrics.Sample) State {
	name, conf := c.classify(s)
	if name == c.state.Name {
		c.candidate = ""
		c.state.Confidence = conf
		if c.state.Since.IsZero() {
			c.state.Since = s.Time
		}
		return c.state
	}
	if name != c.candidate {
		c.candidate, c.since = name, s.Time
	}
	if s.Time.Sub(c.since) >= time.Duration(c.cfg.WorkloadDwell)*time.Second {
		c.state = State{name, conf, s.Time}
		c.candidate = ""
	}
	return c.state
}

func (c *Classifier) classify(s *metrics.Sample) (string, float64) {
	psi := func(r int) float64 { return s.Pressure[r].Some.Avg10 }
	t := &c.cfg.Thresholds
	util := 0.0
	for i := range s.Disks {
		util = max(util, s.Disks[i].UtilPercent)
	}
	low := 0.0
	if s.Memory.Total > 0 {
		low = ramp(1-float64(s.Memory.Available)/float64(s.Memory.Total), 0.85, 0.97)
	}

	cpu := max(ramp(s.CPUPercent, 40, 90), 0.5*ratio(psi(metrics.CPU), t.CPU)+0.5*ramp(s.CPUPercent, 30, 70))
	mem := 0.7*ratio(psi(metrics.Mem), t.Memory) + 0.15*ramp(s.Rates.SwapInPages, 50, 1000) + 0.15*low
	// Utilisation alone means little on parallel devices, so PSI dominates.
	disk := 0.7*ratio(psi(metrics.IO), t.IO) + 0.3*ramp(util, 30, 90)

	// A process profile that fits well is more specific than a resource class.
	best, score := "", 0.0
	for i := range c.cfg.Workloads {
		w := &c.cfg.Workloads[i]
		if c.evidence[i] == 0 {
			continue
		}
		sys := (ratio(s.CPUPercent, w.MinSystemCPU) + ratio(s.Rates.ContextSwitch, w.MinSwitchRate) +
			ratio(s.Rates.MinorFaults, w.MinFaultRate)) / 3
		if v := c.evidence[i] * (0.4 + 0.6*sys); v > score {
			best, score = w.Name, v
		}
	}
	if score >= 0.7 {
		return best, score
	}

	const strong = 0.6
	high := 0
	best, score = "normal", 0.4
	for _, x := range []struct {
		name string
		v    float64
	}{{"cpu-intensive", cpu}, {"memory-intensive", mem}, {"io-intensive", disk}} {
		if x.v >= strong {
			high++
		}
		if x.v > score {
			best, score = x.name, x.v
		}
	}
	if high > 1 {
		return "mixed", min(1, score)
	}
	if best != "normal" {
		if score < 0.5 {
			return "normal", 1 - score
		}
		return best, score
	}
	if idle := 1 - ramp(s.CPUPercent, 2, 12); idle > 0.5 && mem < 0.2 && disk < 0.2 {
		return "idle", idle
	}
	return "normal", 1 - max(cpu, mem, disk)
}

// Interval is the polling interval for a workload.
func Interval(cfg *config.Config, name string) time.Duration {
	n := cfg.Intervals.Intensive
	switch name {
	case "idle":
		n = cfg.Intervals.Idle
	case "normal":
		n = cfg.Intervals.Normal
	}
	for i := range cfg.Workloads {
		if w := &cfg.Workloads[i]; w.Name == name && w.Interval > 0 {
			n = w.Interval
		}
	}
	return time.Duration(n) * time.Second
}

func ramp(v, lo, hi float64) float64 { return max(0, min(1, (v-lo)/(hi-lo))) }

// ratio is how fully v meets a minimum; no minimum is fully met.
func ratio(v, want float64) float64 {
	if want <= 0 {
		return 1
	}
	return max(0, min(1, v/want))
}
