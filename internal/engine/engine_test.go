package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"optid/internal/config"
	"optid/internal/metrics"
	"optid/internal/settings"
)

// rig drives the engine with simulated time against a fake host.
type rig struct {
	*testing.T
	e      *Engine
	cfg    *config.Config
	mgr    *settings.Manager
	root   string
	now    time.Time
	total  uint64
	s      metrics.Sample
	wl     string
	ledger *Ledger
}

func newRig(t *testing.T, controls int) *rig {
	c := config.Default()
	c.DryRun = false
	c.Policies.Swappiness.Enabled = true
	r := &rig{T: t, cfg: &c, root: t.TempDir(), now: time.Now(), wl: "memory-intensive"}
	r.write("proc/sys/vm/swappiness", "60")
	r.write("proc/sys/kernel/random/boot_id", "x")
	state := t.TempDir()
	var err error
	if r.mgr, err = settings.Open(r.root, filepath.Join(state, "j")); err != nil {
		t.Fatal(err)
	}
	r.ledger, _ = OpenLedger(filepath.Join(state, "l"))
	for range controls {
		r.ledger.Trials = append(r.ledger.Trials, Trial{Policy: "swappiness", Control: true, Verdict: Neutral})
	}
	r.e = New(&c, r.mgr, r.ledger, func(l, f string, a ...any) { t.Logf(l+" "+f, a...) })
	r.e.coin = func() float64 { return 1 }
	r.s.Swaps = []metrics.Swap{{Zram: true}}
	r.s.Rates.RefaultFile = 1000
	return r
}

func (r *rig) write(name, v string) {
	p := filepath.Join(r.root, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte(v+"\n"), 0o644)
}

func (r *rig) swappiness() string {
	b, _ := os.ReadFile(r.root + "/proc/sys/vm/swappiness")
	return strings.TrimSpace(string(b))
}

// run simulates secs seconds at a memory stall percentage.
func (r *rig) run(secs int, stall float64) {
	for range secs {
		r.now = r.now.Add(time.Second)
		r.total += uint64(stall * 1e4)
		r.s.Time = r.now
		r.s.CPUPercent = 50
		r.s.ContextTotal += 1000
		r.s.Pressure[metrics.Mem].Some = metrics.Stall{Avg10: stall, TotalUS: r.total}
		r.e.Step(&Input{Root: r.root, Cfg: r.cfg, Sample: &r.s, Get: r.mgr.Get, Workload: r.wl,
			Procs: func() []metrics.Proc { return nil }})
	}
}

func (r *rig) want(v string) {
	r.Helper()
	if got := r.swappiness(); got != v {
		r.Fatalf("swappiness %s, want %s", got, v)
	}
}

func (r *rig) last() Trial { return r.ledger.Trials[len(r.ledger.Trials)-1] }

func TestHealthySystemUntouched(t *testing.T) {
	r := newRig(t, 3)
	r.run(600, 0.5)
	r.want("60")
	if len(r.ledger.Trials) != 3 {
		t.Fatal("trial ran on a healthy system")
	}
}

func TestBriefSpikeIgnored(t *testing.T) {
	r := newRig(t, 3)
	r.run(60, 0)
	r.run(25, 20)
	r.run(60, 0)
	if r.e.trial != nil || len(r.ledger.Trials) != 3 {
		t.Fatal("reacted to a spike")
	}
}

func TestImprovementKeptThenReleased(t *testing.T) {
	r := newRig(t, 3)
	r.run(40, 20)
	r.want("150")
	r.run(60, 8)
	if r.last().Verdict != Improved {
		t.Fatalf("%+v", r.last())
	}
	r.want("150")
	r.run(60, 3) // between exit and enter: hysteresis holds it
	r.want("150")
	r.run(40, 0)
	r.want("60")
}

func TestRegressionRolledBack(t *testing.T) {
	r := newRig(t, 3)
	r.run(40, 20)
	r.run(60, 40)
	if r.last().Verdict != Regressed {
		t.Fatalf("%+v", r.last())
	}
	r.want("60")
	n := len(r.ledger.Trials)
	r.run(200, 40) // within cooldown
	if len(r.ledger.Trials) != n || r.e.trial != nil {
		t.Fatal("cooldown ignored")
	}
}

func TestNeutralRolledBack(t *testing.T) {
	r := newRig(t, 3)
	r.run(110, 20)
	if r.last().Verdict != Neutral {
		t.Fatalf("%+v", r.last())
	}
	r.want("60")
}

func TestWorkloadChangeInconclusive(t *testing.T) {
	r := newRig(t, 3)
	r.run(40, 20)
	r.wl = "idle"
	r.run(60, 2)
	if r.last().Verdict != Inconclusive {
		t.Fatalf("%+v", r.last())
	}
	r.want("60")
}

func TestControlsComeFirst(t *testing.T) {
	r := newRig(t, 0)
	r.run(40, 20)
	if r.e.trial == nil || !r.e.trial.Control {
		t.Fatal("first trial must be a control")
	}
	r.want("60")
}

func TestNaturalRecoveryIsNotCredited(t *testing.T) {
	r := newRig(t, 3)
	for i := range r.ledger.Trials {
		r.ledger.Trials[i].Delta = -60
	}
	r.run(40, 20)
	r.run(60, 8) // -60%, exactly as without any change
	if r.last().Verdict != Neutral {
		t.Fatalf("%+v", r.last())
	}
}

func TestDryRunNeverWrites(t *testing.T) {
	r := newRig(t, 3)
	r.cfg.DryRun = true
	r.run(600, 20)
	r.want("60")
	for _, x := range r.ledger.Trials {
		if !x.Control {
			t.Fatal("treated trial in dry run")
		}
	}
	if len(r.ledger.Trials) < 4 {
		t.Fatal("dry run did not simulate")
	}
}

func TestDryRunTrialsDisabledPolicies(t *testing.T) {
	r := newRig(t, 0)
	r.cfg.DryRun = true
	r.cfg.Policies.Swappiness.Enabled = false
	r.e = New(r.cfg, r.mgr, r.ledger, func(l, f string, a ...any) { t.Logf(l+" "+f, a...) })
	r.run(600, 20)
	r.want("60")
	if len(r.ledger.Trials) == 0 {
		t.Fatal("dry run skipped a disabled policy")
	}
}

func TestLearnsToStop(t *testing.T) {
	r := newRig(t, 3)
	for range 5 {
		r.ledger.Trials = append(r.ledger.Trials, Trial{Policy: "swappiness", Verdict: Neutral})
	}
	r.e = New(r.cfg, r.mgr, r.ledger, r.e.logf)
	r.run(200, 20)
	if r.e.trial != nil || r.e.states[0].suspended == "" {
		t.Fatal("ineffective policy not suspended")
	}
	r.want("60")
}

func TestAdministratorOverrideSuspends(t *testing.T) {
	r := newRig(t, 3)
	r.run(40, 20)
	r.write("proc/sys/vm/swappiness", "100")
	r.run(60, 20)
	r.want("100")
	if r.e.states[0].suspended == "" {
		t.Fatal("would fight the administrator")
	}
}

func TestRollbackAllPauses(t *testing.T) {
	r := newRig(t, 3)
	r.run(40, 20)
	if _, err := r.e.RollbackAll(); err != nil {
		t.Fatal(err)
	}
	r.run(600, 20)
	r.want("60")
}

func TestDiskSwapIneligible(t *testing.T) {
	r := newRig(t, 3)
	r.s.Swaps[0].Zram = false
	r.run(200, 20)
	r.want("60")
}

func TestLedgerBoundedAndPersistent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l")
	l, _ := OpenLedger(p)
	for range maxTrials + 10 {
		if err := l.add(Trial{Policy: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if l, err := OpenLedger(p); err != nil || len(l.Trials) != maxTrials {
		t.Fatal(err)
	}
}

func TestPredictLow(t *testing.T) {
	var h History
	now := time.Now()
	for i := range 20 {
		h.Push(&metrics.Sample{Time: now.Add(time.Duration(i) * time.Second), Memory: metrics.Memory{Available: uint64(1000 - 10*i)}}, "")
	}
	eta, ok := h.PredictLow(110)
	if !ok || eta.Round(time.Second) != 70*time.Second {
		t.Fatal(eta, ok)
	}
	for i := range 50 {
		h.Push(&metrics.Sample{Time: now.Add(time.Duration(20+i) * time.Second), Memory: metrics.Memory{Available: 800}}, "")
	}
	if _, ok := h.PredictLow(110); ok {
		t.Fatal("predicted from a flat trend")
	}
}

func TestIOPriorityNeedsCapableScheduler(t *testing.T) {
	c := config.Default()
	in := &Input{Cfg: &c, Sample: &metrics.Sample{Disks: []metrics.Disk{{Scheduler: "none"}}}}
	if ch, _ := planIOPriority(in); ch != nil {
		t.Fatal("placebo change proposed")
	}
}

// Deprioritising moves waiting rather than removing it: PSI stays at 100%, and
// only the other processes' wait shows the effect.
func TestNiceJudgedByOthersWaiting(t *testing.T) {
	for _, x := range []struct {
		after float64
		want  Verdict
	}{{0.1, Improved}, {0.5, Neutral}} {
		r := newRig(t, 0)
		r.ledger.Trials = []Trial{{Policy: "nice", Control: true, Verdict: Neutral}}
		r.cfg.Evaluation.MinControls = 1
		r.cfg.Policies.Nice.Enabled, r.cfg.Policies.Nice.Processes = true, []string{"bg"}
		r.e = New(r.cfg, r.mgr, r.ledger, r.e.logf)
		r.e.coin = func() float64 { return 1 }
		st := r.e.states[1]
		applied := false
		// Stands in for the real change; swappiness is merely something observable.
		st.plan = func(*Input) ([]settings.Change, string) {
			return []settings.Change{{Target: "sysctl:vm.swappiness", Value: "61"}}, "test"
		}
		var d metrics.RunDelay
		for range 140 {
			r.now = r.now.Add(time.Second)
			r.s.Time = r.now
			r.s.ContextTotal += 1000
			p := &r.s.Pressure[metrics.CPU].Some
			p.Avg10, p.TotalUS = 100, p.TotalUS+1e6
			applied = r.swappiness() == "61"
			wait := 0.5
			if applied {
				wait = x.after
			}
			d.Run += uint64(1e9 * (1 - wait))
			d.Wait += uint64(1e9 * wait)
			r.e.Step(&Input{Root: r.root, Cfg: r.cfg, Sample: &r.s, Get: r.mgr.Get, Workload: "cpu-intensive",
				RunDelays: func(skip func(string) bool) map[int]metrics.RunDelay {
					if !skip("bg") || skip("fg") {
						t.Fatal("wrong processes measured")
					}
					return map[int]metrics.RunDelay{7: d}
				}})
		}
		if got := r.last(); got.Policy != "nice" || got.Control || got.Verdict != x.want {
			t.Fatalf("want %s: %+v", x.want, got)
		}
		if kept := r.swappiness() == "61"; kept != (x.want == Improved) {
			t.Fatal("kept:", kept)
		}
	}
}

func TestLaggingAverageStartsNoTrial(t *testing.T) {
	r := newRig(t, 3)
	for range 100 { // avg10 high, but the cumulative counter is flat
		r.now = r.now.Add(time.Second)
		r.s.Time = r.now
		r.s.Pressure[metrics.Mem].Some.Avg10 = 20
		r.e.Step(&Input{Root: r.root, Cfg: r.cfg, Sample: &r.s, Get: r.mgr.Get, Workload: r.wl})
	}
	if r.e.trial != nil || len(r.ledger.Trials) != 3 {
		t.Fatal("trial without real stalls")
	}
}
