package engine

import (
	"fmt"
	"time"

	"optid/internal/config"
	"optid/internal/metrics"
)

// Finding is an observation; it never causes a change.
type Finding struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// Analyze diagnoses the current sample. procs is the latest scan.
func Analyze(c *config.Config, h *History, s *metrics.Sample, procs []metrics.Proc) []Finding {
	var out []Finding
	add := func(kind, format string, a ...any) { out = append(out, Finding{kind, fmt.Sprintf(format, a...)}) }
	top := func(by func(*metrics.Proc) float64) (p *metrics.Proc) {
		if !c.Analysis.Processes {
			return nil
		}
		for i := range procs {
			if p == nil || by(&procs[i]) > by(p) {
				p = &procs[i]
			}
		}
		return p
	}
	r := &s.Rates
	cpu, mem, io := &s.Pressure[metrics.CPU], &s.Pressure[metrics.Mem], &s.Pressure[metrics.IO]

	if c.Analysis.Memory {
		if mem.Some.Avg10 >= c.Thresholds.Memory {
			add("memory-contention", "tasks stall on memory %.1f%% of the time (all tasks %.1f%%)", mem.Some.Avg10, mem.Full.Avg10)
			if p := top(func(p *metrics.Proc) float64 { return float64(p.RSS) }); p != nil {
				add("memory-heavy-process", "%s (%d) holds %.0f MiB", p.Name, p.PID, float64(p.RSS)/(1<<20))
			}
		}
		// Paging both ways while everything stalls is thrashing; either alone is normal.
		if r.SwapInPages > 100 && r.SwapOutPages > 100 && mem.Full.Avg10 >= c.Thresholds.Memory {
			add("thrashing", "swapping in %.0f and out %.0f pages/s", r.SwapInPages, r.SwapOutPages)
		} else if r.SwapInPages+r.SwapOutPages > 1000 {
			kind := "disk"
			if s.ZramOnly() {
				kind = "zram"
			}
			add("swap-activity", "%.0f pages/s in, %.0f out (%s)", r.SwapInPages, r.SwapOutPages, kind)
		}
		if scan := r.ScanKswapd + r.ScanDirect; scan > 5000 && r.Reclaimed < scan*0.3 {
			add("inefficient-reclaim", "only %.0f%% of scanned pages are reclaimed", 100*r.Reclaimed/scan)
		}
		if r.ScanDirect > 1000 {
			add("direct-reclaim", "applications reclaim memory themselves at %.0f pages/s", r.ScanDirect)
		}
		// Mostly-incompressible data in zram wastes memory instead of saving it.
		if s.Zram.Original > 256<<20 && s.Zram.Ratio() < 1.3 {
			add("poor-zram-compression", "ratio %.2f saves only %d MiB", s.Zram.Ratio(), s.Zram.Saved()>>20)
		}
	}
	if c.Analysis.Prediction {
		if eta, ok := h.PredictLow(s.Memory.Total / 20); ok {
			add("memory-forecast", "at this rate available memory falls below 5%% in %s", eta.Round(time.Second))
		}
	}
	if c.Analysis.CPU {
		if cpu.Some.Avg10 >= c.Thresholds.CPU {
			add("cpu-contention", "tasks wait for a CPU %.1f%% of the time (%d runnable on %d CPUs, %.0f switches/s)",
				cpu.Some.Avg10, s.Runnable, len(s.PerCore), r.ContextSwitch)
			if p := top(func(p *metrics.Proc) float64 { return p.CPU }); p != nil {
				add("cpu-heavy-process", "%s (%d) uses %.0f%% of a core", p.Name, p.PID, p.CPU)
			}
		}
		if s.Throttles > 0 {
			add("thermal-throttling", "%.0f throttle events at %.0f°C", s.Throttles, s.TempC)
		} else if s.TempC >= c.Thresholds.TemperatureC {
			add("thermal-limit", "CPU is at %.0f°C and %.0f MHz", s.TempC, s.FreqMHz)
		}
	}
	if c.Analysis.IO && io.Some.Avg10 >= c.Thresholds.IO {
		add("io-contention", "tasks stall on I/O %.1f%% of the time (all tasks %.1f%%)", io.Some.Avg10, io.Full.Avg10)
		for i := range s.Disks {
			d := &s.Disks[i]
			slow, latency := map[string]float64{"nvme": 5, "ssd": 10, "hdd": 40}[d.Kind], max(d.ReadLatencyMS, d.WriteLatencyMS)
			if latency >= slow {
				add("slow-disk", "%s (%s) latency %.1f ms, %.0f%% busy", d.Name, d.Kind, latency, d.UtilPercent)
			}
		}
		if s.Memory.Writeback > 64<<20 {
			add("background-writeback", "%d MiB being flushed, %d MiB dirty", s.Memory.Writeback>>20, s.Memory.Dirty>>20)
		}
		if p := top(func(p *metrics.Proc) float64 { return p.IOBps }); p != nil && p.IOBps > 1<<20 {
			add("io-heavy-process", "%s (%d) moves %.0f MiB/s", p.Name, p.PID, p.IOBps/(1<<20))
		}
	}
	return out
}
