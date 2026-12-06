package workload

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"optid/internal/config"
	"optid/internal/metrics"
)

func cfg(t *testing.T) *config.Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c")
	os.WriteFile(p, []byte("{}"), 0o600)
	c, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return &c
}

func sample(cpu, pc, pm, pi float64) *metrics.Sample {
	s := &metrics.Sample{CPUPercent: cpu, Memory: metrics.Memory{Total: 100, Available: 60}}
	for i, v := range []float64{pc, pm, pi} {
		s.Pressure[i].Some.Avg10 = v
	}
	return s
}

func TestClassify(t *testing.T) {
	for _, x := range []struct {
		want           string
		cpu, c, m, io_ float64
	}{
		{"idle", 1, 0, 0, 0}, {"normal", 20, 1, 0, 0}, {"cpu-intensive", 95, 5, 0, 0},
		{"memory-intensive", 20, 0, 20, 0}, {"io-intensive", 10, 0, 0, 20}, {"mixed", 95, 20, 20, 0},
	} {
		got, conf := New(cfg(t)).classify(sample(x.cpu, x.c, x.m, x.io_))
		if got != x.want || conf < 0 || conf > 1 {
			t.Errorf("%+v: got %s %.2f", x, got, conf)
		}
	}
}

func TestProcessNameAloneIsNotEnough(t *testing.T) {
	c := New(cfg(t))
	c.Scan([]metrics.Proc{{Name: "cc1", CPU: 100}})
	if n, _ := c.classify(sample(1, 0, 0, 0)); n == "compilation" {
		t.Fatal("classified on name alone")
	}
	s := sample(80, 10, 0, 0)
	s.Rates.MinorFaults = 50000
	if n, _ := c.classify(s); n != "compilation" {
		t.Fatal(n)
	}
}

func TestDwell(t *testing.T) {
	c := New(cfg(t))
	now := time.Now()
	at := func(sec int, cpu float64) string {
		s := sample(cpu, 0, 0, 0)
		s.Time = now.Add(time.Duration(sec) * time.Second)
		return c.Update(s).Name
	}
	at(0, 20)
	if at(5, 99) != "normal" || at(10, 20) != "normal" || at(15, 99) != "normal" || at(29, 99) != "normal" {
		t.Fatal("switched before dwell")
	}
	if at(31, 99) != "cpu-intensive" {
		t.Fatal("did not switch after dwell")
	}
}
