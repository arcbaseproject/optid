// Package engine decides when to change settings and measures whether it helped.
package engine

import (
	"math"
	"time"

	"optid/internal/metrics"
)

// Point is the part of a sample worth remembering.
type Point struct {
	Time     time.Time
	CPU      float64
	DiskBps  float64
	Switches uint64
	Avail    uint64
	Stall    [metrics.NumResources][2]uint64 // some, full; cumulative µs
	Workload string
}

const historySize = 512 // bounds memory; over 8 minutes even at 1 s

type History struct {
	buf [historySize]Point
	n   int // total pushed
}

// Totals accumulates a Window over any length of time.
type Totals struct {
	first, last      Point
	cpu, disk, avail float64
	n                int
}

func (t *Totals) Add(p Point) {
	if t.n == 0 {
		t.first = p
	} else {
		dt := p.Time.Sub(t.last.Time).Seconds()
		t.cpu += p.CPU * dt
		t.disk += p.DiskBps * dt
	}
	t.avail += float64(p.Avail) / (1 << 20)
	t.last = p
	t.n++
}

func (t *Totals) Window() (w Window, ok bool) {
	w.Seconds = t.last.Time.Sub(t.first.Time).Seconds()
	if t.n < 2 || w.Seconds <= 0 {
		return w, false
	}
	w.CPUPercent, w.DiskBps, w.AvailableMiB = t.cpu/w.Seconds, t.disk/w.Seconds, t.avail/float64(t.n)
	w.SwitchRate = float64(t.last.Switches-t.first.Switches) / w.Seconds
	for r := range w.Some {
		w.Some[r] = float64(t.last.Stall[r][0]-t.first.Stall[r][0]) / w.Seconds / 1e4
		w.Full[r] = float64(t.last.Stall[r][1]-t.first.Stall[r][1]) / w.Seconds / 1e4
	}
	return w, true
}

func (h *History) Push(s *metrics.Sample, workload string) {
	h.buf[h.n%historySize] = NewPoint(s, workload)
	h.n++
}

func NewPoint(s *metrics.Sample, workload string) Point {
	p := Point{Time: s.Time, CPU: s.CPUPercent, DiskBps: s.DiskBps(), Switches: s.ContextTotal,
		Avail: s.Memory.Available, Workload: workload}
	for i := range p.Stall {
		p.Stall[i] = [2]uint64{s.Pressure[i].Some.TotalUS, s.Pressure[i].Full.TotalUS}
	}
	return p
}

// since returns how many recent points are at or after t.
func (h *History) since(t time.Time) int {
	k := 0
	for k < min(h.n, historySize) && !h.back(k).Time.Before(t) {
		k++
	}
	return k
}

// back returns the i-th newest point.
func (h *History) back(i int) *Point { return &h.buf[(h.n-1-i)%historySize] }

// Window summarises a period. Stall figures come from cumulative kernel
// counters, so they are exact however often we sampled.
type Window struct {
	Seconds      float64                       `json:"seconds"`
	CPUPercent   float64                       `json:"cpu_percent"`
	DiskBps      float64                       `json:"disk_bytes_per_s"`
	SwitchRate   float64                       `json:"context_switches_per_s"`
	AvailableMiB float64                       `json:"available_mib"`
	Some         [metrics.NumResources]float64 `json:"some_stall_percent"` // cpu, memory, io
	Full         [metrics.NumResources]float64 `json:"full_stall_percent"`
	Workload     string                        `json:"workload"` // empty: it changed
}

// Window covers from t to now; ok is false without at least two points.
func (h *History) Window(t time.Time) (w Window, ok bool) {
	k := h.since(t)
	if k < 2 {
		return w, false
	}
	var tot Totals
	same := true
	for i := k - 1; i >= 0; i-- {
		tot.Add(*h.back(i))
		same = same && h.back(i).Workload == h.back(0).Workload
	}
	if w, ok = tot.Window(); same {
		w.Workload = h.back(0).Workload
	}
	return w, ok
}

// PredictLow fits a line to available memory over the last two minutes and
// returns the time until it reaches floor. ok requires a clear downward trend.
func (h *History) PredictLow(floor uint64) (eta time.Duration, ok bool) {
	if h.n == 0 {
		return 0, false
	}
	end := h.back(0)
	k := h.since(end.Time.Add(-2 * time.Minute))
	if k < 6 || end.Avail <= floor {
		return 0, false
	}
	var sx, sy, sxx, sxy, syy float64
	for i := range k {
		p := h.back(i)
		x, y := p.Time.Sub(end.Time).Seconds(), float64(p.Avail)
		sx, sy, sxx, sxy, syy = sx+x, sy+y, sxx+x*x, sxy+x*y, syy+y*y
	}
	n := float64(k)
	dx, dy, cov := n*sxx-sx*sx, n*syy-sy*sy, n*sxy-sx*sy
	if dx <= 0 || dy <= 0 || cov >= 0 || cov*cov/(dx*dy) < 0.8 {
		return 0, false
	}
	sec := float64(end.Avail-floor) / -(cov / dx)
	if math.IsNaN(sec) || sec > 600 {
		return 0, false
	}
	return time.Duration(sec * float64(time.Second)), true
}
