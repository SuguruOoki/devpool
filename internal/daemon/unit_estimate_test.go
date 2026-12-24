package daemon

import (
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/cachekey"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/store"
)

const unitScope = "test --maxWorkers=1 --no-file-parallelism --run src/a.spec.ts"

func unitArgs() []string {
	return []string{"pnpm", "test", "src/a.spec.ts", "--run", "--no-file-parallelism", "--maxWorkers=1"}
}

func TestUnitFilePrefix(t *testing.T) {
	a := unitFilePrefix(unitScope)
	if a == "" || a != unitFilePrefix("test --run --maxWorkers=1 a.test.jsx b.test.tsx ./c.spec.js") {
		t.Fatal("equivalent one-worker file requests should share a group")
	}
	v := unitFilePrefix("exec vitest --maxWorkers=1 run src/dir/example.test.ts")
	f := unitFilePrefix("--filter=@example/pkg " + unitScope)
	if v == "" || v == a || f == "" || f == a || f == unitFilePrefix("--filter=@example/app "+unitScope) ||
		strings.Contains(f, "example") || strings.Contains(a, "a.spec.ts") {
		t.Fatal("runner/filter isolation or redaction failed")
	}
	for _, s := range []string{
		"", strings.Repeat("a", 64), "test --run --maxWorkers=1", "test --run a.spec.ts",
		"test --maxWorkers=1 a.spec.ts", "test --maxWorkers=2 --run a.spec.ts",
		"test --maxWorkers=1 --run 'a b.test.ts'", "test --maxWorkers=1 --run src/",
		"test --maxWorkers=1 --run *.test.ts", "test --maxWorkers=1 --run ../foo.test.ts",
		"test --maxWorkers=1 --run /outside.spec.ts", "test --maxWorkers=1 --run --test.spec.ts",
		unitScope + " b.spec.ts c.spec.ts d.spec.ts", unitScope + " --config other.ts",
		unitScope + " --coverage", unitScope + " --maxWorkers=4", unitScope + " --watch",
		"--filter=...pkg " + unitScope, "--filter=@org/* " + unitScope, "-r " + unitScope,
		"exec vitest --config other.ts --run --maxWorkers=1 src/a.spec.ts",
	} {
		if unitFilePrefix(s) != "" {
			t.Errorf("unexpected group for %q", s)
		}
	}
}

func TestUnitGroupOnlyInPlaceShim(t *testing.T) {
	cfg := config.Default()
	kc := config.KindConfig{}
	dec := shim.Classify(unitArgs()[1:], "/repo", nil, "/repo", nil)
	rec := store.JobRecord{Project: "sample", Worktree: "/repo", Cwd: "/repo/pkg", Kind: dec.Kind, Mode: core.ModeInPlace,
		Command: "pnpm", Source: "shim", Scope: dec.Scope}
	if dec.Scope != unitScope || unitGroup(rec, cfg, kc, unitArgs()) == "" {
		t.Fatal("pnpm classification did not reach file estimate")
	}
	for _, change := range []func(*store.JobRecord){
		func(r *store.JobRecord) { r.Project = "" },
		func(r *store.JobRecord) { r.Source = "cli" },
		func(r *store.JobRecord) { r.Worktree = "" },
		func(r *store.JobRecord) { r.Cwd = "/repo-other/pkg" },
		func(r *store.JobRecord) { r.Source = "verification" },
		func(r *store.JobRecord) { r.Command = "node" },
		func(r *store.JobRecord) { r.Kind = core.KindSQLTest },
		func(r *store.JobRecord) { r.Mode = core.ModeSandbox },
		func(r *store.JobRecord) { r.Cold = true },
	} {
		r := rec
		change(&r)
		if unitGroup(r, cfg, kc, unitArgs()) != "" {
			t.Errorf("unexpected group for %+v", r)
		}
	}
	for _, prefix := range [][]string{{"pnpm", "-C", "../other"}, {"pnpm", "--workspace-root"}, {"pnpm", "-r"}} {
		if unitGroup(rec, cfg, kc, append(prefix, unitArgs()[1:]...)) != "" {
			t.Errorf("unexpected group for %v", prefix)
		}
	}
	kc.Env = map[string]string{"VITEST_MAX_WORKERS": "2"}
	if unitGroup(rec, cfg, kc, unitArgs()) != "" {
		t.Error("kind override was ignored")
	}
	cfg.Resources.UnitTestWorkers = 2
	if unitGroup(rec, cfg, config.KindConfig{}, unitArgs()) != "" {
		t.Error("global worker count was ignored")
	}
}

func TestUnitFileEstimateFromHistory(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Default()
	d := Daemon{store: db}
	kc := config.KindConfig{EstimateMB: 4500}
	rec := store.JobRecord{Project: "sample", Worktree: "/repo", Cwd: "/repo/pkg", Kind: core.KindUnitTest, Mode: core.ModeInPlace,
		Source: "shim", Command: "pnpm", State: core.StateSucceeded, Scope: unitScope}
	group := unitGroup(rec, cfg, kc, unitArgs())
	insert := func(r store.JobRecord, peak int64) {
		t.Helper()
		r.PeakMB = peak
		if _, err := db.InsertJob(r); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int64, profiled bool) {
		t.Helper()
		mb, why := d.estimate(cfg, rec, kc, group)
		if mb != want || strings.HasPrefix(why, "unit-files(") != profiled {
			t.Fatalf("got %d %s, want %d profiled=%v", mb, why, want, profiled)
		}
	}
	check(4500, false)
	other := rec
	other.Scope = strings.Repeat("f", 64) // older, opaque digest
	for i := 0; i < 9; i++ {
		insert(other, 2500)
	}
	other.Scope = "test --run --maxWorkers=4 --coverage"
	insert(other, 5000)
	for i := 0; i < 4; i++ {
		insert(rec, 500)
	}
	other = rec
	other.Project = "another"
	insert(other, 6000)
	other = rec
	other.Cwd = "/repo/other"
	insert(other, 700)
	other = rec
	other.Source = "cli"
	insert(other, 700)
	other = rec
	other.State = core.StateFailed
	insert(other, 450)
	check(5750, false) // failed tests or another project never complete the quorum
	linked := rec
	linked.Worktree, linked.Cwd = "/linked", "/linked/pkg"
	linked.Scope = group + cachekey.BytesHash([]byte(unitScope))
	insert(linked, 1000)
	check(2875, true) // all-job median is larger than any of the matching peaks
	cfg.Scheduler.MinSamples = 6
	check(5750, false)
	cfg.Scheduler.MinSamples = 5
	insert(other, 3000)
	check(3450, true) // a large failure raises the floor
	if mb, _ := d.estimate(cfg, rec, kc, ""); mb != 5750 {
		t.Fatalf("general estimate changed to %d", mb)
	}
	other.State = core.StateResourceExhausted
	insert(other, 0)
	check(5750, false)
}
