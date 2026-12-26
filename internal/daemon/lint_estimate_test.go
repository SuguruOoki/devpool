package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/store"
)

func TestLintFileGroup(t *testing.T) {
	base := "oxlint --tsconfig ./tsconfig.json --type-check --fix --fix-suggestions "
	g := lintFileGroup(strings.Fields(base + "src/a.ts ./src/$id/-parts/b.tsx"))
	if g == "" || g != recordedLintGroup("exec "+base+"'./src/$id/-parts/b.tsx' src/c.ts") || recordedLintGroup(g+"abc") != g {
		t.Fatal("同じ種類の lint が別の扱いになった")
	}
	if p := lintFileGroup([]string{"oxlint", "src/a.ts"}); p == "" || p == g {
		t.Fatal("型検査の有無を区別していない")
	}
	for _, s := range []string{"", "oxlint", base, "lint:fix", "oxlint src", "oxlint .", "oxlint src/*.ts", "oxlint ../a.ts",
		"oxlint --config x.json a.ts", "oxlint --tsconfig ../other.json a.ts", "-C .. oxlint a.ts", strings.Repeat("f", 64),
		"oxlint" + strings.Repeat(" a.ts", maxLintFiles+1)} {
		if recordedLintGroup(s) != "" {
			t.Errorf("小さい lint と誤認した: %q", s)
		}
	}
}

func TestLintEstimate(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	git("init", "-q")
	add := func(from, to int) {
		for i := from; i < to; i++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.ts", i)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		git("add", "-A")
	}
	add(0, 3)
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	d, cfg := Daemon{store: db}, config.Default()
	rec := store.JobRecord{Project: "p", Worktree: dir, Cwd: dir, Kind: core.KindLint, Mode: core.ModeInPlace, Source: "shim", Command: "pnpm", State: core.StateSucceeded}
	put := func(scope string, state core.JobState, peak int64) {
		t.Helper()
		r := rec
		r.Scope, r.State, r.PeakMB = scope, state, peak
		if _, err := db.InsertJob(r); err != nil {
			t.Fatal(err)
		}
	}
	small := []string{"pnpm", "oxlint", "a.ts"}
	commit := rec
	commit.Command, commit.Source = "git", "cli"
	est := func(r store.JobRecord, argv ...string) int64 {
		mb, _ := d.estimate(cfg, r, config.KindConfig{EstimateMB: 1500}, lintGroup(r, argv))
		return mb
	}
	for range 4 {
		put("exec oxlint a.ts", core.StateSucceeded, 1600)
	}
	put(strings.Repeat("f", 64), core.StateSucceeded, 9000) // 全体の lint
	if got := est(rec, small...); got != 10350 {
		t.Fatalf("実測が足りないのに下げた: %d", got)
	}
	put("exec oxlint a.ts", core.StateSucceeded, 2000)
	if a, b := est(rec, small...), est(commit, "git", "commit", "-qm", "x"); a != 2300 || b != 2300 {
		t.Fatalf("小さい lint %d / コミット %d", a, b)
	}
	if got := est(rec, "pnpm", "lint:fix"); got != 10350 {
		t.Fatalf("全体の lint を下げた: %d", got)
	}
	for _, args := range [][]string{{"commit", "-am", "x"}, {"commit", "-m", "x", "a.ts"}, {"push"}} {
		if got := est(commit, append([]string{"git"}, args...)...); got != 10350 {
			t.Fatalf("%v を下げた: %d", args, got)
		}
	}
	add(3, maxLintFiles+1)
	if got := est(commit, "git", "commit", "-m", "x"); got != 10350 {
		t.Fatalf("大きなコミットを下げた: %d", got)
	}
	put(lintFilesPrefix+"plain:x", core.StateResourceExhausted, 0)
	if got := est(rec, small...); got != 10350 {
		t.Fatalf("メモリ不足で止まった後も下げた: %d", got)
	}
}
