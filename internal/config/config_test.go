package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/paths"
)

func TestDefaultRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEVPOOL_HOME", dir)
	p := paths.Resolve()
	if err := p.EnsureAll(); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteDefault(p); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) > 0 {
		t.Errorf("default config has warnings: %v", cfg.Warnings)
	}
	def := Default()
	if len(cfg.Conflicts) != len(def.Conflicts) || cfg.Browser.Memory != def.Browser.Memory || cfg.Resources.EmergencyReserveGB != def.Resources.EmergencyReserveGB {
		t.Fatalf("round trip mismatch: %+v", cfg)
	}
	// 2 回目はバックアップを作る
	backup, err := WriteDefault(p)
	if err != nil || backup == "" {
		t.Fatalf("backup: %q %v", backup, err)
	}
}

func TestUnknownKeyWarning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEVPOOL_HOME", dir)
	p := paths.Resolve()
	if err := p.EnsureAll(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.ConfigFile(), []byte("estimates:\n  unit-test: 100\nresources:\n  emergency_reserve_gb: 3\n  typo_key: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "estimates, resources.typo_key") {
		t.Errorf("warnings = %v", cfg.Warnings)
	}
	if cfg.Resources.EmergencyReserveGB != 3 {
		t.Errorf("known key not applied: %v", cfg.Resources.EmergencyReserveGB)
	}
}

func TestSwapConfigBackwardCompatible(t *testing.T) {
	t.Setenv("DEVPOOL_HOME", t.TempDir())
	p := paths.Resolve()
	if err := p.EnsureAll(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body              string
		pages, rate, used float64
		bad               bool
	}{
		{"swapout_warn_pages_per_sec: 123", 123, 0, 8192, false},
		{"swapout_warn_mib_per_sec: 12.5\n  swap_used_warn_mib: 1024", 0, 12.5, 1024, false},
		{"swap_used_warn_mib: 8192", 0, 62.5, 8192, false},
		{"swapout_warn_pages_per_sec: 4000\n  swapout_warn_mib_per_sec: 0", 4000, 0, 8192, false},
		{"swapout_warn_pages_per_sec: -1", 0, 0, 0, true},
		{"swapout_warn_pages_per_sec: 0\n  swap_used_warn_mib: 0", 0, 0, 0, false},
		{"swapout_warn_mib_per_sec: -1", 0, 0, 0, true},
		{"swap_used_warn_mib: -1", 0, 0, 0, true},
	} {
		if err := os.WriteFile(p.ConfigFile(), []byte("pressure:\n  "+tc.body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if tc.bad {
			if err == nil {
				t.Errorf("accepted: %s", tc.body)
			}
			continue
		}
		pc := c.Pressure
		if err != nil || len(c.Warnings) != 0 || pc.SwapoutWarnPagesPerSec != tc.pages || pc.SwapoutWarnMiBPerSec != tc.rate || pc.SwapUsedWarnMiB != tc.used {
			t.Errorf("config %q -> %+v %v", tc.body, pc, err)
		}
	}
}

func TestConfigWritesKeepExistingFiles(t *testing.T) {
	t.Setenv("DEVPOOL_HOME", t.TempDir())
	p := paths.Resolve()
	if err := p.EnsureAll(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "untouched")
	if err := os.Symlink(target, p.ConfigFile()); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteDefault(p); err == nil {
		t.Fatal("followed a config symlink")
	}
	project := Project{Name: "sample"}
	path := filepath.Join(p.Projects, "sample.yaml")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if AddProject(p, project) == nil {
		t.Fatal("followed a project symlink")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("wrote to the link target")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := AddProject(p, project); err != nil {
		t.Fatal(err)
	}
	if err := AddProject(p, project); !os.IsExist(err) {
		t.Fatal("duplicate registration", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("wrong permissions", err)
	}
}
