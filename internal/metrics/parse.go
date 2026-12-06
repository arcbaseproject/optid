package metrics

import (
	"bytes"
	"strconv"
)

// lines calls fn for each line without allocating.
func lines(b []byte, fn func(line []byte)) {
	for len(b) > 0 {
		var l []byte
		l, b, _ = bytes.Cut(b, []byte{'\n'})
		fn(l)
	}
}

// field cuts the next space-separated field off b.
func field(b []byte) (f, rest []byte) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	j := i
	for j < len(b) && b[j] != ' ' && b[j] != '\t' {
		j++
	}
	return b[i:j], b[j:]
}

// number parses leading digits; anything else yields 0.
func number(b []byte) (n uint64) {
	for _, c := range b {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + uint64(c-'0')
	}
	return n
}

// numbers fills dst from space-separated fields and returns how many it found.
func numbers(b []byte, dst []uint64) int {
	for i := range dst {
		var f []byte
		if f, b = field(b); len(f) == 0 {
			return i
		}
		dst[i] = number(f)
	}
	return len(dst)
}

func float(b []byte) float64 {
	v, _ := strconv.ParseFloat(string(b), 64)
	return v
}

// sub is a counter difference that tolerates counters moving backwards.
func sub(now, before uint64) float64 {
	if now < before {
		return 0
	}
	return float64(now - before)
}

func parsePressure(b []byte, p *Pressure) {
	*p = Pressure{}
	lines(b, func(l []byte) {
		kind, rest := field(l)
		var s *Stall
		switch string(kind) {
		case "some":
			s = &p.Some
		case "full":
			s = &p.Full
		default:
			return
		}
		for {
			var f []byte
			if f, rest = field(rest); len(f) == 0 {
				break
			}
			k, v, _ := bytes.Cut(f, []byte{'='})
			switch string(k) {
			case "avg10":
				s.Avg10 = float(v)
			case "avg60":
				s.Avg60 = float(v)
			case "avg300":
				s.Avg300 = float(v)
			case "total":
				s.TotalUS = number(v)
				p.Available = true
			}
		}
	})
}

func parseMeminfo(b []byte, m *Memory) {
	*m = Memory{}
	lines(b, func(l []byte) {
		k, rest := field(l)
		var dst *uint64
		switch string(k) {
		case "MemTotal:":
			dst = &m.Total
		case "MemAvailable:":
			dst = &m.Available
		case "SwapTotal:":
			dst = &m.SwapTotal
		case "SwapFree:":
			dst = &m.SwapFree
		case "Dirty:":
			dst = &m.Dirty
		case "Writeback:":
			dst = &m.Writeback
		default:
			return
		}
		v, _ := field(rest)
		*dst = number(v) * 1024
	})
}

type vmCounters struct {
	swapIn, swapOut, faults, major uint64
	scanKswapd, scanDirect, steal  uint64
	refaultAnon, refaultFile       uint64
}

func parseVmstat(b []byte, v *vmCounters) {
	*v = vmCounters{}
	lines(b, func(l []byte) {
		k, rest := field(l)
		var dst *uint64
		switch string(k) {
		case "pswpin":
			dst = &v.swapIn
		case "pswpout":
			dst = &v.swapOut
		case "pgfault":
			dst = &v.faults
		case "pgmajfault":
			dst = &v.major
		case "pgscan_kswapd":
			dst = &v.scanKswapd
		case "pgscan_direct":
			dst = &v.scanDirect
		case "pgsteal_kswapd", "pgsteal_direct":
			f, _ := field(rest)
			v.steal += number(f)
			return
		case "workingset_refault_anon":
			dst = &v.refaultAnon
		case "workingset_refault_file":
			dst = &v.refaultFile
		default:
			return
		}
		f, _ := field(rest)
		*dst = number(f)
	})
}

// parsePIDStat parses /proc/<pid>/stat. comm may contain spaces and parentheses.
func parsePIDStat(b []byte) (s pidStat, ok bool) {
	open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return s, false
	}
	s.comm = b[open+1 : end]
	rest := b[end+1:]
	for n := 3; n <= 41; n++ {
		var f []byte
		if f, rest = field(rest); len(f) == 0 {
			return s, false
		}
		f = bytes.TrimSpace(f)
		switch n {
		case 9:
			s.kernel = number(f)&0x00200000 != 0 // PF_KTHREAD
		case 12:
			s.major = number(f)
		case 14, 15:
			s.ticks += number(f)
		case 22:
			s.start = number(f)
		case 24:
			s.rssPages = number(f)
		case 41:
			s.policy = int(number(f))
		}
	}
	return s, true
}
