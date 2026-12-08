// Package metrics collects one unified Sample of system state per cycle.
package metrics

import (
	"bytes"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Resources with PSI accounting; these index Sample.Pressure.
const (
	CPU = iota
	Mem
	IO
	NumResources
)

var ResourceNames = [NumResources]string{"cpu", "memory", "io"}

type Stall struct {
	Avg10   float64 `json:"avg10"`
	Avg60   float64 `json:"avg60"`
	Avg300  float64 `json:"avg300"`
	TotalUS uint64  `json:"total_us"`
}

type Pressure struct {
	Available bool  `json:"available"`
	Some      Stall `json:"some"`
	Full      Stall `json:"full"`
}

type Memory struct { // bytes
	Total     uint64 `json:"total"`
	Available uint64 `json:"available"`
	SwapTotal uint64 `json:"swap_total"`
	SwapFree  uint64 `json:"swap_free"`
	Dirty     uint64 `json:"dirty"`
	Writeback uint64 `json:"writeback"`
}

// Rates are per second.
type Rates struct {
	SwapInPages   float64 `json:"swap_in_pages"`
	SwapOutPages  float64 `json:"swap_out_pages"`
	MinorFaults   float64 `json:"minor_faults"`
	MajorFaults   float64 `json:"major_faults"`
	ScanKswapd    float64 `json:"scan_kswapd_pages"`
	ScanDirect    float64 `json:"scan_direct_pages"`
	Reclaimed     float64 `json:"reclaimed_pages"`
	RefaultAnon   float64 `json:"refault_anon_pages"`
	RefaultFile   float64 `json:"refault_file_pages"`
	ContextSwitch float64 `json:"context_switches"`
}

type Swap struct {
	Name     string `json:"name"`
	Zram     bool   `json:"zram"`
	Size     uint64 `json:"size"`
	Used     uint64 `json:"used"`
	Priority int    `json:"priority"`
}

type Zram struct { // bytes, summed over devices
	Devices    int    `json:"devices"`
	Original   uint64 `json:"original"`
	Compressed uint64 `json:"compressed"`
	MemUsed    uint64 `json:"mem_used"`
}

// Ratio is the real one: original data over all memory zram holds.
func (z Zram) Ratio() float64 {
	if z.MemUsed == 0 {
		return 0
	}
	return float64(z.Original) / float64(z.MemUsed)
}

// Saved is negative when allocator overhead exceeds the compression gain.
func (z Zram) Saved() int64 { return int64(z.Original) - int64(z.MemUsed) }

type Disk struct {
	Name           string  `json:"name"`
	Kind           string  `json:"kind"` // nvme, ssd, hdd
	Scheduler      string  `json:"scheduler"`
	UtilPercent    float64 `json:"util_percent"`
	ReadBps        float64 `json:"read_bytes_per_s"`
	WriteBps       float64 `json:"write_bytes_per_s"`
	ReadLatencyMS  float64 `json:"read_latency_ms"`
	WriteLatencyMS float64 `json:"write_latency_ms"`

	prev [11]uint64
	seen bool
}

type Sample struct {
	Time          time.Time              `json:"time"`
	Seconds       float64                `json:"interval_seconds"`
	CPUPercent    float64                `json:"cpu_percent"`
	IOWaitPercent float64                `json:"iowait_percent"`
	PerCore       []float64              `json:"per_core_percent"`
	Runnable      uint64                 `json:"runnable"`
	Load          [3]float64             `json:"load"`
	Memory        Memory                 `json:"memory"`
	Rates         Rates                  `json:"rates"`
	Pressure      [NumResources]Pressure `json:"pressure"` // cpu, memory, io
	Swaps         []Swap                 `json:"swaps"`
	Zram          Zram                   `json:"zram"`
	Disks         []Disk                 `json:"disks"`
	TempC         float64                `json:"temperature_c"`     // 0: unavailable
	FreqMHz       float64                `json:"frequency_mhz"`     // mean, 0: unavailable
	Throttles     float64                `json:"thermal_throttles"` // new events since last check
	ContextTotal  uint64                 `json:"context_switch_total"`
}

// ZramOnly reports whether every active swap device is compressed RAM.
func (s *Sample) ZramOnly() bool {
	for _, d := range s.Swaps {
		if !d.Zram {
			return false
		}
	}
	return len(s.Swaps) > 0
}

// DiskBps is total throughput over physical disks.
func (s *Sample) DiskBps() (v float64) {
	for i := range s.Disks {
		v += s.Disks[i].ReadBps + s.Disks[i].WriteBps
	}
	return v
}

// source is a virtual file kept open and re-read from offset 0.
type source struct {
	path string
	fd   int
}

func (s *source) close() {
	if s.fd > 0 {
		syscall.Close(s.fd)
		s.fd = 0
	}
}

type cpuTicks struct{ idle, iowait, total uint64 }

// Collector is not safe for concurrent use. The Sample from Collect is reused.
type Collector struct {
	root string
	buf  []byte
	s    Sample

	stat, meminfo, vmstat, loadavg, swaps, diskstats source
	psi                                              [NumResources]source
	zram                                             []source
	temp                                             source
	freq, throttle                                   []source

	lastCPU      cpuTicks
	lastCore     []cpuTicks
	lastVM       vmCounters
	lastThrottle uint64
	vmOK         bool
	throttleOK   bool
	discovered   time.Time
	slow         time.Time

	procs   []Proc
	procOld map[int]procState
	gen     uint32
	procAt  time.Time
}

const (
	slowEvery     = 10 * time.Second // temperature, frequency
	discoverEvery = 5 * time.Minute  // device hotplug
)

// NewCollector reads below root ("" for the live system; tests use a fake tree).
func NewCollector(root string) *Collector {
	c := &Collector{root: root, buf: make([]byte, 16<<10), procOld: map[int]procState{}}
	p := func(s string) source { return source{path: root + s} }
	c.stat, c.meminfo, c.vmstat = p("/proc/stat"), p("/proc/meminfo"), p("/proc/vmstat")
	c.loadavg, c.swaps, c.diskstats = p("/proc/loadavg"), p("/proc/swaps"), p("/proc/diskstats")
	for i, n := range ResourceNames {
		c.psi[i] = p("/proc/pressure/" + n)
	}
	return c
}

// read returns the file contents, valid until the next read.
func (c *Collector) read(s *source) ([]byte, error) {
	if s.fd == 0 {
		fd, err := syscall.Open(s.path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		s.fd = fd
	}
	n := 0
	for {
		if n == len(c.buf) {
			c.buf = append(c.buf, make([]byte, len(c.buf))...)
		}
		m, err := syscall.Pread(s.fd, c.buf[n:], int64(n))
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			s.close() // reopen next cycle: the device may have been replaced
			return nil, err
		}
		if m == 0 {
			return c.buf[:n], nil
		}
		n += m
	}
}

func (c *Collector) readNumber(s *source) (uint64, bool) {
	b, err := c.read(s)
	return number(b), err == nil
}

// Collect takes a sample. Only /proc/stat and /proc/meminfo are required.
func (c *Collector) Collect() (*Sample, error) {
	s := &c.s
	now := time.Now()
	first := s.Time.IsZero()
	s.Seconds = 0
	if !first {
		s.Seconds = now.Sub(s.Time).Seconds()
	}
	s.Time = now
	if now.Sub(c.discovered) > discoverEvery {
		c.discover()
		c.discovered = now
	}

	b, err := c.read(&c.stat)
	if err != nil {
		return nil, err
	}
	c.parseStat(b)
	if b, err = c.read(&c.meminfo); err != nil {
		return nil, err
	}
	parseMeminfo(b, &s.Memory)
	if s.Memory.Total == 0 {
		return nil, errors.New("no MemTotal in /proc/meminfo")
	}

	for i := range c.psi {
		s.Pressure[i] = Pressure{}
		if b, err := c.read(&c.psi[i]); err == nil {
			parsePressure(b, &s.Pressure[i])
		}
	}
	if b, err := c.read(&c.vmstat); err == nil {
		c.vmRates(b)
	}
	if b, err := c.read(&c.loadavg); err == nil {
		for i := range s.Load {
			var f []byte
			f, b = field(b)
			s.Load[i] = float(f)
		}
	}
	s.Swaps = s.Swaps[:0]
	if s.Memory.SwapTotal > 0 {
		if b, err := c.read(&c.swaps); err == nil {
			s.Swaps = parseSwaps(b, s.Swaps)
		}
	}
	s.Zram = Zram{}
	for i := range c.zram {
		if b, err := c.read(&c.zram[i]); err == nil {
			var n [3]uint64
			if numbers(b, n[:]) == 3 {
				s.Zram.Devices++
				s.Zram.Original += n[0]
				s.Zram.Compressed += n[1]
				s.Zram.MemUsed += n[2]
			}
		}
	}
	if b, err := c.read(&c.diskstats); err == nil {
		c.diskRates(b)
	}
	if now.Sub(c.slow) >= slowEvery {
		c.slow = now
		c.thermal()
	}
	return s, nil
}

func (c *Collector) parseStat(b []byte) {
	s := &c.s
	core := 0
	lines(b, func(l []byte) {
		k, rest := field(l)
		switch {
		case bytes.HasPrefix(k, []byte("cpu")):
			var n [8]uint64
			numbers(rest, n[:])
			t := cpuTicks{idle: n[3] + n[4], iowait: n[4]}
			for _, v := range n {
				t.total += v
			}
			if len(k) == 3 {
				busy, wait := usage(t, c.lastCPU)
				s.CPUPercent, s.IOWaitPercent = busy, wait
				c.lastCPU = t
				return
			}
			// Positions shift if a CPU goes offline; that costs one odd reading.
			if core == len(c.lastCore) {
				c.lastCore = append(c.lastCore, cpuTicks{})
				s.PerCore = append(s.PerCore, 0)
			}
			s.PerCore[core], _ = usage(t, c.lastCore[core])
			c.lastCore[core] = t
			core++
		case string(k) == "ctxt":
			f, _ := field(rest)
			n := number(f)
			s.Rates.ContextSwitch = 0
			if s.Seconds > 0 {
				s.Rates.ContextSwitch = sub(n, s.ContextTotal) / s.Seconds
			}
			s.ContextTotal = n
		case string(k) == "procs_running":
			f, _ := field(rest)
			s.Runnable = number(f)
		}
	})
	s.PerCore, c.lastCore = s.PerCore[:core], c.lastCore[:core]
}

func usage(now, last cpuTicks) (busy, iowait float64) {
	d := sub(now.total, last.total)
	if last.total == 0 || d == 0 {
		return 0, 0
	}
	busy = 100 * (1 - sub(now.idle, last.idle)/d)
	return math.Max(0, math.Min(100, busy)), math.Min(100, 100*sub(now.iowait, last.iowait)/d)
}

func (c *Collector) vmRates(b []byte) {
	var v vmCounters
	parseVmstat(b, &v)
	o := c.lastVM
	r := &c.s.Rates
	if c.vmOK && c.s.Seconds > 0 {
		t := c.s.Seconds
		r.SwapInPages = sub(v.swapIn, o.swapIn) / t
		r.SwapOutPages = sub(v.swapOut, o.swapOut) / t
		r.MajorFaults = sub(v.major, o.major) / t
		r.MinorFaults = math.Max(0, sub(v.faults, o.faults)/t-r.MajorFaults)
		r.ScanKswapd = sub(v.scanKswapd, o.scanKswapd) / t
		r.ScanDirect = sub(v.scanDirect, o.scanDirect) / t
		r.Reclaimed = sub(v.steal, o.steal) / t
		r.RefaultAnon = sub(v.refaultAnon, o.refaultAnon) / t
		r.RefaultFile = sub(v.refaultFile, o.refaultFile) / t
	}
	c.lastVM, c.vmOK = v, true
}

func parseSwaps(b []byte, out []Swap) []Swap {
	header := true
	lines(b, func(l []byte) {
		if header {
			header = false
			return
		}
		f := bytes.Fields(l)
		if len(f) != 5 {
			return
		}
		prio, _ := strconv.Atoi(string(f[4]))
		name := string(f[0])
		out = append(out, Swap{
			Name: name, Zram: strings.HasPrefix(name, "/dev/zram"),
			Size: number(f[2]) * 1024, Used: number(f[3]) * 1024, Priority: prio,
		})
	})
	return out
}

func (c *Collector) diskRates(b []byte) {
	lines(b, func(l []byte) {
		_, l = field(l)
		_, l = field(l)
		name, rest := field(l)
		var d *Disk
		for i := range c.s.Disks {
			if c.s.Disks[i].Name == string(name) {
				d = &c.s.Disks[i]
			}
		}
		if d == nil {
			return
		}
		var n [11]uint64
		if numbers(rest, n[:]) < len(n) {
			return
		}
		o := d.prev
		if d.seen && c.s.Seconds > 0 {
			t := c.s.Seconds
			per := func(a, b float64) float64 {
				if b == 0 {
					return 0
				}
				return a / b
			}
			d.ReadBps = sub(n[2], o[2]) * 512 / t
			d.WriteBps = sub(n[6], o[6]) * 512 / t
			d.ReadLatencyMS = per(sub(n[3], o[3]), sub(n[0], o[0]))
			d.WriteLatencyMS = per(sub(n[7], o[7]), sub(n[4], o[4]))
			d.UtilPercent = math.Min(100, sub(n[9], o[9])/(t*10))
		}
		d.prev, d.seen = n, true
	})
}

// thermal runs rarely: reading scaling_cur_freq can interrupt idle cores.
func (c *Collector) thermal() {
	s := &c.s
	s.TempC, s.FreqMHz, s.Throttles = 0, 0, 0
	if c.temp.path != "" {
		if v, ok := c.readNumber(&c.temp); ok {
			s.TempC = float64(v) / 1000
		}
	}
	var sum, n, throttles uint64
	for i := range c.freq {
		if v, ok := c.readNumber(&c.freq[i]); ok {
			sum += v
			n++
		}
	}
	if n > 0 {
		s.FreqMHz = float64(sum) / float64(n) / 1000
	}
	for i := range c.throttle {
		v, _ := c.readNumber(&c.throttle[i])
		throttles += v
	}
	if c.throttleOK {
		s.Throttles = sub(throttles, c.lastThrottle)
	}
	c.lastThrottle, c.throttleOK = throttles, true
}

func (c *Collector) glob(pattern string) []source {
	m, _ := filepath.Glob(c.root + pattern)
	out := make([]source, len(m))
	for i, p := range m {
		out[i].path = p
	}
	return out
}

func closeAll(list []source) {
	for i := range list {
		list[i].close()
	}
}

func (c *Collector) text(path string) string {
	b, _ := os.ReadFile(c.root + path)
	return strings.TrimSpace(string(b))
}

// discover finds devices; it runs at start and every discoverEvery.
func (c *Collector) discover() {
	closeAll(c.zram)
	closeAll(c.freq)
	closeAll(c.throttle)
	c.temp.close()
	c.zram = c.glob("/sys/block/zram*/mm_stat")
	c.freq = c.glob("/sys/devices/system/cpu/cpufreq/policy*/scaling_cur_freq")
	c.throttle = c.glob("/sys/devices/system/cpu/cpu[0-9]*/thermal_throttle/core_throttle_count")
	c.temp = source{}
	hw, _ := filepath.Glob(c.root + "/sys/class/hwmon/hwmon*")
	for _, h := range hw {
		switch c.text(strings.TrimPrefix(h, c.root) + "/name") {
		case "k10temp", "coretemp", "zenpower", "cpu_thermal":
			c.temp.path = h + "/temp1_input"
		}
	}

	old := c.s.Disks
	c.s.Disks = nil
	names, _ := os.ReadDir(c.root + "/sys/block")
next:
	for _, e := range names {
		name := e.Name()
		// Stacked and virtual devices would double-count their backing disks.
		for _, p := range []string{"loop", "ram", "zram", "dm-", "md", "sr", "fd", "nbd"} {
			if strings.HasPrefix(name, p) {
				continue next
			}
		}
		d := Disk{Name: name}
		for _, o := range old {
			if o.Name == name {
				d = o
			}
		}
		q := "/sys/block/" + name + "/queue/"
		switch {
		case strings.HasPrefix(name, "nvme"):
			d.Kind = "nvme"
		case c.text(q+"rotational") == "1":
			d.Kind = "hdd"
		default:
			d.Kind = "ssd"
		}
		_, after, _ := strings.Cut(c.text(q+"scheduler"), "[")
		d.Scheduler, _, _ = strings.Cut(after, "]")
		c.s.Disks = append(c.s.Disks, d)
	}
}

// SelfUsage returns this process's CPU seconds and resident bytes.
func SelfUsage() (cpuSeconds float64, rss uint64) {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
		cpuSeconds = float64(ru.Utime.Nano()+ru.Stime.Nano()) / 1e9
	}
	b, _ := os.ReadFile("/proc/self/statm")
	var n [2]uint64
	numbers(b, n[:])
	return cpuSeconds, n[1] * uint64(os.Getpagesize())
}
