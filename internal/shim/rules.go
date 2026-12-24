package shim

import (
	"path/filepath"
	"strings"

	"github.com/SuguruOoki/devpool/internal/core"
)

// classInfo は名前・実行ファイルからの分類結果。
type classInfo struct {
	known       bool
	kind        core.JobKind
	long        bool // 常駐プロセス
	passthrough bool // 分かっているがジョブにしない（playwright install など）
	mutates     bool
	reason      string
}

var (
	typecheckBases = set("typecheck", "type-check", "check-types", "typecheck-all", "tsc", "tsgo", "types-check")
	testBases      = set("test", "tests", "vitest", "jest", "unit", "unit-test", "test-unit", "unit-tests")
	sqlTestBases   = set("sql-test", "sqltest", "test-sql", "sql-tests")
	lintBases      = set("lint", "oxlint", "eslint")
	e2eBases       = set("e2e", "playwright", "test-e2e", "e2e-test")
	longBases      = set("dev", "start", "serve", "preview", "develop", "storybook", "start-storybook")
	buildBases     = set("build", "build-storybook")
)

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// classifyScriptName はスクリプト名から種別を推定する。
// 名前は ":" で区切り、先頭を base、残りを修飾子として扱う（例: typecheck:src, test:watch, lint:fix）。
// 迷う場合はメモリ見積もりが大きい側（typecheck-full など）に倒す。
func classifyScriptName(name string) classInfo {
	segs := strings.Split(strings.ToLower(strings.TrimSpace(name)), ":")
	base, mods := segs[0], segs[1:]
	has := func(xs ...string) bool {
		for _, m := range mods {
			for _, x := range xs {
				if m == x {
					return true
				}
			}
		}
		return false
	}
	switch {
	case base == "":
		return classInfo{}
	case strings.HasPrefix(base, "watch") || has("watch"):
		return classInfo{known: true, kind: core.KindPreview, long: true, reason: "watch は常駐プロセス"}
	case e2eBases[base] || has("e2e", "playwright"):
		return classInfo{known: true, kind: core.KindE2E, reason: "E2E テスト"}
	case base == "storybook" && has("build"):
		return classInfo{known: true, kind: core.KindBuild, reason: "Storybook のビルド"}
	case buildBases[base]:
		return classInfo{known: true, kind: core.KindBuild, reason: "ビルド"}
	case longBases[base]:
		return classInfo{known: true, kind: core.KindPreview, long: true, reason: "開発サーバー等の常駐プロセス"}
	case sqlTestBases[base] || (base == "test" && has("sql")):
		return classInfo{known: true, kind: core.KindSQLTest, reason: "SQL テスト"}
	case typecheckBases[base] || (base == "check" && has("types", "type")):
		if has("src") {
			return classInfo{known: true, kind: core.KindTypecheckSrc, reason: "型検査（src のみ）"}
		}
		return classInfo{known: true, kind: core.KindTypecheckFull, reason: "型検査（全体）"}
	case testBases[base]:
		return classInfo{known: true, kind: core.KindUnitTest, reason: "単体テスト"}
	case lintBases[base]:
		return classInfo{known: true, kind: core.KindLint, mutates: has("fix"), reason: "lint"}
	}
	return classInfo{}
}

// classifyScriptBody は package.json のスクリプト本文の先頭コマンドから種別を推定する。
// "a && b" のような連結は先頭のコマンドだけを見る（turbo は対象タスク名で判定）。
func classifyScriptBody(body string) classInfo {
	first := body
	for _, sep := range []string{"&&", "||", ";", "|"} {
		if i := strings.Index(first, sep); i >= 0 {
			first = first[:i]
		}
	}
	words := strings.Fields(first)
	// 先頭の環境変数代入（NODE_OPTIONS=... など）と cross-env / dotenv の類を飛ばす。
	for len(words) > 0 {
		w := words[0]
		if isAssignment(w) || w == "cross-env" || w == "env" {
			words = words[1:]
			continue
		}
		break
	}
	if len(words) == 0 {
		return classInfo{}
	}
	if words[0] == "pnpm" || words[0] == "npx" || words[0] == "pnpx" {
		words = words[1:]
		if len(words) > 0 && words[0] == "exec" {
			words = words[1:]
		}
		if len(words) == 0 {
			return classInfo{}
		}
	}
	if !knownBinary(words[0]) {
		return classInfo{}
	}
	return classifyBinary(words[0], words[1:])
}

// isAssignment は FOO=bar 形式の環境変数代入か。
func isAssignment(w string) bool {
	i := strings.IndexByte(w, '=')
	if i <= 0 {
		return false
	}
	for j, r := range w[:i] {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || j > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

var binaries = set("tsc", "tsgo", "vue-tsc", "vitest", "jest", "playwright", "eslint", "oxlint",
	"biome", "turbo", "vite", "next", "storybook", "build-storybook", "start-storybook")

// knownBinary は分類規則を持つ実行ファイル名か。
func knownBinary(bin string) bool {
	return binaries[binBase(bin)]
}

func binBase(bin string) string {
	b := strings.ToLower(filepath.Base(bin))
	for _, ext := range []string{".js", ".mjs", ".cjs", ".cmd", ".exe"} {
		b = strings.TrimSuffix(b, ext)
	}
	return b
}

// firstPositional はフラグを除いた最初の引数（サブコマンド）を返す。
func firstPositional(args []string) string {
	for _, a := range args {
		if a == "--" {
			return ""
		}
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// classifyBinary は実行ファイルとその引数から種別を推定する。
func classifyBinary(bin string, args []string) classInfo {
	b := binBase(bin)
	sub := firstPositional(args)
	switch b {
	case "tsc", "tsgo", "vue-tsc":
		if hasWatchArg(args, true) {
			return classInfo{known: true, kind: core.KindPreview, long: true, reason: "--watch"}
		}
		return classInfo{known: true, kind: core.KindTypecheckFull, reason: "型検査（全体）"}
	case "vitest":
		if hasWatchArg(args, true) || sub == "watch" || sub == "dev" {
			return classInfo{known: true, kind: core.KindPreview, long: true, reason: "watch モード"}
		}
		if sub == "list" || sub == "init" {
			return classInfo{known: true, passthrough: true, reason: sub + " はテスト実行ではない"}
		}
		// サブコマンド無しの vitest は TTY が無いと 1 回で終わる（エージェントのシェルは TTY ではない）。
		return classInfo{known: true, kind: core.KindUnitTest, reason: "単体テスト"}
	case "jest":
		if hasWatchArg(args, true) {
			return classInfo{known: true, kind: core.KindPreview, long: true, reason: "watch モード"}
		}
		return classInfo{known: true, kind: core.KindUnitTest, reason: "単体テスト"}
	case "playwright":
		if sub != "test" {
			return classInfo{known: true, passthrough: true, reason: "test 以外のサブコマンド（" + sub + "）"}
		}
		for _, a := range args {
			if a == "--ui" || a == "--debug" || strings.HasPrefix(a, "--ui=") {
				return classInfo{known: true, kind: core.KindPreview, long: true, reason: "対話モード（" + a + "）"}
			}
		}
		return classInfo{known: true, kind: core.KindE2E, reason: "E2E テスト"}
	case "eslint", "oxlint":
		return classInfo{known: true, kind: core.KindLint, mutates: hasArg(args, "--fix"), reason: "lint"}
	case "biome":
		switch sub {
		case "lint", "check", "ci":
			return classInfo{known: true, kind: core.KindLint, mutates: hasArg(args, "--write", "--fix", "--apply"), reason: "lint"}
		}
		return classInfo{known: true, passthrough: true, reason: "lint 以外のサブコマンド（" + sub + "）"}
	case "turbo":
		return classifyTurbo(args)
	case "vite":
		switch sub {
		case "build":
			return classInfo{known: true, kind: core.KindBuild, reason: "ビルド"}
		case "", "dev", "serve", "preview":
			return classInfo{known: true, kind: core.KindPreview, long: true, reason: "開発サーバー"}
		}
		return classInfo{known: true, passthrough: true, reason: "サブコマンド " + sub}
	case "next":
		switch sub {
		case "build":
			return classInfo{known: true, kind: core.KindBuild, reason: "ビルド"}
		case "dev", "start", "":
			return classInfo{known: true, kind: core.KindPreview, long: true, reason: "開発サーバー"}
		case "lint":
			return classInfo{known: true, kind: core.KindLint, reason: "lint"}
		}
		return classInfo{known: true, passthrough: true, reason: "サブコマンド " + sub}
	case "storybook":
		if sub == "build" {
			return classInfo{known: true, kind: core.KindBuild, reason: "Storybook のビルド"}
		}
		return classInfo{known: true, kind: core.KindPreview, long: true, reason: "Storybook の開発サーバー"}
	case "build-storybook":
		return classInfo{known: true, kind: core.KindBuild, reason: "Storybook のビルド"}
	case "start-storybook":
		return classInfo{known: true, kind: core.KindPreview, long: true, reason: "Storybook の開発サーバー"}
	}
	return classInfo{}
}

// kindWeight は複数タスクから代表を選ぶときの重さの順位（大きいほど重い）。
var kindWeight = map[core.JobKind]int{
	core.KindTypecheckFull: 7, core.KindBuild: 6, core.KindE2E: 5, core.KindTypecheckSrc: 4,
	core.KindSQLTest: 3, core.KindUnitTest: 2, core.KindLint: 1,
}

// classifyTurbo は turbo run <task...> / turbo <task> を分類する。複数タスクは最も重いものを代表にする。
func classifyTurbo(args []string) classInfo {
	sub := firstPositional(args)
	switch sub {
	case "watch":
		return classInfo{known: true, kind: core.KindPreview, long: true, reason: "turbo watch"}
	case "", "prune", "login", "logout", "link", "unlink", "daemon", "gen", "generate", "telemetry", "ls",
		"info", "query", "boundaries", "scan", "bin", "completion", "devtools":
		return classInfo{known: true, passthrough: true, reason: "turbo " + sub + " はタスク実行ではない"}
	}
	var tasks []string
	seenSub := false
	for _, a := range args {
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if !seenSub && a == "run" {
			seenSub = true
			continue
		}
		seenSub = true
		tasks = append(tasks, a)
	}
	best := classInfo{}
	for _, t := range tasks {
		ci := classifyScriptName(t)
		if !ci.known {
			continue
		}
		if ci.long {
			return classInfo{known: true, kind: core.KindPreview, long: true, reason: "turbo のタスク " + t + " は常駐プロセス"}
		}
		if !best.known || kindWeight[ci.kind] > kindWeight[best.kind] {
			best = ci
			best.reason = "turbo のタスク " + t + ": " + ci.reason
		}
	}
	if hasWatchArg(args, false) && best.known {
		return classInfo{known: true, kind: core.KindPreview, long: true, reason: "--watch"}
	}
	return best
}

func hasArg(args []string, names ...string) bool {
	for _, a := range args {
		n, _, _ := strings.Cut(a, "=")
		for _, x := range names {
			if n == x {
				return true
			}
		}
	}
	return false
}
