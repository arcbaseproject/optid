// Package settings is the only code that modifies the system. Every change is
// allowlisted, journaled before it is written, verified and reversible.
package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"optid/internal/metrics"
)

// Change sets Target to Value. Targets:
//
//	sysctl:vm.swappiness, sysctl:vm.page-cluster
//	governor:policy<N>
//	memory.high:<cgroup path>
//	nice:<pid>/<tid>/<start>, ioprio:<pid>/<tid>/<start>
type Change struct{ Target, Value string }

type Entry struct {
	Policy   string    `json:"policy"`
	Target   string    `json:"target"`
	Original string    `json:"original"`
	Applied  string    `json:"applied"`
	Time     time.Time `json:"time"`
}

type journal struct {
	BootID  string  `json:"boot_id"`
	Entries []Entry `json:"entries"`
}

var errGone = errors.New("target no longer exists")

type Manager struct {
	root, path string
	j          journal

	// Replaced in tests.
	getPrio func(kind string, tid int) (int, error)
	setPrio func(kind string, tid, v int) error
}

// Open loads the journal at path. A journal from an earlier boot is discarded:
// none of these settings survive a reboot.
func Open(root, path string) (*Manager, error) {
	m := &Manager{root: root, path: path, getPrio: getPrio, setPrio: setPrio}
	boot, err := m.read("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &m.j); err != nil {
			return nil, fmt.Errorf("recovery journal %s is corrupt (inspect it, then remove it): %w", path, err)
		}
	}
	if m.j.BootID != boot {
		m.j = journal{BootID: boot}
	}
	return m, nil
}

// Entries lists changes currently in effect.
func (m *Manager) Entries() []Entry { return slices.Clone(m.j.Entries) }

// Get reads a target's current value.
func (m *Manager) Get(target string) (string, error) {
	kind, arg, err := m.locate(target)
	if err != nil {
		return "", err
	}
	if kind == "nice" || kind == "ioprio" {
		tid, err := m.task(arg)
		if err != nil {
			return "", err
		}
		v, err := m.getPrio(kind, tid)
		if errors.Is(err, syscall.ESRCH) {
			return "", errGone
		}
		return strconv.Itoa(v), err
	}
	return m.read(arg)
}

// Apply makes all changes for a policy, or none.
func (m *Manager) Apply(policy string, changes []Change) error {
	start := len(m.j.Entries)
	for _, c := range changes {
		if slices.ContainsFunc(m.j.Entries, func(e Entry) bool { return e.Target == c.Target }) {
			m.j.Entries = m.j.Entries[:start]
			return fmt.Errorf("%s is already managed", c.Target)
		}
		cur, err := m.Get(c.Target)
		if errors.Is(err, errGone) {
			continue
		}
		if err == nil {
			err = m.validate(c, cur)
		}
		if err != nil {
			m.j.Entries = m.j.Entries[:start]
			return fmt.Errorf("%s: %w", c.Target, err)
		}
		if cur != c.Value {
			m.j.Entries = append(m.j.Entries, Entry{policy, c.Target, cur, c.Value, time.Now()})
		}
	}
	if len(m.j.Entries) == start {
		return errors.New("nothing left to change")
	}
	// Journal first: after a crash, an entry whose write never happened is harmless.
	if err := m.save(); err != nil {
		m.j.Entries = m.j.Entries[:start]
		return fmt.Errorf("journal: %w", err)
	}
	for _, e := range m.j.Entries[start:] {
		err := m.set(e.Target, e.Applied)
		if err == nil {
			var got string
			if got, err = m.Get(e.Target); err == nil && got != e.Applied {
				err = fmt.Errorf("wrote %q but kernel reports %q", e.Applied, got)
				// Nothing else wrote in between: record what took effect so it can be undone.
				for i := range m.j.Entries {
					if m.j.Entries[i].Target == e.Target {
						m.j.Entries[i].Applied = got
					}
				}
			}
		}
		if err != nil && !errors.Is(err, errGone) {
			_, rerr := m.Revert(policy)
			return errors.Join(fmt.Errorf("%s: %w", e.Target, err), rerr)
		}
	}
	return nil
}

// Result counts what a Revert did.
type Result struct {
	Restored int `json:"restored"`
	Foreign  int `json:"foreign"` // changed by someone else since, so left alone
	Gone     int `json:"gone"`
}

// Revert restores a policy's changes ("" for all), newest first. Entries that
// fail to restore stay journaled for another attempt.
func (m *Manager) Revert(policy string) (Result, error) {
	var res Result
	var errs []error
	var keep []Entry
	if len(m.j.Entries) == 0 {
		return res, nil
	}
	for i := len(m.j.Entries) - 1; i >= 0; i-- {
		e := m.j.Entries[i]
		if policy != "" && e.Policy != policy {
			keep = append(keep, e)
			continue
		}
		cur, err := m.Get(e.Target)
		switch {
		case err == nil && cur == e.Original:
		case err == nil && cur != e.Applied:
			res.Foreign++
		case err == nil:
			if err = m.set(e.Target, e.Original); err == nil {
				var got string
				if got, err = m.Get(e.Target); err == nil && got != e.Original {
					err = fmt.Errorf("restore to %q reads back %q", e.Original, got)
				}
			}
			if err == nil {
				res.Restored++
			}
		}
		if errors.Is(err, errGone) {
			res.Gone++
		} else if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", e.Target, err))
			keep = append(keep, e)
		}
	}
	slices.Reverse(keep)
	m.j.Entries = keep
	return res, errors.Join(append(errs, m.save())...)
}

var sysctlRange = map[string][2]int{
	"vm.swappiness":   {0, 200},
	"vm.page-cluster": {0, 10},
}

var policyDir = regexp.MustCompile(`^policy[0-9]{1,4}$`)

// locate checks a target against the allowlist and returns its file, or for
// tasks its identity.
func (m *Manager) locate(target string) (kind, arg string, err error) {
	kind, arg, _ = strings.Cut(target, ":")
	switch kind {
	case "sysctl":
		if _, ok := sysctlRange[arg]; ok {
			return kind, "/proc/sys/" + strings.ReplaceAll(arg, ".", "/"), nil
		}
	case "governor":
		if policyDir.MatchString(arg) {
			return kind, "/sys/devices/system/cpu/cpufreq/" + arg + "/scaling_governor", nil
		}
	case "memory.high":
		if filepath.IsLocal(arg) && filepath.Clean(arg) == arg && arg != "." {
			return kind, "/sys/fs/cgroup/" + arg + "/memory.high", nil
		}
	case "nice", "ioprio":
		return kind, arg, nil
	}
	return "", "", fmt.Errorf("target %q is not allowed", target)
}

const ioprioShift = 13 // class is above this bit: 0 none, 1 realtime, 2 best-effort, 3 idle

// IOPriority encodes a best-effort I/O priority.
func IOPriority(level int) string { return strconv.Itoa(2<<ioprioShift | level) }

// validate checks a proposed value; process changes may only lower priority.
func (m *Manager) validate(c Change, cur string) error {
	kind, arg, _ := strings.Cut(c.Target, ":")
	n, nerr := strconv.Atoi(c.Value)
	old, _ := strconv.Atoi(cur)
	switch kind {
	case "sysctl":
		r := sysctlRange[arg]
		if nerr != nil || n < r[0] || n > r[1] {
			return fmt.Errorf("value %q is outside %d..%d", c.Value, r[0], r[1])
		}
	case "governor":
		avail, err := m.read("/sys/devices/system/cpu/cpufreq/" + arg + "/scaling_available_governors")
		if err != nil {
			return err
		}
		if !slices.Contains(strings.Fields(avail), c.Value) {
			return fmt.Errorf("governor %q is not available", c.Value)
		}
	case "memory.high":
		if nerr != nil || n < 64<<20 || n%os.Getpagesize() != 0 {
			return fmt.Errorf("limit %q must be page-aligned and at least 64 MiB", c.Value)
		}
		if lim, err := strconv.Atoi(cur); err == nil && lim < n {
			return errors.New("an existing limit is already stricter")
		}
		// A limit far below current use would stall the group outright.
		b, err := m.read("/sys/fs/cgroup/" + arg + "/memory.current")
		if err != nil {
			return err
		}
		if use, _ := strconv.Atoi(b); n < use/4*3 {
			return errors.New("limit is below 75% of current usage")
		}
	case "nice":
		if nerr != nil || n > 19 || n <= old {
			return fmt.Errorf("nice %s to %s does not lower priority", cur, c.Value)
		}
	case "ioprio":
		class := old >> ioprioShift
		if nerr != nil || n>>ioprioShift != 2 || n&7 < 5 || n&^(2<<ioprioShift|7) != 0 {
			return fmt.Errorf("I/O priority %q is not allowed", c.Value)
		}
		if class == 1 || class == 3 || (class == 2 && old&7 >= n&7) {
			return errors.New("task has real-time or already low I/O priority")
		}
	}
	return nil
}

func (m *Manager) set(target, value string) error {
	kind, arg, err := m.locate(target)
	if err != nil {
		return err
	}
	if kind == "nice" || kind == "ioprio" {
		tid, err := m.task(arg)
		if err != nil {
			return err
		}
		n, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		if err = m.setPrio(kind, tid, n); errors.Is(err, syscall.ESRCH) {
			return errGone
		}
		return err
	}
	f, err := os.OpenFile(m.root+arg, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return gone(err)
	}
	_, err = f.WriteString(value)
	return errors.Join(err, f.Close())
}

func (m *Manager) read(path string) (string, error) {
	b, err := os.ReadFile(m.root + path)
	return strings.TrimSpace(string(b)), gone(err)
}

func gone(err error) error {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) || errors.Is(err, syscall.ESRCH) {
		return errGone
	}
	return err
}

// task resolves "pid/tid/start", failing if the ID was reused or the task is
// not under a normal scheduling policy.
func (m *Manager) task(arg string) (int, error) {
	var n [3]int
	parts := strings.Split(arg, "/")
	if len(parts) != 3 {
		return 0, fmt.Errorf("malformed task %q", arg)
	}
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("malformed task %q", arg)
		}
		n[i] = v
	}
	if n[0] == 1 {
		return 0, errors.New("refusing to touch init")
	}
	t, err := metrics.ReadThread(m.root, n[0], n[1])
	if err != nil {
		return 0, gone(err)
	}
	if t.Start != uint64(n[2]) {
		return 0, errGone
	}
	if t.Policy != 0 && t.Policy != 3 { // SCHED_OTHER, SCHED_BATCH
		return 0, errors.New("task has a special scheduling policy")
	}
	return n[1], nil
}

func (m *Manager) save() error {
	b, err := json.MarshalIndent(m.j, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(m.path, b)
}

// WriteFile replaces path atomically and durably.
func WriteFile(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func getPrio(kind string, tid int) (int, error) {
	if kind == "nice" {
		v, err := syscall.Getpriority(syscall.PRIO_PROCESS, tid)
		return 20 - v, err // the raw system call returns 20-nice
	}
	r, _, e := syscall.RawSyscall(syscall.SYS_IOPRIO_GET, 1, uintptr(tid), 0)
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

func setPrio(kind string, tid, v int) error {
	if kind == "nice" {
		return syscall.Setpriority(syscall.PRIO_PROCESS, tid, v)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_IOPRIO_SET, 1, uintptr(tid), uintptr(v)); e != 0 {
		return e
	}
	return nil
}

// Lock takes an exclusive lock, released when the process exits.
func Lock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return f, nil
}

var ErrLocked = errors.New("another optid instance is running")
