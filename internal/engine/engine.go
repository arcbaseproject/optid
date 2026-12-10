package engine

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"optid/internal/config"
	"optid/internal/metrics"
	"optid/internal/settings"
)

type state struct {
	policy
	above, below time.Time // when pressure crossed enter/exit, zero if it has not
	cooldown     time.Time // no new trial before this
	active       bool      // a proven change is in effect
	suspended    string    // why the policy is out of use
	note         string    // last decision
}

type running struct {
	Trial
	st      *state
	started time.Time
	measure time.Time // zero while stabilising
	// For yield policies: the last snapshot, and whether the baseline is still being taken.
	delays   map[int]metrics.RunDelay
	baseline bool
}

// Engine runs at most one trial at a time, so that an effect has one cause.
type Engine struct {
	cfg    *config.Config
	mgr    *settings.Manager
	ledger *Ledger
	logf   func(level, format string, a ...any)
	coin   func() float64

	Hist   History
	states []*state
	trial  *running
	paused bool
}

func New(cfg *config.Config, mgr *settings.Manager, l *Ledger, logf func(level, format string, a ...any)) *Engine {
	e := &Engine{cfg: cfg, mgr: mgr, ledger: l, logf: logf, coin: rand.Float64}
	for _, p := range policies(cfg) {
		// A dry run changes nothing, so every policy can collect control trials.
		if p.cfg.Enabled || cfg.DryRun {
			e.states = append(e.states, &state{policy: p, suspended: l.condemned(p.name)})
		}
	}
	return e
}

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

// Step advances the engine by one sample.
func (e *Engine) Step(in *Input) {
	now := in.Sample.Time
	e.Hist.Push(in.Sample, in.Workload)
	for _, st := range e.states {
		psi := in.Sample.Pressure[st.res].Some.Avg10
		track(&st.above, psi >= st.cfg.Enter, now)
		track(&st.below, psi <= st.cfg.Exit, now)
	}
	if e.paused {
		return
	}
	if e.trial != nil {
		e.advance(in, now)
		return // nothing else changes while measuring
	}
	for _, st := range e.states {
		if st.active && held(st.below, now, st.cfg.Sustain) {
			e.logf("info", "%s: pressure has passed, restoring", st.name)
			e.revert(st, now)
		}
	}
	for _, st := range e.states {
		if e.consider(st, in, now) {
			return
		}
	}
}

func track(since *time.Time, on bool, now time.Time) {
	if !on {
		*since = time.Time{}
	} else if since.IsZero() {
		*since = now
	}
}

func held(since, now time.Time, secs int) bool {
	return !since.IsZero() && now.Sub(since) >= seconds(secs)
}

// consider starts a trial if the policy is due one.
func (e *Engine) consider(st *state, in *Input, now time.Time) bool {
	ev := &e.cfg.Evaluation
	// Pressure must also last the whole baseline, or the baseline would include healthy time.
	if st.active || st.suspended != "" || now.Before(st.cooldown) || !held(st.above, now, max(st.cfg.Sustain, ev.Baseline)) {
		return false
	}
	skip := func(why string) bool {
		if why != st.note {
			st.note = why
			e.logf("info", "%s: no action: %s", st.name, why)
		}
		return false
	}
	if len(st.cfg.Workloads) > 0 && !slices.Contains(st.cfg.Workloads, in.Workload) {
		return skip("not enabled for workload " + in.Workload)
	}
	base, ok := e.Hist.Window(now.Add(-seconds(ev.Baseline)))
	if !ok || base.Seconds < 0.7*float64(ev.Baseline) {
		return skip("not enough samples for a baseline")
	}
	// avg10 lags, so stalls may already have ended.
	if base.Some[st.res] < st.cfg.Enter {
		return skip("pressure is already easing")
	}
	if base.Workload == "" {
		return skip("workload is changing")
	}
	changes, reason := st.plan(in)
	if len(changes) == 0 {
		return skip(reason)
	}

	if st.yield != nil {
		e.trial = &running{st: st, started: now, baseline: true, delays: e.delays(st, in)}
		return true
	}
	return e.begin(st, now, base, changes, reason)
}

func (e *Engine) delays(st *state, in *Input) map[int]metrics.RunDelay {
	return in.RunDelays(func(name string) bool { return config.Match(st.yield, name) })
}

// begin applies the changes, unless this is a control, and starts measuring.
func (e *Engine) begin(st *state, now time.Time, base Window, changes []settings.Change, reason string) bool {
	ev := &e.cfg.Evaluation
	_, controls := e.ledger.natural(st.name)
	control := e.cfg.DryRun || controls < ev.MinControls || e.coin() < ev.ControlFraction
	st.note = reason
	if control {
		why := "control trial, changing nothing"
		if e.cfg.DryRun {
			why = "dry run"
		}
		e.logf("info", "%s: [%s] would set %s because %s", st.name, why, e.describe(changes), reason)
	} else {
		desc := e.describe(changes)
		if err := e.mgr.Apply(st.name, changes); err != nil {
			e.logf("warn", "%s: not applied: %v", st.name, err)
			st.note = err.Error()
			st.cooldown = now.Add(seconds(st.cfg.Cooldown))
			return false
		}
		e.logf("info", "%s: set %s because %s", st.name, desc, reason)
	}
	e.trial = &running{st: st, started: now,
		Trial: Trial{Policy: st.name, Control: control, Time: now, Reason: reason, Before: base,
			Target: metrics.ResourceNames[st.res] + " stall", BeforeTarget: base.Some[st.res]}}
	return true
}

func (e *Engine) describe(changes []settings.Change) string {
	var parts []string
	for i, c := range changes {
		if i == 3 {
			parts = append(parts, fmt.Sprintf("and %d more", len(changes)-i))
			break
		}
		cur, _ := e.mgr.Get(c.Target)
		parts = append(parts, fmt.Sprintf("%s from %s to %s", c.Target, cur, c.Value))
	}
	return strings.Join(parts, ", ")
}

// finishBaseline ends a yield policy's baseline and begins its trial, if the
// case for one still stands.
func (e *Engine) finishBaseline(t *running, in *Input, now time.Time) {
	st := t.st
	wait, ok := metrics.WaitPercent(t.delays, e.delays(st, in))
	base, ok2 := e.Hist.Window(t.started)
	changes, reason := st.plan(in)
	if !ok || !ok2 || len(changes) == 0 || st.above.IsZero() {
		st.note = "contention passed, or nothing else is waiting for a CPU"
		st.cooldown = now.Add(seconds(st.cfg.Cooldown))
		return
	}
	if e.begin(st, now, base, changes, reason) {
		e.trial.Target, e.trial.BeforeTarget = "CPU wait of other processes", wait
	}
}

// advance moves the running trial along and settles it when measured.
func (e *Engine) advance(in *Input, now time.Time) {
	t, ev := e.trial, &e.cfg.Evaluation
	if t.baseline {
		if now.Sub(t.started) >= seconds(ev.Baseline) {
			e.trial = nil
			e.finishBaseline(t, in, now)
		}
		return
	}
	if t.measure.IsZero() {
		if now.Sub(t.started) >= seconds(ev.Stabilize) {
			t.measure = now
			if t.st.yield != nil {
				t.delays = e.delays(t.st, in)
			}
		}
		return
	}
	if now.Sub(t.measure) < seconds(ev.Measure) {
		return
	}
	e.trial = nil
	st := t.st
	natural, _ := e.ledger.natural(st.name)
	var ok bool
	t.After, ok = e.Hist.Window(t.measure)
	t.AfterTarget = t.After.Some[st.res]
	if st.yield != nil && ok {
		t.AfterTarget, ok = metrics.WaitPercent(t.delays, e.delays(st, in))
	}
	if ok {
		t.Delta, t.Verdict, t.Detail = judge(ev, &t.Trial, natural)
	} else {
		t.Verdict, t.Detail = Inconclusive, "too few samples"
	}
	if err := e.ledger.add(t.Trial); err != nil {
		e.logf("warn", "saving trial: %v", err)
	}
	st.cooldown = now.Add(seconds(st.cfg.Cooldown))
	st.note = fmt.Sprintf("%s: %s", t.Verdict, t.Detail)
	if t.Control {
		e.logf("info", "%s: control trial done: %s", st.name, t.Detail)
		return
	}
	e.logf("info", "%s: %s", st.name, st.note)
	if t.Verdict == Improved {
		st.active = true
		return
	}
	// Anything not shown to help is undone.
	e.revert(st, now)
	if st.suspended == "" {
		if st.suspended = e.ledger.condemned(st.name); st.suspended != "" {
			e.logf("warn", "%s: suspended: %s", st.name, st.suspended)
		}
	}
}

func (e *Engine) revert(st *state, now time.Time) {
	st.active = false
	st.cooldown = now.Add(seconds(st.cfg.Cooldown))
	r, err := e.mgr.Revert(st.name)
	if err != nil {
		e.logf("warn", "%s: rollback incomplete: %v", st.name, err)
		st.suspended = "rollback failed"
	}
	if r.Foreign > 0 {
		st.suspended = "something else changed the same setting"
		e.logf("warn", "%s: suspended: %s", st.name, st.suspended)
	}
}

// RollbackAll restores everything and stops making changes.
func (e *Engine) RollbackAll() (settings.Result, error) {
	e.paused, e.trial = true, nil
	for _, st := range e.states {
		st.active = false
	}
	return e.mgr.Revert("")
}

type PolicyStatus struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
}

func (e *Engine) Status(now time.Time) []PolicyStatus {
	out := []PolicyStatus{}
	for _, st := range e.states {
		s := PolicyStatus{st.name, "watching", st.note}
		switch {
		case e.paused:
			s.State = "paused by rollback"
		case st.suspended != "":
			s.State, s.Note = "suspended", st.suspended
		case e.trial != nil && e.trial.st == st && e.trial.baseline:
			s.State = "measuring baseline"
		case e.trial != nil && e.trial.st == st && e.trial.Control:
			s.State = "control trial"
		case e.trial != nil && e.trial.st == st:
			s.State = "trial"
		case st.active:
			s.State = "active"
		case now.Before(st.cooldown):
			s.State = "cooldown"
		}
		out = append(out, s)
	}
	return out
}

// Measuring reports whether a trial needs steady sampling.
func (e *Engine) Measuring() bool { return e.trial != nil }

// Pressured is true while an enabled policy is building up to a trial.
func (e *Engine) Pressured() bool {
	for _, st := range e.states {
		if !st.above.IsZero() && st.suspended == "" {
			return true
		}
	}
	return false
}
