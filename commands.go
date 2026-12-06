package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"optid/internal/engine"
	"optid/internal/metrics"
	"optid/internal/settings"
)

func mib(b uint64) float64 { return float64(b) / (1 << 20) }

func status(o *options) error {
	b, err := ask("status")
	if err != nil {
		return err
	}
	if o.json {
		_, err = os.Stdout.Write(b)
		return err
	}
	var s Status
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	mode := "live"
	if s.DryRun {
		mode = "dry run"
	}
	fmt.Printf("optid %s, %s, up %s\n", s.Version, mode, time.Duration(s.Uptime*1e9).Round(time.Second))
	fmt.Printf("overhead   %.1f MiB resident, %.3f%% of one CPU\n", mib(s.RSS), 100*s.CPUTime/max(s.Uptime, 1))
	fmt.Printf("workload   %s (confidence %.2f)\n", s.Workload.Name, s.Workload.Confidence)
	if m := s.Sample; m != nil {
		printSample(m)
	}
	fmt.Println("findings")
	for _, f := range s.Findings {
		fmt.Printf("  %s: %s\n", f.Kind, f.Detail)
	}
	if len(s.Findings) == 0 {
		fmt.Println("  none, the system is healthy")
	}
	fmt.Println("policies")
	for _, p := range s.Policies {
		fmt.Printf("  %-14s %s  %s\n", p.Name, p.State, p.Note)
	}
	if len(s.Policies) == 0 {
		fmt.Println("  none enabled")
	}
	for _, c := range s.Changes {
		fmt.Printf("changed    %s from %s to %s (%s)\n", c.Target, c.Original, c.Applied, c.Policy)
	}
	return nil
}

func printSample(m *metrics.Sample) {
	fmt.Printf("cpu        %.1f%%, load %.2f %.2f %.2f", m.CPUPercent, m.Load[0], m.Load[1], m.Load[2])
	if m.TempC > 0 {
		fmt.Printf(", %.0f°C", m.TempC)
	}
	if m.FreqMHz > 0 {
		fmt.Printf(", %.0f MHz", m.FreqMHz)
	}
	fmt.Printf("\nmemory     %.0f of %.0f MiB available\n", mib(m.Memory.Available), mib(m.Memory.Total))
	for _, s := range m.Swaps {
		kind := "disk"
		if s.Zram {
			kind = "zram"
		}
		fmt.Printf("swap       %s (%s) %.0f of %.0f MiB used\n", s.Name, kind, mib(s.Used), mib(s.Size))
	}
	if z := m.Zram; z.Original > 0 {
		fmt.Printf("zram       %.2fx, %.1f MiB saved\n", z.Ratio(), float64(z.Saved())/(1<<20))
	}
	for i, p := range m.Pressure {
		if p.Available {
			fmt.Printf("pressure   %-6s some %.2f%% full %.2f%%\n", metrics.ResourceNames[i], p.Some.Avg10, p.Full.Avg10)
		}
	}
	for _, d := range m.Disks {
		fmt.Printf("disk       %s (%s, %s) %.0f%% busy, read %.1f write %.1f MiB/s\n",
			d.Name, d.Kind, d.Scheduler, d.UtilPercent, d.ReadBps/(1<<20), d.WriteBps/(1<<20))
	}
}

func interruptible() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func monitor(o *options) error {
	if o.interval < 1 || o.count < 0 {
		return errors.New("--interval must be at least 1 and --count not negative")
	}
	ctx, cancel := interruptible()
	defer cancel()
	c := metrics.NewCollector("")
	if _, err := c.Collect(); err != nil {
		return err
	}
	t := time.NewTicker(time.Duration(o.interval) * time.Second)
	defer t.Stop()
	for n := 0; o.count == 0 || n < o.count; n++ {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		s, err := c.Collect()
		if err != nil {
			return err
		}
		if n%20 == 0 {
			fmt.Println("   cpu%  avail-MiB | psi: cpu    mem     io | swap in/out pg/s | majflt/s  ctxsw/s | disk MiB/s")
		}
		p := &s.Pressure
		fmt.Printf("%7.1f %10.0f | %8.2f %6.2f %6.2f | %7.0f %8.0f | %8.0f %8.0f | %10.1f\n",
			s.CPUPercent, mib(s.Memory.Available), p[0].Some.Avg10, p[1].Some.Avg10, p[2].Some.Avg10,
			s.Rates.SwapInPages, s.Rates.SwapOutPages, s.Rates.MajorFaults, s.Rates.ContextSwitch, s.DiskBps()/(1<<20))
	}
	return nil
}

// Result is one benchmark run.
type Result struct {
	Label    string        `json:"label"`
	Start    time.Time     `json:"start"`
	Command  []string      `json:"command,omitempty"`
	ExitCode int           `json:"exit_code"`
	Elapsed  float64       `json:"elapsed_seconds"`
	Window   engine.Window `json:"window"`
	SelfCPU  float64       `json:"self_cpu_seconds"`
	SelfRSS  uint64        `json:"self_rss_bytes"`
}

var windowColumns = []string{"seconds", "cpu_percent", "disk_bytes_per_s", "context_switches_per_s", "available_mib",
	"cpu_some", "memory_some", "io_some", "cpu_full", "memory_full", "io_full"}

func windowRow(w engine.Window) (out []string) {
	for _, v := range append(append([]float64{w.Seconds, w.CPUPercent, w.DiskBps, w.SwitchRate, w.AvailableMiB}, w.Some[:]...), w.Full[:]...) {
		out = append(out, strconv.FormatFloat(v, 'f', 4, 64))
	}
	return out
}

func benchmark(o *options) (err error) {
	if o.duration < 2 || o.duration > 86400 {
		return errors.New("--duration must be 2..86400")
	}
	if o.format != "json" && o.format != "csv" {
		return errors.New("--format must be json or csv")
	}
	var out io.Writer = os.Stdout
	if o.output != "" {
		f, err := os.Create(o.output)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		out = f
	}
	if o.trials {
		return exportTrials(o, out)
	}
	ctx, cancel := interruptible()
	defer cancel()

	r := Result{Label: o.label, Start: time.Now(), Command: o.command}
	col := metrics.NewCollector("")
	var tot engine.Totals
	take := func() error {
		s, err := col.Collect()
		if err == nil {
			tot.Add(engine.NewPoint(s, ""))
		}
		return err
	}
	if err := take(); err != nil {
		return err
	}
	done := make(chan error, 1)
	if len(o.command) > 0 {
		cmd := exec.Command(o.command[0], o.command[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr // stdout carries the result
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { done <- cmd.Wait() }()
		go func() {
			<-ctx.Done()
			cmd.Process.Signal(syscall.SIGTERM)
		}()
	} else {
		go func() {
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(o.duration) * time.Second):
			}
			done <- nil
		}()
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var cmdErr error
loop:
	for {
		select {
		case <-t.C:
			if err := take(); err != nil {
				return err
			}
		case cmdErr = <-done:
			break loop
		}
	}
	r.Elapsed = time.Since(r.Start).Seconds()
	if cmdErr != nil {
		ee, ok := errors.AsType[*exec.ExitError](cmdErr)
		if !ok {
			return cmdErr
		}
		if r.ExitCode = ee.ExitCode(); r.ExitCode < 0 {
			r.ExitCode = 1
		}
	}
	if err := take(); err != nil {
		return err
	}
	r.Window, _ = tot.Window()
	r.SelfCPU, r.SelfRSS = metrics.SelfUsage()
	if o.format == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		err = enc.Encode(r)
	} else {
		w := csv.NewWriter(out)
		w.Write(append([]string{"label", "start", "exit_code", "elapsed_seconds", "self_cpu_seconds", "self_rss_bytes"}, windowColumns...))
		w.Write(append([]string{r.Label, r.Start.Format(time.RFC3339), strconv.Itoa(r.ExitCode), fmt.Sprintf("%.4f", r.Elapsed),
			fmt.Sprintf("%.4f", r.SelfCPU), strconv.FormatUint(r.SelfRSS, 10)}, windowRow(r.Window)...))
		w.Flush()
		err = w.Error()
	}
	if err == nil && r.ExitCode != 0 {
		return exitCode(r.ExitCode)
	}
	return err
}

func exportTrials(o *options, out io.Writer) error {
	state, _, err := dirs()
	if err != nil {
		return err
	}
	l, err := engine.OpenLedger(filepath.Join(state, "trials.json"))
	if err != nil {
		return err
	}
	if o.format == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(l.Trials)
	}
	w := csv.NewWriter(out)
	head := []string{"policy", "control", "time", "verdict", "delta_percent", "reason", "detail"}
	for _, p := range []string{"before_", "after_"} {
		for _, c := range windowColumns {
			head = append(head, p+c)
		}
	}
	w.Write(head)
	for _, t := range l.Trials {
		row := []string{t.Policy, strconv.FormatBool(t.Control), t.Time.Format(time.RFC3339), string(t.Verdict),
			fmt.Sprintf("%.2f", t.Delta), t.Reason, t.Detail}
		w.Write(append(append(row, windowRow(t.Before)...), windowRow(t.After)...))
	}
	w.Flush()
	return w.Error()
}

func rollback() error {
	state, run, err := makeDirs()
	if err != nil {
		return err
	}
	var r settings.Result
	lock, err := settings.Lock(filepath.Join(run, "lock"))
	switch {
	case errors.Is(err, settings.ErrLocked):
		b, err := ask("rollback")
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return err
		}
		fmt.Println("the running daemon rolled back and paused its policies until restarted")
	case err != nil:
		return err
	default:
		defer lock.Close()
		m, err := settings.Open("", filepath.Join(state, "journal.json"))
		if err != nil {
			return err
		}
		if r, err = m.Revert(""); err != nil {
			return err
		}
	}
	fmt.Printf("%d restored, %d left because something else changed them, %d no longer exist\n", r.Restored, r.Foreign, r.Gone)
	if os.Geteuid() != 0 {
		fmt.Println("note: only this user's daemon was considered; run as root for the system daemon")
	}
	return nil
}
