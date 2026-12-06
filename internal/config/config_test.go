package config

import (
	"os"
	"path/filepath"
	"testing"
)

func load(t *testing.T, s string) (Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestDefaultsAreSafe(t *testing.T) {
	c, err := load(t, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p := c.Policies
	if !c.DryRun || p.Swappiness.Enabled || p.PageCluster.Enabled || p.Governor.Enabled ||
		p.Nice.Enabled || p.IOPriority.Enabled || p.CgroupMemory.Enabled {
		t.Fatal("defaults must be dry-run with every policy off")
	}
}

func TestPartialPolicyKeepsDefaults(t *testing.T) {
	c, err := load(t, `{"policies":{"swappiness":{"enabled":true}},"workloads":[{"name":"gaming","processes":["x"]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if s := c.Policies.Swappiness; !s.Enabled || s.Enter != 5 || s.Target != 150 {
		t.Fatalf("%+v", s)
	}
	if len(c.Workloads) != 2 || c.Workloads[0].Processes[0] != "x" {
		t.Fatalf("override failed: %+v", c.Workloads)
	}
}

func TestRejects(t *testing.T) {
	for _, s := range []string{
		`{"dry_runn":false}`, `{} {}`, `{`,
		`{"intervals":{"idle":0}}`, `{"log_level":"loud"}`,
		`{"policies":{"swappiness":{"target":201}}}`,
		`{"policies":{"swappiness":{"enter":1,"exit":2}}}`,
		`{"policies":{"nice":{"enabled":true}}}`,
		`{"policies":{"nice":{"processes":["[" ]}}}`,
		`{"policies":{"cgroup_memory":{"groups":[{"path":"../x","high_mib":100}]}}}`,
		`{"policies":{"cgroup_memory":{"groups":[{"path":".","high_mib":100}]}}}`,
		`{"policies":{"governor":{"workloads":["nope"]}}}`,
		`{"workloads":[{"name":"idle","processes":["x"]}]}`,
	} {
		if _, err := load(t, s); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("accepted missing explicit path")
	}
}

func TestShippedConfig(t *testing.T) {
	c, err := Load("../../config.json")
	if err != nil {
		t.Fatal(err)
	}
	if !c.DryRun {
		t.Fatal("shipped config must be dry-run")
	}
}
