package config

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/core"
)

func TestPortableDefaults(t *testing.T) {
	b, err := defaultSource()
	if err != nil || !AutomaticReserve(b) || bytes.Contains(b, []byte("desktop_baseline_gb")) || bytes.Contains(b, []byte("target_mb")) {
		t.Fatal(err)
	}
	var threshold int64
	for _, m := range []int64{0, 1, 1024, 4096, 8192, 12345, 16 << 10, 18765, 24 << 10, 36 << 10, 128 << 10, 1 << 20} {
		cfg, err := decodeFor(b, m)
		if err != nil || cfg.Validate() != nil {
			t.Fatal(m, err)
		}
		cpu := capacity.CPU{Physical: 16, Logical: 32, Active: 12}
		l, want := cfg.Limits(m, cpu), capacity.Calculate(m, cpu, capacity.Policy{})
		if l != want || cfg.BudgetMB(m) != l.NormalMiB || cfg.ExclusiveBudgetMB(m) != l.ExclusiveMiB {
			t.Fatal(m, l, want)
		}
		if cfg.Browser.Memory.EmergencyMB < threshold {
			t.Fatal("threshold decreased", m)
		}
		threshold = cfg.Browser.Memory.EmergencyMB
		if m == 24<<10 && (threshold != 4000 || l.NormalMiB != 15<<10) {
			t.Fatal(threshold, l)
		}
		if m == 8192 && threshold >= 4000 {
			t.Fatal("small machine did not adapt")
		}
	}
}

func TestAutomaticAndFixedDeductions(t *testing.T) {
	for _, src := range []string{"resources: {physical_memory_gb: 16, emergency_reserve_gb: 0, desktop_baseline_gb: auto} # keep\n", "resources:\n  physical_memory_gb: 16\n  emergency_reserve_gb: 0 # keep\n"} {
		b := []byte(src)
		c, err := decodeFor(b, 32768)
		if err != nil || c.ReserveMB() != 0 || c.BudgetMB(32768) != 12288 || AutomaticReserve(b) {
			t.Fatal(c.Resources, err)
		}
		a, err := ResetReserve(b, 32768)
		if err != nil || !bytes.Contains(a, []byte("# keep")) || !AutomaticReserve(a) {
			t.Fatal(err)
		}
		c, err = decodeFor(a, 32768)
		if err != nil || c.ReserveMB() != 2048 || c.BudgetMB(32768) != 10240 {
			t.Fatal(c.Resources, err)
		}
		c, err = decodeFor(a, 8192)
		if err != nil || c.ReserveMB() != 1024 || c.BudgetMB(8192) != 5120 {
			t.Fatal(c.Resources, err)
		}
		if edited, err := ResetReserve(a, 8192); err != nil || edited != nil {
			t.Fatal("reset not idempotent")
		}
		fixed, err := EditReserve(a, 1024)
		if err != nil || AutomaticReserve(fixed) {
			t.Fatal(err)
		}
		c, err = decodeFor(fixed, 32768)
		if err != nil || c.ReserveMB() != 1024 {
			t.Fatal(c.Resources, err)
		}
	}
}

func TestConfiguredLimits(t *testing.T) {
	c, err := decodeFor([]byte("resources:\n  physical_memory_gb: 128\n  emergency_reserve_gb: 3\n  desktop_baseline_gb: 6\n  max_cpus: 2\n  unit_test_workers: 2\ncpu_slots:\n  build: 2\nbrowser:\n  memory:\n    warning_mb: 2200\n"), 8192)
	if err != nil || c.Validate() != nil {
		t.Fatal(err)
	}
	cpu := capacity.CPU{Physical: 15, Active: 15}
	l := c.Limits(8192, cpu)
	if l.CPUs != 2 || l.CapacityMiB != 8192 || l.NormalMiB != 0 || l.ExclusiveMiB != 5120 || c.Limits(0, cpu).CapacityMiB != 0 || c.CPURequest(core.KindBuild) != 2 || c.CPURequest(core.KindUnitTest) != 2 || c.CPURequest(core.KindLint) != 1 || c.Browser.Memory.WarningMB != 2200 || c.Browser.Memory.EmergencyMB != 4000 {
		t.Fatal(l, c.Resources, c.Browser.Memory)
	}
	for _, s := range []string{"resources: {physical_memory_gb: 0}", "resources: {physical_memory_gb: -1}", "resources: {physical_memory_gb: NaN}", "resources: {max_cpus: -1}", "cpu_slots: {build: 0}", "cpu_slots: {typo: 1}"} {
		c, err := decodeFor([]byte(s), 1<<20)
		if err == nil && c.Validate() == nil {
			t.Fatal(fmt.Sprintf("accepted %q", s))
		}
	}
}

func TestVersionedSettingsAndLogBounds(t *testing.T) {
	for _, s := range []string{"config_version: null", "resources: {max_cpus: null}", "config_version: 2", "config_version: 0", "logs: {mode: raw}", "logs: {max_kib: 0}", "logs: {max_kib: 257}", "logs: {retain_jobs: 129}", "logs: {retention_hours: 169}", "agents: {mcp_outside: direct}"} {
		cfg, err := decodeFor([]byte(s), 8192)
		if err == nil && cfg.Validate() == nil {
			t.Fatal("accepted", s)
		}
	}
	c, err := decodeFor([]byte("resources:\n  physical_memory_gb: auto\n"), 8192)
	if err != nil || c.Validate() != nil || c.FileVersion != FileVersion || c.Logs.Mode != "memory" || c.Agents.MCPFallback != "deny" {
		t.Fatal(c.Resources, err)
	}
}

func TestPortableConfigExample(t *testing.T) {
	src, err := os.ReadFile("../../configs/portable.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []int64{4096, 8192, 18432, 24576, 65536, 1048576} {
		c, err := decodeFor(src, m)
		if err != nil || c.Validate() != nil || !AutomaticReserve(src) || c.BudgetMB(m) != DefaultsFor(m).BudgetMB(m) || c.Agents.MCPOutside != "deny" || c.Agents.MCPFallback != "deny" || c.Logs.Mode != "memory" || c.Pressure.SwapoutWarnMiBPerSec != 62.5 || c.CPURequest(core.KindBuild) != 1 {
			t.Fatal(m, err, c.Validate())
		}
	}
}
