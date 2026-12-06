package main

import (
	"errors"
	"os"
	"path/filepath"
)

// dirs returns the state and runtime directories. They are not configurable,
// so that two daemons with different configurations still share one lock.
func dirs() (state, run string, err error) {
	if os.Geteuid() == 0 {
		return "/var/lib/optid", "/run/optid", nil
	}
	state = os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home := os.Getenv("HOME")
		if home == "" {
			return "", "", errors.New("HOME is not set")
		}
		state = filepath.Join(home, ".local/state")
	}
	state = filepath.Join(state, "optid")
	run = state
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		run = filepath.Join(d, "optid")
	}
	return state, run, nil
}

func makeDirs() (state, run string, err error) {
	if state, run, err = dirs(); err != nil {
		return
	}
	return state, run, errors.Join(os.MkdirAll(state, 0o700), os.MkdirAll(run, 0o700))
}
