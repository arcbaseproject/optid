package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"syscall"
	"time"

	"optid/internal/config"
	"optid/internal/engine"
	"optid/internal/metrics"
	"optid/internal/settings"
	"optid/internal/workload"
)

// Status is what the daemon reports over its socket.
type Status struct {
	Version  string                `json:"version"`
	DryRun   bool                  `json:"dry_run"`
	Uptime   float64               `json:"uptime_seconds"`
	CPUTime  float64               `json:"self_cpu_seconds"`
	RSS      uint64                `json:"self_rss_bytes"`
	Workload workload.State        `json:"workload"`
	Sample   *metrics.Sample       `json:"sample"`
	Findings []engine.Finding      `json:"findings"`
	Policies []engine.PolicyStatus `json:"policies"`
	Changes  []settings.Entry      `json:"changes"`
}

type request struct {
	command string
	reply   chan any
}

func runDaemon(o *options) error {
	// One sampling loop needs little: these keep Go's own footprint down.
	runtime.GOMAXPROCS(1)
	debug.SetGCPercent(25)

	cfg, err := config.Load(o.config)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	if o.dryRun {
		cfg.DryRun = true
	}
	if !cfg.DryRun && os.Geteuid() != 0 {
		return errors.New("dry_run is off, which requires root")
	}
	levels := []string{"debug", "info", "warn"}
	minLevel := slices.Index(levels, cfg.LogLevel)
	logf := func(level, format string, a ...any) {
		if slices.Index(levels, level) >= minLevel {
			log.Printf("["+level+"] "+format, a...)
		}
	}

	stateDir, runDir, err := makeDirs()
	if err != nil {
		return err
	}
	lock, err := settings.Lock(filepath.Join(runDir, "lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	mgr, err := settings.Open("", filepath.Join(stateDir, "journal.json"))
	if err != nil {
		return err
	}
	if n := len(mgr.Entries()); n > 0 {
		r, err := mgr.Revert("")
		logf("warn", "recovered from an unclean exit: %d journaled, %d restored, %d left to their new owner", n, r.Restored, r.Foreign)
		if err != nil {
			return fmt.Errorf("recovery: %w", err)
		}
	}
	ledger, err := engine.OpenLedger(filepath.Join(stateDir, "trials.json"))
	if err != nil {
		return err
	}

	// Restores on every way out of this function, including a panic.
	defer func() {
		if r, err := mgr.Revert(""); err != nil {
			logf("warn", "rollback incomplete: %v", err)
		} else if r != (settings.Result{}) {
			logf("info", "rollback: %d restored, %d left to their new owner", r.Restored, r.Foreign)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)

	requests := make(chan request)
	ln, err := listen(filepath.Join(runDir, "socket"), requests)
	if err != nil {
		return err
	}
	defer ln.Close()

	var events <-chan struct{}
	if cfg.PSIEvents {
		if events, err = pressureEvents(&cfg); err != nil {
			logf("warn", "pressure events partly or wholly unavailable, polling instead: %v", err)
		}
	}

	started := time.Now()
	col := metrics.NewCollector("")
	cls := workload.New(&cfg)
	eng := engine.New(&cfg, mgr, ledger, logf)
	var (
		sample   *metrics.Sample
		procs    []metrics.Proc
		scanned  time.Time
		state    workload.State
		findings []engine.Finding
		warnPSI  = true
	)
	logf("info", "optid %s started (dry_run=%t)", version, cfg.DryRun)

	cycle := func() time.Duration {
		s, err := col.Collect()
		if err != nil {
			logf("warn", "collecting metrics: %v", err)
			return time.Duration(cfg.Intervals.Idle) * time.Second
		}
		sample = s
		if warnPSI && !s.Pressure[metrics.Mem].Available {
			logf("warn", "this kernel exposes no PSI (CONFIG_PSI, psi=1); policies will not act")
		}
		warnPSI = false
		io := s.Pressure[metrics.IO].Some.Avg10 >= cfg.Thresholds.IO
		scan := func() []metrics.Proc {
			procs, scanned = col.Processes(io), s.Time
			return procs
		}
		// An idle machine is scanned a quarter as often.
		every := time.Duration(cfg.Intervals.ProcessScan) * time.Second
		if state.Name == "idle" && s.CPUPercent < 10 {
			every *= 4
		}
		if s.Time.Sub(scanned) >= every {
			cls.Scan(scan())
		}
		old := state.Name
		state = cls.Update(s)
		if state.Name != old {
			logf("info", "workload: %s (confidence %.2f)", state.Name, state.Confidence)
		}
		eng.Step(&engine.Input{Cfg: &cfg, Sample: s, Procs: scan, Get: mgr.Get, Workload: state.Name, RunDelays: col.RunDelays})

		was := findings
		findings = engine.Analyze(&cfg, &eng.Hist, s, procs)
		for _, f := range findings {
			if !slices.ContainsFunc(was, func(o engine.Finding) bool { return o.Kind == f.Kind }) {
				logf("debug", "%s: %s", f.Kind, f.Detail)
			}
		}
		if eng.Measuring() || eng.Pressured() {
			return time.Duration(cfg.Intervals.Intensive) * time.Second
		}
		return workload.Interval(&cfg, state.Name)
	}

	timer := time.NewTimer(cycle())
	for {
		select {
		case <-stop:
			logf("info", "shutting down")
			return nil
		case <-timer.C:
			timer.Reset(cycle())
		case <-events:
			if sample == nil || time.Since(sample.Time) >= time.Second {
				timer.Reset(cycle())
			}
		case r := <-requests:
			switch r.command {
			case "status":
				cpu, rss := metrics.SelfUsage()
				b, err := json.Marshal(Status{version, cfg.DryRun, time.Since(started).Seconds(), cpu, rss,
					state, sample, findings, eng.Status(time.Now()), mgr.Entries()})
				if err != nil {
					r.reply <- map[string]string{"error": err.Error()}
				} else {
					r.reply <- json.RawMessage(b) // encoded here: sample is reused
				}
			case "rollback":
				res, err := eng.RollbackAll()
				logf("info", "rollback requested: %d restored; policies paused until restart", res.Restored)
				if err != nil {
					r.reply <- map[string]string{"error": err.Error()}
				} else {
					r.reply <- res
				}
			default:
				r.reply <- map[string]string{"error": "unknown command"}
			}
		}
	}
}

// listen serves one-line requests. The caller holds the instance lock, so an
// existing socket is stale. Only the owner may connect.
func listen(path string, out chan<- request) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	go func() {
		// One client at a time, each bounded by a deadline.
		for {
			c, err := ln.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(time.Second)
				continue
			}
			c.SetDeadline(time.Now().Add(2 * time.Second))
			sc := bufio.NewScanner(io.LimitReader(c, 64))
			if sc.Scan() {
				r := request{sc.Text(), make(chan any, 1)}
				out <- r
				json.NewEncoder(c).Encode(<-r.reply)
			}
			c.Close()
		}
	}()
	return ln, nil
}

// ask sends a command to the daemon run by this user.
func ask(command string) ([]byte, error) {
	_, run, err := dirs()
	if err != nil {
		return nil, err
	}
	c, err := net.Dial("unix", filepath.Join(run, "socket"))
	if err != nil {
		if _, serr := os.Stat("/run/optid"); os.Geteuid() != 0 && serr == nil {
			return nil, errors.New("the system daemon's socket is private to root; run this as root")
		}
		return nil, errors.New("the daemon is not running")
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintln(c, command)
	b, err := io.ReadAll(c)
	if err != nil {
		return nil, err
	}
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return nil, err
	}
	if e.Error != "" {
		return nil, errors.New(e.Error)
	}
	return b, nil
}
