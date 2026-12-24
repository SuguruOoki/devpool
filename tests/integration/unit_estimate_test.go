package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/store"
)

// With 3072 MiB left, the broad P95 does not fit. The pnpm shim may admit
// the one-worker subset, keeping the command and the worker cap intact.
func TestUnitFileEstimateFixedMac(t *testing.T) {
	if os.Getenv("DEVPOOL_TEST_FIXED_MAC") != "1" {
		t.Skip("run via scripts/test-phase1.sh with synthetic Mac")
	}
	e := newEnv(t)
	r := e.newRepo("demo", 1, sandboxProject+"scripts:\n  test: unit-test\n")
	cfg := strings.Replace(testConfig, "emergency_reserve_gb: 3", "emergency_reserve_gb: 17", 1)
	cfg = strings.Replace(cfg, "desktop_baseline_gb: 6", "desktop_baseline_gb: 4", 1)
	write(t, filepath.Join(e.home, "config", "config.yaml"), cfg)

	db, err := store.Open(filepath.Join(e.home, "share", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, peak := range []int64{2100, 2200, 2300, 2350, 2370, 2571, 2600, 2700, 2800, 4200, 5255} {
		scope := "test --run"
		if i < 5 {
			scope = "test --maxWorkers=1 --run src/a.spec.ts"
		}
		_, err := db.InsertJob(store.JobRecord{Project: r.name, Worktree: r.main, Cwd: r.main,
			Source: "shim", Command: "pnpm", Scope: scope, Mode: core.ModeInPlace, Kind: core.KindUnitTest,
			State: core.StateSucceeded, PeakMB: peak})
		if err != nil {
			t.Fatal(err)
		}
	}
	if out, rc := e.run("", "up"); rc != 0 {
		t.Fatal(rc, out)
	}
	waitFor(t, 10*time.Second, func() bool {
		out, rc := e.run("", "queue", "--json")
		return rc == 0 && strings.Contains(out, `"admission": "normal"`)
	}, "normal admission")
	if out, rc := e.run(r.wts[0], "run", "--kind", "unit-test", "--mode", "inplace", "--no-queue", "--", "echo", "unexpected"); rc != core.ExitTempFail || !strings.Contains(out, "6044") {
		t.Fatalf("unscoped test: %d %s", rc, out)
	}

	real := filepath.Join(e.root, "tools", "pnpm")
	write(t, real, `#!/bin/sh
[ "$DEVPOOL_ACTIVE:$VITEST_MAX_WORKERS" = "1:1" ] || exit 11
[ "$*" = "test --run --maxWorkers=1 src/private-name.spec.ts" ] || exit 12
echo test-ran
`)
	if err := os.Chmod(real, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(e.root, "pnpm")
	if err := os.Symlink(devpoolBin, link); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, link, "test", "--run", "--maxWorkers=1", "src/private-name.spec.ts")
	cmd.Dir = r.wts[0]
	cmd.Env = e.baseEnv("CODEX_THREAD_ID=test", "PATH="+filepath.Dir(real)+":/usr/bin:/bin")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "test-ran") {
		t.Fatalf("pnpm shim: %v %s", err, out)
	}
	rows, err := db.History(store.HistoryFilter{Limit: 1})
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	job := rows[0]
	if job.State != core.StateSucceeded || job.EstimateMB != 2957 || !strings.HasPrefix(job.EstimateBasis, "unit-files(") ||
		!strings.HasPrefix(job.Scope, "unit-files-v1:") || strings.Contains(job.Scope, "private-name") {
		t.Fatalf("state=%s estimate=%d basis=%s", job.State, job.EstimateMB, job.EstimateBasis)
	}
}
