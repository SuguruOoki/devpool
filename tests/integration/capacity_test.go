package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCapacityFixedMac(t *testing.T) {
	if os.Getenv("DEVPOOL_TEST_FIXED_MAC") != "1" {
		t.Skip("run via scripts/test-phase1.sh with synthetic Mac")
	}
	e := newEnv(t)
	src := "resources:\n  physical_memory_gb: 8\n  max_cpus: 3\n  emergency_reserve_gb: 2 # custom\npressure:\n  recovery_stable_seconds: 1\ncpu_slots:\n  build: 4\n"
	file := filepath.Join(e.home, "config", "config.yaml")
	write(t, file, src)
	before := treeHash(t, e.home)
	out, rc := e.run("", "config", "capacity", "--json")
	var report struct {
		CPU struct {
			Physical, Logical, Active int
			Busy                      int `json:"busy_permille"`
		} `json:"cpu"`
		Configured, Automatic struct {
			Memory  int `json:"capacity_mib"`
			Reserve int `json:"reserve_mib"`
			CPUs    int `json:"cpus"`
		}
	}
	if rc != 0 || json.Unmarshal([]byte(out), &report) != nil || report.Configured.Memory != 8192 || report.Configured.Reserve != 2048 ||
		report.Automatic.Reserve != 1024 || report.Automatic.CPUs != 6 || report.Configured.CPUs != 3 || report.CPU.Physical != 8 || report.CPU.Logical != 16 || report.CPU.Busy != 250 {
		t.Fatal(rc, out)
	}
	if out, rc := e.run("", "config", "reserve", "--reset", "--dry-run", "--json"); rc != 0 || !strings.Contains(out, `"automatic": true`) {
		t.Fatal(rc, out)
	}
	if treeHash(t, e.home) != before {
		t.Fatal("read-only comparison modified state")
	}
	if out, rc := e.run("", "config", "reserve", "--reset", "--json"); rc != 0 || !strings.Contains(out, `"reserve_mb": 1024`) {
		t.Fatal(rc, out)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != strings.Replace(src, "2 # custom", "auto # custom", 1) {
		t.Fatal("unexpected edit", err)
	}
	if out, rc := e.run("", "up"); rc != 0 {
		t.Fatal(rc, out)
	}
	waitFor(t, 10*time.Second, func() bool {
		v, rc := e.run("", "queue", "--json")
		return rc == 0 && strings.Contains(v, `"admission": "normal"`)
	}, "cpu admission")
	// The estimate is larger than the CPU cap. No test process should start.
	out, rc = e.run("", "run", "--kind", "build", "--no-queue", "--", "touch", "unexpected")
	if rc != 75 || !strings.Contains(out, "CPU") {
		t.Fatal(rc, out)
	}
	if _, err := os.Stat(filepath.Join(e.root, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("rejected command executed")
	}
}
