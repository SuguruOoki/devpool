package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/SuguruOoki/devpool/internal/integrate"
	"github.com/SuguruOoki/devpool/internal/paths"
)

func TestUninstallGuard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVPOOL_HOME", home)
	t.Setenv("DEVPOOL_INTEGRATE_HOME", home)
	p := paths.Resolve()
	for _, d := range []string{p.Shims, p.Config, p.Cache, p.Bin} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int, args ...string) {
		t.Helper()
		if got := cmdUninstall(args); got != want {
			t.Fatalf("%v: %d want %d", args, got, want)
		}
		for _, d := range []string{p.Shims, p.Config, p.Cache} {
			if _, err := os.Stat(d); err != nil {
				t.Fatal(err)
			}
		}
	}
	check(exitOK, "--help", "--purge")
	check(exitUsage, "--purge", "typo")
	check(exitOK, "--purge", "--dry-run")
	bin := filepath.Join(p.Bin, "devpool")
	if err := os.WriteFile(bin, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	check(exitInternal, "--purge")
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(p.Data, integrate.ManifestFile)
	for _, bad := range []string{"{", `{"version":1,"items":{"unknown":{}}}`} {
		if err := os.WriteFile(record, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		check(exitInternal, "--purge")
	}
	link := filepath.Join(home, ".local", "bin", "pnpm")
	if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("external", link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(`{"version":1,"items":{"pnpm-shim":{"item":"pnpm-shim","link_applied":"shim","link_original":"original"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	check(exitInternal, "--purge")
	if target, err := os.Readlink(link); err != nil || target != "external" {
		t.Fatal("外部で変更されたリンクが壊れた")
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if cmdUninstall(nil) != exitOK {
		t.Fatal("uninstall")
	}
	if _, err := os.Stat(p.Shims); !os.IsNotExist(err) {
		t.Fatal("shims remain")
	}
	if _, err := os.Stat(p.Config); err != nil {
		t.Fatal(err)
	}
	if cmdUninstall([]string{"--purge"}) != exitOK {
		t.Fatal("purge")
	}
	for _, d := range []string{p.Data, p.Config, p.Cache} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatal(d)
		}
	}
}
