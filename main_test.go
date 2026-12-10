package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The daemon runs unprivileged and dry here, so it cannot alter the host.
func TestDaemonLifecycle(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run the tests unprivileged")
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_RUNTIME_DIR", dir)
	cfg := filepath.Join(dir, "c.json")
	os.WriteFile(cfg, []byte(`{"policies":{"swappiness":{"enabled":true}}}`), 0o600)
	done := make(chan error, 1)
	go func() { done <- runDaemon(&options{config: cfg, dryRun: true}) }()

	var b []byte
	var err error
	for range 50 {
		if b, err = ask("status"); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	var s Status
	if err := json.Unmarshal(b, &s); err != nil || !s.DryRun || s.Sample == nil || len(s.Policies) != 6 { // dry run lists every policy
		t.Fatalf("%v %s", err, b)
	}
	if st, _ := os.Stat(filepath.Join(dir, "optid/socket")); st.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v", st.Mode())
	}
	if runDaemon(&options{config: cfg, dryRun: true}) == nil {
		t.Fatal("second instance started")
	}
	// A silent client must not block others for long.
	c, _ := net.Dial("unix", filepath.Join(dir, "optid/socket"))
	defer c.Close()
	if _, err := ask("status"); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := ask("bogus"); err == nil {
		t.Fatal("bogus command accepted")
	}
	p, _ := os.FindProcess(os.Getpid())
	p.Signal(os.Interrupt)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
}

func TestLiveModeNeedsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run the tests unprivileged")
	}
	cfg := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(cfg, []byte(`{"dry_run":false}`), 0o600)
	if runDaemon(&options{config: cfg}) == nil {
		t.Fatal("started live without root")
	}
}
