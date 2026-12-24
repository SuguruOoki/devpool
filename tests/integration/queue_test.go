package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
)

// Queue jobs behind a file barrier. Reads and cancellation must work even
// outside a Git repository without a package manager or project config.
func TestRunQueueLifecycle(t *testing.T) {
	e := newEnv(t)
	invoke := func(want int, args ...string) string {
		t.Helper()
		out, code := e.run(e.root, args...)
		if code != want {
			t.Fatalf("%v: got %d, want %d: %s", args, code, want, out)
		}
		return strings.TrimSpace(out)
	}
	submit := func(script string) string {
		t.Helper()
		id := invoke(0, "run", "--async", "--quiet", "--kind", "build", "--", "/bin/sh", "-c", script)
		if num, err := strconv.Atoi(id); err != nil || num < 1 {
			t.Fatal("bad job id", id)
		}
		return id
	}
	first := submit("touch active; while [ ! -e done ]; do sleep 0.1; done; echo first")
	waitFor(t, 20*time.Second, func() bool { _, err := os.Stat(filepath.Join(e.root, "active")); return err == nil }, "first job started")
	second := submit("echo second; exit 7")
	third := submit("touch unexpected")
	assertQueue := func(raw string) {
		t.Helper()
		var q daemon.QueueReport
		if err := json.Unmarshal([]byte(raw), &q); err != nil {
			t.Fatal(err, raw)
		}
		if len(q.Running) != 1 || len(q.Queued) != 2 || len(q.Explain) != 2 ||
			strconv.FormatInt(q.Running[0].ID, 10) != first ||
			strconv.FormatInt(q.Queued[0].ID, 10) != second ||
			strconv.FormatInt(q.Queued[1].ID, 10) != third ||
			q.Queued[0].WaitReason == "" || q.Queued[0].WaitCode == "" {
			t.Fatalf("wrong queue: %s", raw)
		}
	}
	invoke(0, "cancel", third, "--help")
	invoke(0, "cancel", third, "--dry-run")
	lines := strings.Split(invoke(0, "queue", "--watch", "--count", "2", "--interval", "1", "--json"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected two JSON records, got %d", len(lines))
	}
	for _, line := range lines {
		assertQueue(line)
	}
	if out := invoke(0, "explain", second); !strings.Contains(out, "上限") {
		t.Fatal(out)
	}
	invoke(core.ExitTempFail, "result", second)
	if out := invoke(0, "cancel", third, "--json"); !strings.Contains(out, "canceled") {
		t.Fatal(out)
	}
	invoke(core.ExitCanceled, "result", third, "--wait", "--quiet")
	write(t, filepath.Join(e.root, "done"), "ready")
	if out := invoke(0, "result", first, "--wait", "--quiet"); out != "" {
		t.Fatal("received child output without --follow", out)
	}
	if out := invoke(7, "result", second, "--wait", "--follow", "--quiet"); !strings.Contains(out, "second") {
		t.Fatal(out)
	}
	if out := invoke(0, "logs", first); !strings.Contains(out, "first") {
		t.Fatal(out)
	}
	var empty daemon.QueueReport
	if json.Unmarshal([]byte(invoke(0, "queue", "--json")), &empty) != nil || empty.Running == nil || empty.Queued == nil || empty.Explain == nil || len(empty.Running)+len(empty.Queued)+len(empty.Explain) != 0 {
		t.Fatal("completed jobs still active, or null lists")
	}
	if _, err := os.Stat(filepath.Join(e.root, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("canceled job ran")
	}
	invoke(0, "down")
	invoke(7, "result", second, "--wait", "--quiet")
	if out := invoke(0, "history", "--limit", "3", "--json"); !strings.Contains(out, "canceled") || !strings.Contains(out, "failed") || !strings.Contains(out, "succeeded") {
		t.Fatal(out)
	}
}

func TestRunCustomSideEffectsAreIndependent(t *testing.T) {
	e := newEnv(t)
	args := []string{"run", "--quiet", "--async", "--", "/bin/sh", "-c", "sleep 0.4; echo \"$VALUE\" > \"$VALUE\""}
	var ids []string
	for _, value := range []string{"alpha", "beta"} {
		out, code := e.runEnv(e.root, []string{"VALUE=" + value}, args...)
		if code != 0 {
			t.Fatal(out)
		}
		ids = append(ids, strings.TrimSpace(out))
	}
	if ids[0] == ids[1] {
		t.Fatal("custom commands were merged")
	}
	for _, id := range ids {
		if out, code := e.run("", "result", id, "--wait"); code != 0 {
			t.Fatal(out, code)
		}
	}
	waitFor(t, 20*time.Second, func() bool {
		for _, value := range []string{"alpha", "beta"} {
			data, err := os.ReadFile(filepath.Join(e.root, value))
			if err != nil || strings.TrimSpace(string(data)) != value {
				return false
			}
		}
		return true
	}, "two independent commands")
}

func TestHelpDoesNotRunOrStartDaemon(t *testing.T) {
	e := newEnv(t)
	before := treeHash(t, e.home)
	for _, cmd := range []string{"run", "queue", "cancel", "explain", "logs", "result", "history", "project", "down", "init", "up", "cleanup", "test", "build", "typecheck", "e2e", "lint", "preview", "release"} {
		if out, code := e.run("", cmd, "--help"); code != 0 || !strings.Contains(out, "devpool "+cmd) {
			t.Fatalf("%s: %d %s", cmd, code, out)
		}
	}
	for _, args := range [][]string{
		{"run", "--timeout", "-1", "--", "touch", "bad"},
		{"run", "--timeout", "0", "--", "touch", "bad"},
		{"run", "ignored", "--", "touch", "bad"},
		{"cancel", "1", "--", "2"},
		{"queue", "--count", "2"},
		{"queue", "--watch", "--interval", "0"},
	} {
		if out, code := e.run("", args...); code != core.ExitUsage {
			t.Fatal(args, code, out)
		}
	}
	if treeHash(t, e.home) != before {
		t.Fatal("help or invalid flags changed state")
	}
	if out, code := e.run("", "run", "--quiet", "--", "/bin/echo", "--help"); code != 0 || strings.TrimSpace(out) != "--help" {
		t.Fatal(code, out)
	}
}
