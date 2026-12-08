package settings

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const swap = "sysctl:vm.swappiness"

type host struct {
	*testing.T
	root, journal string
}

func newHost(t *testing.T) host {
	h := host{t, t.TempDir(), filepath.Join(t.TempDir(), "journal.json")}
	h.put("proc/sys/kernel/random/boot_id", "boot-a")
	h.put("proc/sys/vm/swappiness", "60")
	h.put("proc/sys/vm/page-cluster", "3")
	return h
}

func (h host) put(name, v string) {
	h.Helper()
	p := filepath.Join(h.root, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(v+"\n"), 0o644); err != nil {
		h.Fatal(err)
	}
}

func (h host) want(name, v string) {
	h.Helper()
	b, _ := os.ReadFile(filepath.Join(h.root, name))
	if got := strings.TrimSpace(string(b)); got != v {
		h.Fatalf("%s = %q, want %q", name, got, v)
	}
}

func (h host) open() *Manager {
	h.Helper()
	m, err := Open(h.root, h.journal)
	if err != nil {
		h.Fatal(err)
	}
	return m
}

func (h host) apply(m *Manager, c ...Change) {
	h.Helper()
	if err := m.Apply("p", c); err != nil {
		h.Fatal(err)
	}
}

func TestApplyRevert(t *testing.T) {
	h := newHost(t)
	m := h.open()
	h.apply(m, Change{swap, "150"}, Change{"sysctl:vm.page-cluster", "0"})
	h.want("proc/sys/vm/swappiness", "150")
	if r, err := m.Revert("other"); err != nil || r.Restored != 0 || len(m.Entries()) != 2 {
		t.Fatal(r, err)
	}
	if r, err := m.Revert("p"); err != nil || r.Restored != 2 {
		t.Fatal(r, err)
	}
	h.want("proc/sys/vm/swappiness", "60")
	h.want("proc/sys/vm/page-cluster", "3")
}

func TestCrashRecovery(t *testing.T) {
	h := newHost(t)
	h.apply(h.open(), Change{swap, "150"})
	m := h.open() // new process, same boot
	if r, err := m.Revert(""); err != nil || r.Restored != 1 {
		t.Fatal(r, err)
	}
	h.want("proc/sys/vm/swappiness", "60")
	if len(h.open().Entries()) != 0 {
		t.Fatal("journal not cleared")
	}
}

func TestRebootDropsJournal(t *testing.T) {
	h := newHost(t)
	h.apply(h.open(), Change{swap, "150"})
	h.put("proc/sys/kernel/random/boot_id", "boot-b")
	if _, err := h.open().Revert(""); err != nil {
		t.Fatal(err)
	}
	h.want("proc/sys/vm/swappiness", "150") // coincidence, not ours
}

func TestAdministratorWins(t *testing.T) {
	h := newHost(t)
	m := h.open()
	h.apply(m, Change{swap, "150"})
	h.put("proc/sys/vm/swappiness", "100")
	if r, err := m.Revert(""); err != nil || r.Foreign != 1 {
		t.Fatal(r, err)
	}
	h.want("proc/sys/vm/swappiness", "100")
}

func TestBatchIsAtomic(t *testing.T) {
	h := newHost(t)
	m := h.open()
	if m.Apply("p", []Change{{swap, "150"}, {"sysctl:vm.page-cluster", "99"}}) == nil {
		t.Fatal("accepted bad value")
	}
	h.want("proc/sys/vm/swappiness", "60")
	if len(m.Entries()) != 0 {
		t.Fatal("entries left behind")
	}
}

func TestPartialWriteFailureRollsBack(t *testing.T) {
	h := newHost(t)
	h.put("proc/5/task/5/stat", stat)
	m := h.open()
	m.getPrio = func(string, int) (int, error) { return 0, nil }
	m.setPrio = func(string, int, int) error { return errors.New("denied") }
	if m.Apply("p", []Change{{swap, "150"}, {"nice:5/5/777", "10"}}) == nil {
		t.Fatal("expected failure")
	}
	h.want("proc/sys/vm/swappiness", "60")
	if len(m.Entries()) != 0 {
		t.Fatal(m.Entries())
	}
}

func TestNoJournalNoWrite(t *testing.T) {
	h := newHost(t)
	h.journal = filepath.Join(t.TempDir(), "missing", "journal")
	if h.open().Apply("p", []Change{{swap, "150"}}) == nil {
		t.Fatal("wrote without a journal")
	}
	h.want("proc/sys/vm/swappiness", "60")
}

func TestCorruptJournalRefused(t *testing.T) {
	h := newHost(t)
	os.WriteFile(h.journal, []byte("{"), 0o600)
	if _, err := Open(h.root, h.journal); err == nil {
		t.Fatal("accepted")
	}
}

func TestAllowlist(t *testing.T) {
	h := newHost(t)
	h.put("proc/sys/kernel/randomize_va_space", "2")
	m := h.open()
	for _, c := range []Change{
		{"sysctl:kernel.randomize_va_space", "0"}, {"sysctl:vm.swappiness/../x", "1"},
		{swap, "201"}, {swap, "-1"}, {swap, "x"},
		{"governor:../x", "performance"}, {"memory.high:../../x", "100000000"},
		{"nice:1/1/777", "5"}, {"file:/etc/passwd", "x"}, {"", ""},
	} {
		if m.Apply("p", []Change{c}) == nil {
			t.Errorf("accepted %v", c)
		}
	}
}

func TestCgroupLimit(t *testing.T) {
	h := newHost(t)
	h.put("sys/fs/cgroup/a/memory.high", "max")
	h.put("sys/fs/cgroup/a/memory.current", "1000000000")
	m := h.open()
	if m.Apply("p", []Change{{"memory.high:a", "104857600"}}) == nil {
		t.Fatal("accepted a limit far below usage")
	}
	h.apply(m, Change{"memory.high:a", "1073741824"})
	m.Revert("")
	h.want("sys/fs/cgroup/a/memory.high", "max")
}

const stat = "5 (x) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 777 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0"

func TestNice(t *testing.T) {
	h := newHost(t)
	h.put("proc/5/task/5/stat", stat)
	m := h.open()
	nice := 0
	m.getPrio = func(string, int) (int, error) { return nice, nil }
	m.setPrio = func(_ string, _, v int) error { nice = v; return nil }
	if m.Apply("p", []Change{{"nice:5/5/777", "-5"}}) == nil {
		t.Fatal("raised priority")
	}
	if m.Apply("p", []Change{{"nice:5/5/778", "10"}}) == nil {
		t.Fatal("touched a reused ID")
	}
	h.apply(m, Change{"nice:5/5/777", "10"})
	if nice != 10 {
		t.Fatal(nice)
	}
	if r, _ := m.Revert(""); r.Restored != 1 || nice != 0 {
		t.Fatal(r, nice)
	}
	h.put("proc/5/task/5/stat", strings.TrimSuffix(stat, " 0 0 0 0")+" 0 1 1 0")
	if m.Apply("p", []Change{{"nice:5/5/777", "10"}}) == nil {
		t.Fatal("touched a real-time task")
	}
}

func TestLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	f, err := Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(p); !errors.Is(err, ErrLocked) {
		t.Fatal(err)
	}
	f.Close()
	if f, err = Lock(p); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// Exercises the real system calls on a child process. Lowering priority needs no privilege.
func TestRealPriorities(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	pid := cmd.Process.Pid
	low, _ := strconv.Atoi(IOPriority(7))
	for kind, v := range map[string]int{"nice": 19, "ioprio": low} {
		if err := setPrio(kind, pid, v); err != nil {
			t.Fatal(kind, err)
		}
		if got, err := getPrio(kind, pid); err != nil || got != v {
			t.Fatal(kind, got, err)
		}
		if _, err := getPrio(kind, 1<<30); !errors.Is(err, syscall.ESRCH) {
			t.Fatal(kind, err)
		}
	}
}
