package shim

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
)

const (
	serviceRoot = "/wt/service"
	webRoot     = "/wt/web"
)

// 単一パッケージとワークスペース用の架空のスクリプト。
var fakeScripts = map[string]map[string]string{
	serviceRoot: {
		"typecheck": "pnpm -C lib typecheck",
		"lint":      "pnpm -C lib lint",
	},
	serviceRoot + "/lib": {
		"typecheck":       "tsc --noEmit",
		"typecheck:src":   "tsc --noEmit -p tsconfig.src.json",
		"typecheck:watch": "tsc --noEmit --watch",
		"lint":            "oxlint",
		"lint:check":      "oxlint --deny-warnings",
		"lint:fix":        "oxlint --fix",
		"test":            "vitest run",
		"test:watch":      "vitest",
		"test:cov":        "vitest run --coverage",
		"test:ci":         "vitest run",
		"sql-test":        "vitest run -c vitest.sql.config.ts",
		"sql-test:watch":  "vitest -c vitest.sql.config.ts",
		"sql-test:ci":     "vitest run -c vitest.sql.config.ts",
		"api-test":        "vitest run -c vitest.api.config.ts",
		"build":           "tsc -p tsconfig.build.json",
		"build:batch":     "node scripts/build-batch.mjs",
		"dev":             "tsx watch src/main.ts",
		"dev:local":       "dotenv -e .env.local -- tsx watch src/main.ts",
		"start":           "node dist/main.js",
		"watch:api":       "tsx watch src/api.ts",
		"format:check":    "prettier --check .",
		"prisma:generate": "prisma generate",
		"check":           "tsc --noEmit",
		"test:unit":       "vitest --watch",
	},
	webRoot: {
		"dev":          "turbo dev",
		"build":        "turbo build",
		"lint":         "turbo lint",
		"lint:changed": "turbo lint --filter=...[origin/develop]",
		"typecheck":    "turbo typecheck",
		"test":         "turbo test",
		"test:watch":   "turbo test:watch",
		"storybook":    "turbo storybook",
		"knip":         "knip",
	},
}

func fakeRead(dir string) (map[string]string, error) {
	if m, ok := fakeScripts[dir]; ok {
		return m, nil
	}
	return nil, os.ErrNotExist
}

type want struct {
	action  Action
	kind    core.JobKind
	script  string
	pkg     string // 期待する PackageDir（絶対パス）
	long    bool
	rec     bool
	mutates bool
	exec    bool
	scope   string // 空なら検査しない
	filters []string
}

func TestClassifyTable(t *testing.T) {
	lib := serviceRoot + "/lib"
	projWith := func(m map[string]string) *config.Project { return &config.Project{Name: "x", Scripts: m} }
	cases := []struct {
		name string
		argv []string
		cwd  string
		root string
		proj *config.Project
		w    want
	}{
		{"service lib typecheck", []string{"typecheck"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "typecheck", pkg: lib, scope: "typecheck"}},
		{"-C lib run typecheck:src", []string{"-C", "lib", "run", "typecheck:src"}, serviceRoot, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckSrc, script: "typecheck:src", pkg: lib, scope: "typecheck:src"}},
		{"--dir=lib typecheck:src", []string{"--dir=lib", "typecheck:src"}, serviceRoot, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckSrc, script: "typecheck:src", pkg: lib}},
		{"-Clib attached", []string{"-Clib", "typecheck"}, serviceRoot, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "typecheck", pkg: lib}},
		{"--dir absolute", []string{"--dir", lib, "lint"}, "/tmp", serviceRoot, nil, want{action: ActionRoute, kind: core.KindLint, script: "lint", pkg: lib}},
		{"web filter app test --run file", []string{"--filter", "@example/web", "test", "--run", "src/x.test.ts"}, webRoot, webRoot, nil,
			want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: webRoot, filters: []string{"@example/web"}, scope: "--filter=@example/web test --run src/x.test.ts"}},
		{"web -F app typecheck", []string{"-F", "@example/web", "typecheck"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "typecheck", pkg: webRoot, filters: []string{"@example/web"}}},
		{"filters sorted in scope", []string{"-F", "b", "--filter=a", "lint"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindLint, script: "lint", pkg: webRoot, scope: "--filter=a --filter=b lint", filters: []string{"b", "a"}}},
		{"test:watch passthrough", []string{"test:watch"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "test:watch", pkg: lib, long: true}},
		{"web test:watch passthrough", []string{"run", "test:watch"}, webRoot, webRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "test:watch", pkg: webRoot, long: true}},
		{"exec vitest run", []string{"exec", "vitest", "run"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "vitest", pkg: lib, exec: true, scope: "exec vitest run"}},
		{"exec vitest bare", []string{"exec", "vitest", "src/a.test.ts"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "vitest", pkg: lib, exec: true}},
		{"exec vitest --watch", []string{"exec", "vitest", "--watch"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "vitest", pkg: lib, exec: true, long: true}},
		{"exec vitest -w", []string{"exec", "vitest", "-w"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "vitest", pkg: lib, exec: true, long: true}},
		{"exec vitest --watch=false", []string{"exec", "vitest", "run", "--watch=false"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "vitest", pkg: lib, exec: true}},
		{"exec tsc --noEmit", []string{"exec", "tsc", "--noEmit"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "tsc", pkg: lib, exec: true, scope: "exec tsc --noEmit"}},
		{"exec tsc --watch", []string{"exec", "tsc", "--noEmit", "--watch"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "tsc", pkg: lib, exec: true, long: true}},
		{"implicit exec tsc", []string{"tsc", "--noEmit"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "tsc", pkg: lib, exec: true}},
		{"dlx", []string{"dlx", "create-vite", "x"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"install", []string{"install"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"i --frozen-lockfile", []string{"i", "--frozen-lockfile"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"add -D", []string{"add", "-D", "vitest"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"install-test is install", []string{"it"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"run dev long", []string{"run", "dev"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "dev", pkg: lib, long: true}},
		{"dev:local long", []string{"dev:local"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "dev:local", pkg: lib, long: true}},
		{"start long", []string{"start"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "start", pkg: lib, long: true}},
		{"watch:api long", []string{"watch:api"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "watch:api", pkg: lib, long: true}},
		{"typecheck:watch long", []string{"typecheck:watch"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "typecheck:watch", pkg: lib, long: true}},
		{"web storybook long", []string{"storybook"}, webRoot, webRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "storybook", pkg: webRoot, long: true}},
		{"sql-test", []string{"sql-test"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindSQLTest, script: "sql-test", pkg: lib}},
		{"sql-test:ci", []string{"run", "sql-test:ci"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindSQLTest, script: "sql-test:ci", pkg: lib}},
		{"sql-test:watch long", []string{"sql-test:watch"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "sql-test:watch", pkg: lib, long: true}},
		{"lint:check", []string{"lint:check"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindLint, script: "lint:check", pkg: lib}},
		{"lint:fix mutates", []string{"lint:fix"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindLint, script: "lint:fix", pkg: lib, mutates: true}},
		{"web lint:changed", []string{"lint:changed"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindLint, script: "lint:changed", pkg: webRoot}},
		{"test:cov", []string{"test:cov"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "test:cov", pkg: lib}},
		{"unknown script", []string{"frobnicate"}, lib, serviceRoot, nil, want{action: ActionPassthrough, script: "frobnicate", pkg: lib}},
		{"format:check unknown", []string{"format:check"}, lib, serviceRoot, nil, want{action: ActionPassthrough, script: "format:check", pkg: lib}},
		{"api-test by body (vitest run)", []string{"api-test"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "api-test", pkg: lib}},
		{"unknown name and unknown body", []string{"prisma:generate"}, lib, serviceRoot, nil, want{action: ActionPassthrough, script: "prisma:generate", pkg: lib}},
		{"web knip unknown", []string{"knip"}, webRoot, webRoot, nil, want{action: ActionPassthrough, script: "knip", pkg: webRoot}},
		{"-r typecheck", []string{"-r", "typecheck"}, serviceRoot, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "typecheck", pkg: serviceRoot, rec: true, scope: "-r typecheck"}},
		{"recursive run test", []string{"recursive", "run", "test"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: webRoot, rec: true}},
		{"--parallel -r run build", []string{"--parallel", "-r", "run", "build"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindBuild, script: "build", pkg: webRoot, rec: true}},
		{"quoted arg with space after --", []string{"test", "--", "--run", "src/a b.test.ts"}, lib, serviceRoot, nil,
			want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: lib, scope: "test -- --run 'src/a b.test.ts'"}},
		{"safe flag reorder", []string{"run", "test", "--reporter=dot", "src/b.test.ts", "--run", "src/a.test.ts"}, lib, serviceRoot, nil,
			want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: lib, scope: "test --reporter=dot --run src/b.test.ts src/a.test.ts"}},
		{"reorder same as other order", []string{"test", "--run", "src/b.test.ts", "--reporter=dot", "src/a.test.ts"}, lib, serviceRoot, nil,
			want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: lib, scope: "test --reporter=dot --run src/b.test.ts src/a.test.ts"}},
		{"unsafe flags keep order", []string{"test", "--project", "unit", "--run"}, lib, serviceRoot, nil,
			want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: lib, scope: "test --project unit --run"}},
		{"t alias", []string{"t"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: lib}},
		{"tst alias with args", []string{"tst", "--run"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: lib, scope: "test --run"}},
		{"test --watch arg long", []string{"test", "--watch"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "test", pkg: lib, long: true}},
		{"build", []string{"build"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindBuild, script: "build", pkg: lib}},
		{"build:batch", []string{"build:batch"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindBuild, script: "build:batch", pkg: lib}},
		{"e2e assumed script", []string{"--filter", "e2e", "e2e"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindE2E, script: "e2e", pkg: webRoot}},
		{"exec playwright test", []string{"exec", "playwright", "test", "--project=chromium"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindE2E, script: "playwright", pkg: webRoot, exec: true}},
		{"exec playwright install", []string{"exec", "playwright", "install"}, webRoot, webRoot, nil, want{action: ActionPassthrough, script: "playwright", pkg: webRoot, exec: true}},
		{"exec playwright --ui long", []string{"exec", "playwright", "test", "--ui"}, webRoot, webRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "playwright", pkg: webRoot, exec: true, long: true}},
		{"why builtin", []string{"why", "vitest"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"--version only", []string{"--version"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"empty argv", nil, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"run without script", []string{"run"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"body-based check", []string{"check"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "check", pkg: lib}},
		{"body watch makes long", []string{"test:unit"}, lib, serviceRoot, nil, want{action: ActionPassthrough, kind: core.KindPreview, script: "test:unit", pkg: lib, long: true}},
		{"silent flag", []string{"-s", "typecheck"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "typecheck", pkg: lib}},
		{"reporter value consumed", []string{"--reporter", "silent", "run", "lint"}, lib, serviceRoot, nil, want{action: ActionRoute, kind: core.KindLint, script: "lint", pkg: lib}},
		{"exec turbo heaviest task", []string{"exec", "turbo", "run", "lint", "typecheck"}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindTypecheckFull, script: "turbo", pkg: webRoot, exec: true}},
		{"exec eslint --fix mutates", []string{"exec", "eslint", "--fix", "."}, webRoot, webRoot, nil, want{action: ActionRoute, kind: core.KindLint, script: "eslint", pkg: webRoot, exec: true, mutates: true}},
		{"exec shell mode", []string{"exec", "-c", "tsc --noEmit"}, lib, serviceRoot, nil, want{action: ActionPassthrough, pkg: lib}},
		{"filter path", []string{"--filter=./lib", "test"}, serviceRoot, serviceRoot, nil, want{action: ActionRoute, kind: core.KindUnitTest, script: "test", pkg: serviceRoot, filters: []string{"./lib"}}},
		// プロジェクト設定
		{"config api-test → sql-test", []string{"api-test"}, lib, serviceRoot, projWith(map[string]string{"lib:api-test": "sql-test"}), want{action: ActionRoute, kind: core.KindSQLTest, script: "api-test", pkg: lib}},
		{"config dev → preview", []string{"dev"}, lib, serviceRoot, projWith(map[string]string{"dev": "preview"}), want{action: ActionRoute, kind: core.KindPreview, script: "dev", pkg: lib, long: true}},
		{"config deny", []string{"typecheck"}, serviceRoot, serviceRoot, projWith(map[string]string{".:typecheck": "deny"}), want{action: ActionDeny, script: "typecheck", pkg: serviceRoot}},
		{"config package root key first", []string{"typecheck"}, lib, serviceRoot, projWith(map[string]string{"lib:typecheck": "typecheck-src", "typecheck": "typecheck-full"}), want{action: ActionRoute, kind: core.KindTypecheckSrc, script: "typecheck", pkg: lib}},
		{"config plain key fallback", []string{"typecheck"}, serviceRoot, serviceRoot, projWith(map[string]string{"lib:typecheck": "typecheck-src", "typecheck": "lint"}), want{action: ActionRoute, kind: core.KindLint, script: "typecheck", pkg: serviceRoot}},
		{"config filter key passthrough", []string{"--filter", "@example/web", "test"}, webRoot, webRoot, projWith(map[string]string{"@example/web:test": "passthrough"}), want{action: ActionPassthrough, script: "test", pkg: webRoot, filters: []string{"@example/web"}}},
		{"config exec key", []string{"exec", "tsc", "--noEmit"}, lib, serviceRoot, projWith(map[string]string{"exec:tsc": "typecheck-src"}), want{action: ActionRoute, kind: core.KindTypecheckSrc, script: "tsc", pkg: lib, exec: true}},
		{"config invalid value", []string{"lint"}, lib, serviceRoot, projWith(map[string]string{"lint": "bogus"}), want{action: ActionPassthrough, script: "lint", pkg: lib}},
		{"config mapped but watch arg", []string{"test", "--watch"}, lib, serviceRoot, projWith(map[string]string{"test": "unit-test"}), want{action: ActionPassthrough, kind: core.KindUnitTest, script: "test", pkg: lib, long: true}},
	}
	if len(cases) < 40 {
		t.Fatalf("テストケースが少ない: %d", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Classify(tc.argv, tc.cwd, tc.proj, tc.root, fakeRead)
			if d.Action != tc.w.action {
				t.Errorf("Action = %s, want %s (reason %q)", d.Action, tc.w.action, d.Reason)
			}
			if d.Kind != tc.w.kind {
				t.Errorf("Kind = %q, want %q (reason %q)", d.Kind, tc.w.kind, d.Reason)
			}
			if d.Script != tc.w.script {
				t.Errorf("Script = %q, want %q", d.Script, tc.w.script)
			}
			if d.PackageDir != tc.w.pkg {
				t.Errorf("PackageDir = %q, want %q", d.PackageDir, tc.w.pkg)
			}
			if d.LongRunning != tc.w.long {
				t.Errorf("LongRunning = %v, want %v", d.LongRunning, tc.w.long)
			}
			if d.Recursive != tc.w.rec {
				t.Errorf("Recursive = %v, want %v", d.Recursive, tc.w.rec)
			}
			if d.Mutates != tc.w.mutates {
				t.Errorf("Mutates = %v, want %v", d.Mutates, tc.w.mutates)
			}
			if d.Exec != tc.w.exec {
				t.Errorf("Exec = %v, want %v", d.Exec, tc.w.exec)
			}
			if tc.w.scope != "" && d.Scope != tc.w.scope {
				t.Errorf("Scope = %q, want %q", d.Scope, tc.w.scope)
			}
			if tc.w.filters != nil && !reflect.DeepEqual(d.Filters, tc.w.filters) {
				t.Errorf("Filters = %v, want %v", d.Filters, tc.w.filters)
			}
			if d.Reason == "" {
				t.Errorf("Reason が空")
			}
		})
	}
}

func TestClassifyWorkspaceRoot(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "packages", "app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pnpm-workspace.yaml"), []byte("packages:\n  - packages/*\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := Classify([]string{"-w", "typecheck"}, app, nil, root, nil)
	if d.PackageDir != root || d.Action != ActionRoute || d.Kind != core.KindTypecheckFull {
		t.Fatalf("got %+v", d)
	}
	// stop（Worktree ルート）より上は探さない。
	d = Classify([]string{"--workspace-root", "lint"}, app, nil, app, nil)
	if d.PackageDir != app {
		t.Fatalf("stop を越えて探した: %q", d.PackageDir)
	}
}

func TestScopeStableForEquivalentInvocations(t *testing.T) {
	a := Classify([]string{"run", "test", "--run", "--coverage", "x.test.ts"}, serviceRoot+"/lib", nil, serviceRoot, fakeRead)
	b := Classify([]string{"test", "--coverage", "x.test.ts", "--run"}, serviceRoot+"/lib", nil, serviceRoot, fakeRead)
	if a.Scope != b.Scope {
		t.Fatalf("同等の呼び出しで Scope が異なる: %q vs %q", a.Scope, b.Scope)
	}
	c := Classify([]string{"test", "--run", "y.test.ts"}, serviceRoot+"/lib", nil, serviceRoot, fakeRead)
	if a.Scope == c.Scope {
		t.Fatalf("異なる対象で Scope が同じ: %q", a.Scope)
	}
}

func TestClassifyNilReaderUsesNames(t *testing.T) {
	d := Classify([]string{"typecheck:src"}, "/x", nil, "", nil)
	if d.Action != ActionRoute || d.Kind != core.KindTypecheckSrc {
		t.Fatalf("got %+v", d)
	}
	d = Classify([]string{"vitest", "run"}, "/x", nil, "", nil)
	if d.Action != ActionRoute || !d.Exec || d.Kind != core.KindUnitTest {
		t.Fatalf("got %+v", d)
	}
}

// 省略可能な値を取るフラグ（vitest の --silent [value] / --update [type] / -u）は並べ替えない。
// 並べ替えると、対象のテストが違う 2 つの呼び出しが同じ Scope（latest-wins / singleflight のキー）になる。
func TestScopeKeepsOrderForOptionalValueFlags(t *testing.T) {
	lib := serviceRoot + "/lib"
	pairs := [][2][]string{
		{{"test", "--silent", "a.test.ts", "b.test.ts"}, {"test", "a.test.ts", "--silent", "b.test.ts"}},
		{{"exec", "vitest", "run", "-u", "a.test.ts"}, {"exec", "vitest", "run", "a.test.ts", "-u"}},
		{{"test", "--update", "a.test.ts", "b.test.ts"}, {"test", "a.test.ts", "--update", "b.test.ts"}},
	}
	for _, p := range pairs {
		a := Classify(p[0], lib, nil, serviceRoot, fakeRead)
		b := Classify(p[1], lib, nil, serviceRoot, fakeRead)
		if a.Scope == b.Scope {
			t.Errorf("意味の違う呼び出しが同じ Scope: %q（%q / %q）", a.Scope, p[0], p[1])
		}
	}
}
