// Command optid is an adaptive, measurement-driven Linux resource daemon.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"

	"optid/internal/config"
)

var version = "dev"

const usage = `optid - adaptive, measurement-driven Linux resource daemon

Usage: optid [flags] <command>

Commands:
  run            run the daemon in the foreground
  status         show the running daemon's state
  monitor        print live metrics (no daemon or root needed)
  benchmark      measure the system, or a command: optid benchmark -- make -j8
  config check   validate the configuration
  rollback       restore every setting optid changed

Flags:
  --config FILE  configuration (default ` + config.DefaultPath + `)
  --dry-run      never change anything; alone, implies run
  --json         status: machine-readable output
  --interval N   monitor: seconds between lines (default 2)
  --count N      monitor: stop after N lines
  --duration N   benchmark: seconds to measure (default 60)
  --label TEXT   benchmark: name for this result
  --format F     benchmark: json or csv (default json)
  --output FILE  benchmark: write here instead of standard output
  --trials       benchmark: export the daemon's recorded trials instead
  --version, --help
`

type options struct {
	config, label, format, output string
	dryRun, json, trials, version bool
	interval, count, duration     int
	command                       []string // after --
}

func main() {
	if err := cli(os.Args[1:]); err != nil {
		if code, ok := errors.AsType[exitCode](err); ok {
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, "optid:", err)
		os.Exit(1)
	}
}

// exitCode passes a benchmarked command's status through.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func cli(args []string) error {
	var o options
	if i := slices.Index(args, "--"); i >= 0 {
		args, o.command = args[:i], args[i+1:]
	}
	fs := flag.NewFlagSet("optid", flag.ContinueOnError)
	fs.Usage = func() { fmt.Print(usage) }
	fs.StringVar(&o.config, "config", "", "")
	fs.BoolVar(&o.dryRun, "dry-run", false, "")
	fs.BoolVar(&o.json, "json", false, "")
	fs.BoolVar(&o.trials, "trials", false, "")
	fs.BoolVar(&o.version, "version", false, "")
	fs.IntVar(&o.interval, "interval", 2, "")
	fs.IntVar(&o.count, "count", 0, "")
	fs.IntVar(&o.duration, "duration", 60, "")
	fs.StringVar(&o.label, "label", "", "")
	fs.StringVar(&o.format, "format", "json", "")
	fs.StringVar(&o.output, "output", "", "")

	// Flags may come before or after the command.
	var words []string
	for {
		if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
			return nil
		} else if err != nil {
			return exitCode(2)
		}
		if fs.NArg() == 0 {
			break
		}
		words = append(words, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if o.version {
		fmt.Println("optid", version)
		return nil
	}
	cmd := ""
	if len(words) > 0 {
		cmd = words[0]
	} else if o.dryRun {
		cmd = "run"
	}
	if len(words) > 1 && cmd != "config" {
		return fmt.Errorf("unexpected argument %q", words[1])
	}
	switch cmd {
	case "run":
		return runDaemon(&o)
	case "status":
		return status(&o)
	case "monitor":
		return monitor(&o)
	case "benchmark":
		return benchmark(&o)
	case "rollback":
		return rollback()
	case "config":
		if len(words) != 2 || words[1] != "check" {
			return errors.New("usage: optid config check")
		}
		c, err := config.Load(o.config)
		if err == nil {
			fmt.Printf("configuration is valid (dry_run=%t)\n", c.DryRun)
		}
		return err
	case "", "help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q; see optid --help", cmd)
}
