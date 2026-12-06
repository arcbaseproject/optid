package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"optid/internal/config"
	"optid/internal/metrics"
	"optid/internal/settings"
)

type Verdict string

const (
	Improved     Verdict = "improved"
	Neutral      Verdict = "neutral"
	Regressed    Verdict = "regressed"
	Inconclusive Verdict = "inconclusive"
)

// Trial records one measured decision. A control trial changed nothing.
type Trial struct {
	Policy  string    `json:"policy"`
	Control bool      `json:"control"`
	Time    time.Time `json:"time"`
	Reason  string    `json:"reason"`
	Before  Window    `json:"before"`
	After   Window    `json:"after"`
	// Target is what the policy should reduce; BeforeTarget and AfterTarget are percentages of time.
	Target       string  `json:"target"`
	BeforeTarget float64 `json:"before_target"`
	AfterTarget  float64 `json:"after_target"`
	// Delta is the change in the target, as a percentage of the baseline.
	Delta   float64 `json:"delta_percent"`
	Verdict Verdict `json:"verdict"`
	Detail  string  `json:"detail"`
}

// judge compares two windows. natural is the mean Delta of control trials: what
// pressure does with no intervention. Policies fire when pressure peaks, so some
// improvement always follows; only the part beyond natural counts.
func judge(e *config.Evaluation, t *Trial, natural float64) (delta float64, v Verdict, detail string) {
	before, after := t.Before, t.After
	if t.BeforeTarget > 0 {
		delta = 100 * (t.AfterTarget - t.BeforeTarget) / t.BeforeTarget
	}
	for r := range before.Some {
		for _, x := range []struct {
			kind string
			b, a float64
		}{{"some", before.Some[r], after.Some[r]}, {"full", before.Full[r], after.Full[r]}} {
			if d := x.a - x.b; d >= e.MinChange && d >= x.b*e.RegressionPercent/100 {
				detail = fmt.Sprintf("%s %s stall rose %.1f%% to %.1f%%", metrics.ResourceNames[r], x.kind, x.b, x.a)
				v = Regressed
			}
		}
	}
	// Reported first as inconclusive: a different workload explains any change.
	switch {
	case before.Workload == "" || after.Workload != before.Workload:
		return delta, Inconclusive, "workload changed"
	case math.Abs(after.CPUPercent-before.CPUPercent) > e.CPUTolerance:
		return delta, Inconclusive, fmt.Sprintf("CPU use moved %.0f%% to %.0f%%", before.CPUPercent, after.CPUPercent)
	case math.Abs(after.SwitchRate-before.SwitchRate) > before.SwitchRate*e.RateTolerance/100:
		return delta, Inconclusive, "context-switch rate changed too much"
	case v == Regressed:
		return delta, v, detail
	}
	detail = fmt.Sprintf("%s %.1f%% to %.1f%% (%+.0f%%; without changes %+.0f%%)",
		t.Target, t.BeforeTarget, t.AfterTarget, delta, natural)
	if t.BeforeTarget-t.AfterTarget >= e.MinChange && natural-delta >= e.ImprovementPercent {
		return delta, Improved, detail
	}
	return delta, Neutral, detail
}

const (
	maxTrials = 200
	recent    = 5
)

// Ledger remembers trials across restarts; it is how optid learns.
type Ledger struct {
	path   string
	Trials []Trial
}

func OpenLedger(path string) (*Ledger, error) {
	l := &Ledger{path: path, Trials: []Trial{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &l.Trials)
	}
	if err != nil {
		return nil, fmt.Errorf("trial ledger %s: %w", path, err)
	}
	return l, nil
}

func (l *Ledger) add(t Trial) error {
	l.Trials = append(l.Trials, t)
	if d := len(l.Trials) - maxTrials; d > 0 {
		l.Trials = append(l.Trials[:0], l.Trials[d:]...)
	}
	b, err := json.Marshal(l.Trials)
	if err != nil {
		return err
	}
	return settings.WriteFile(l.path, b)
}

// natural averages conclusive control trials.
func (l *Ledger) natural(policy string) (mean float64, n int) {
	for _, t := range l.Trials {
		// A control's own Regressed verdict is data too: pressure rose unaided.
		if t.Policy == policy && t.Control && t.Verdict != Inconclusive {
			mean += t.Delta
			n++
		}
	}
	if n > 0 {
		mean /= float64(n)
	}
	return mean, n
}

// condemned reports why a policy should stop being tried, or "".
func (l *Ledger) condemned(policy string) string {
	n, good, bad := 0, 0, 0
	for i := len(l.Trials) - 1; i >= 0 && n < recent; i-- {
		t := l.Trials[i]
		if t.Policy != policy || t.Control || t.Verdict == Inconclusive {
			continue
		}
		n++
		switch t.Verdict {
		case Improved:
			good++
		case Regressed:
			bad++
		}
	}
	switch {
	case bad >= 3:
		return fmt.Sprintf("learned harmful: %d of the last %d trials regressed", bad, n)
	case n == recent && good == 0:
		return fmt.Sprintf("learned ineffective: none of the last %d trials improved", n)
	}
	return ""
}
