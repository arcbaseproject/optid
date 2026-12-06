package metrics

import (
	"errors"
	"io"
	"os"
	"strconv"
	"syscall"
	"time"
)

const clockTicks = 100 // USER_HZ is 100 on every Linux ABI Go supports

type Proc struct {
	PID    int     `json:"pid"`
	Name   string  `json:"name"`
	CPU    float64 `json:"cpu_percent"` // of one core
	RSS    uint64  `json:"rss"`
	Major  float64 `json:"major_faults_per_s"`
	IOBps  float64 `json:"io_bytes_per_s"` // only when scanned with io, needs privilege
	Start  uint64  `json:"-"`
	Kernel bool    `json:"-"`
	Policy int     `json:"-"` // SCHED_*
}

type pidStat struct {
	comm                          []byte
	ticks, major, start, rssPages uint64
	kernel                        bool
	policy                        int
}

type procState struct {
	start, ticks, major, io uint64
	name                    string
	gen                     uint32
}

// Processes scans /proc. The slice is reused by the next call. withIO adds one
// more read per process, so callers ask for it only under I/O pressure.
func (c *Collector) Processes(withIO bool) []Proc {
	now := time.Now()
	elapsed := now.Sub(c.procAt).Seconds()
	c.procAt = now
	c.gen++
	uptime := 0.0
	up := source{path: c.root + "/proc/uptime"}
	if b, err := c.read(&up); err == nil {
		f, _ := field(b)
		uptime = float(f)
	}
	up.close()

	c.procs = c.procs[:0]
	dir, err := os.Open(c.root + "/proc")
	if err != nil {
		return nil
	}
	defer dir.Close()
	page := uint64(os.Getpagesize())
	for {
		names, err := dir.Readdirnames(256)
		for _, n := range names {
			if n[0] < '1' || n[0] > '9' {
				continue
			}
			pid, err := strconv.Atoi(n)
			if err != nil {
				continue
			}
			b, err := c.once("/proc/" + n + "/stat")
			if err != nil {
				continue
			}
			st, ok := parsePIDStat(b)
			if !ok || st.kernel {
				continue
			}
			old, known := c.procOld[pid]
			known = known && old.start == st.start
			name := old.name
			if !known || name != string(st.comm) { // the comparison does not allocate
				name = string(st.comm)
			}
			p := Proc{PID: pid, Name: name, RSS: st.rssPages * page, Start: st.start, Policy: st.policy}
			state := procState{start: st.start, ticks: st.ticks, major: st.major, name: name, gen: c.gen}
			if known && elapsed > 0 {
				p.CPU = sub(st.ticks, old.ticks) / clockTicks / elapsed * 100
				p.Major = sub(st.major, old.major) / elapsed
			} else if life := uptime - float64(st.start)/clockTicks; life > 0.1 {
				// Lifetime average, so short-lived compilers still register.
				p.CPU = float64(st.ticks) / clockTicks / life * 100
			}
			if withIO {
				if b, err := c.once("/proc/" + n + "/io"); err == nil {
					lines(b, func(l []byte) {
						k, rest := field(l)
						if s := string(k); s == "read_bytes:" || s == "write_bytes:" {
							f, _ := field(rest)
							state.io += number(f)
						}
					})
					if known && old.io > 0 && elapsed > 0 {
						p.IOBps = sub(state.io, old.io) / elapsed
					}
				}
			}
			c.procOld[pid] = state
			c.procs = append(c.procs, p)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return c.procs
			}
			break
		}
	}
	for pid, s := range c.procOld {
		if s.gen != c.gen {
			delete(c.procOld, pid)
		}
	}
	return c.procs
}

// once reads a short-lived file into the shared buffer.
func (c *Collector) once(path string) ([]byte, error) {
	fd, err := syscall.Open(c.root+path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	n, err := syscall.Pread(fd, c.buf, 0)
	syscall.Close(fd)
	if err != nil {
		return nil, err
	}
	return c.buf[:n], nil
}

// Thread identifies a task safely: the start time guards against ID reuse.
type Thread struct {
	TID    int
	Start  uint64
	Policy int
}

// ReadThread reads one task's identity.
func ReadThread(root string, pid, tid int) (Thread, error) {
	b, err := os.ReadFile(root + "/proc/" + strconv.Itoa(pid) + "/task/" + strconv.Itoa(tid) + "/stat")
	if err != nil {
		return Thread{}, err
	}
	st, ok := parsePIDStat(b)
	if !ok {
		return Thread{}, errors.New("malformed task stat")
	}
	return Thread{tid, st.start, st.policy}, nil
}

// Threads lists a process's tasks.
func Threads(root string, pid int) []Thread {
	dir, err := os.Open(root + "/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		return nil
	}
	defer dir.Close()
	names, _ := dir.Readdirnames(-1)
	var out []Thread
	for _, n := range names {
		if tid, err := strconv.Atoi(n); err == nil {
			if t, err := ReadThread(root, pid, tid); err == nil {
				out = append(out, t)
			}
		}
	}
	return out
}

// RunDelay is CPU time used and time spent waiting for a CPU, in nanoseconds.
type RunDelay struct{ Run, Wait uint64 }

// RunDelays snapshots every user thread whose process skip does not reject.
func (c *Collector) RunDelays(skip func(name string) bool) map[int]RunDelay {
	out := map[int]RunDelay{}
	for _, p := range c.Processes(false) {
		if skip(p.Name) {
			continue
		}
		base := "/proc/" + strconv.Itoa(p.PID) + "/task"
		dir, err := os.Open(c.root + base)
		if err != nil {
			continue
		}
		names, _ := dir.Readdirnames(-1)
		dir.Close()
		for _, n := range names {
			tid, err := strconv.Atoi(n)
			if err != nil {
				continue
			}
			var v [2]uint64
			if b, err := c.once(base + "/" + n + "/schedstat"); err == nil && numbers(b, v[:]) == 2 {
				out[tid] = RunDelay{v[0], v[1]}
			}
		}
	}
	return out
}

// WaitPercent is the share of runnable time spent waiting, over threads that
// are in both snapshots. ok is false if they barely ran.
func WaitPercent(before, after map[int]RunDelay) (pct float64, ok bool) {
	var run, wait float64
	for tid, b := range before {
		a, found := after[tid]
		if !found || a.Run < b.Run || a.Wait < b.Wait {
			continue // exited, or the ID was reused
		}
		run += float64(a.Run - b.Run)
		wait += float64(a.Wait - b.Wait)
	}
	if run+wait < 1e8 {
		return 0, false
	}
	return 100 * wait / (run + wait), true
}
