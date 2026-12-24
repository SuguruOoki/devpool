package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/paths"
)

func TestReserveOldDaemonReadOnly(t *testing.T) {
	t.Setenv("DEVPOOL_HOME", t.TempDir())
	p := paths.Resolve()
	if err := os.MkdirAll(p.Config, 0700); err != nil {
		t.Fatal(err)
	}
	const original = "resources:\n  emergency_reserve_gb: 2\n"
	if err := os.WriteFile(p.ConfigFile(), []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := ipc.Listen(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		for range 2 {
			raw, err := l.Accept()
			if err != nil {
				done <- err
				return
			}
			c := ipc.Wrap(raw)
			raw.SetDeadline(time.Now().Add(3 * time.Second))
			var req ipc.Request
			if err = c.Recv(&req); err == nil && req.Op == "config" {
				err = c.Send(ipc.Result(map[string]any{"paths": p, "config": map[string]any{"resources": map[string]int{"emergency_reserve_gb": 2}}}))
			}
			c.Close()
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	if b, err := activeBudget(p, 8192, false); err != nil || b == nil || b.ReserveMB != 2048 {
		t.Fatal(b, err)
	}
	if got := cmdReserve(parseFlags([]string{"reserve", "--reset"}, []string{"reset"}, nil)); got != exitUnavailable {
		t.Fatal(got)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(p.ConfigFile()); err != nil || string(b) != original {
		t.Fatal("old configuration changed", err)
	}
}

func TestSaveReservePreservesNewerEdits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	const newer = "# another editor\n"
	if err := os.WriteFile(path, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, prior := range [][]byte{nil, []byte("older")} {
		if _, err := saveReserve(path, prior, []byte("replacement")); err == nil {
			t.Fatalf("overwrote file with stale input %q", prior)
		}
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != newer {
		t.Fatalf("changed newer file: %q %v", b, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("unexpected backups: %v %v", files, err)
	}
}

func TestSaveReserveProtectsSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "external.yaml")
	path := filepath.Join(dir, "config.yaml")
	old := []byte("resources: {}\n")
	if err := os.WriteFile(target, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := saveReserve(path, old, []byte("new")); err == nil {
		t.Fatal("wrote to symlink")
	}
	if dst, err := os.Readlink(path); err != nil || dst != target {
		t.Fatalf("link replaced: %q %v", dst, err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != string(old) {
		t.Fatalf("target changed: %q %v", b, err)
	}
}

func TestSaveReserveNewAndExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if backup, err := saveReserve(path, nil, []byte("first")); err != nil || backup != "" {
		t.Fatal(backup, err)
	}
	if err := os.Symlink("missing", path+".bak.1"); err != nil {
		t.Fatal(err)
	}
	backup, err := saveReserve(path, []byte("first"), []byte("second"))
	if err != nil || backup != path+".bak.2" {
		t.Fatal(backup, err)
	}
	for f, want := range map[string]string{path: "second", backup: "first"} {
		if b, err := os.ReadFile(f); err != nil || string(b) != want {
			t.Errorf("%q -> %q %v", f, b, err)
		}
		if st, err := os.Stat(f); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("permissions: %v %v", st, err)
		}
	}
}
