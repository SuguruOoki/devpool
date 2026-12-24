// Package shim は AI エージェントのシェルで実行された pnpm を、devpool のジョブに回すかどうかを判定する。
//
// このパッケージはプロセスを起動しない。判定（Classify）、横取りの可否（ShouldIntercept）、
// 本物の pnpm の解決（ResolveReal）、エージェントの判定（AgentFromEnv）だけを純粋関数として持つ。
// 実際の exec やジョブの投入は呼び出し側（cmd/devpool のシム）が行う。
package shim

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
)

// Action はシムの判定結果の種類。
type Action string

const (
	// ActionPassthrough は本物の pnpm（依存同期ラッパー）にそのまま渡す。
	ActionPassthrough Action = "passthrough"
	// ActionRoute は devpool のジョブとして実行する。
	ActionRoute Action = "route"
	// ActionDeny はプロジェクト設定で禁止されたコマンド。実行しない。
	ActionDeny Action = "deny"
)

// プロジェクト設定 Scripts の特別な値。
const (
	ScriptValuePassthrough = "passthrough"
	ScriptValueDeny        = "deny"
)

// Decision は pnpm の 1 回の呼び出しに対する判定。
type Decision struct {
	Action Action
	// Kind はジョブ種別（Route のとき必須。Passthrough でも分かれば入れる）。
	Kind core.JobKind
	// PackageDir は pnpm が動くディレクトリ（-C/--dir を解決したもの。無ければ cwd）。
	// --filter の対象パッケージの場所は解決しない（ワークスペースの走査が必要なため）。
	PackageDir string
	// Script はスクリプト名。exec 形式では実行ファイル名。
	Script string
	// Exec は pnpm exec（または暗黙の exec）形式か。
	Exec bool
	// Args はスクリプト（実行ファイル）に渡る引数（"--" を含めて元の順序のまま）。
	Args []string
	// Filters は --filter / -F の値（指定順）。
	Filters []string
	// Subcommand は pnpm のサブコマンド（run / exec / test / install など）。暗黙のスクリプト実行は空。
	Subcommand string
	// Scope は latest-wins / singleflight のキーに使う正規化した引数列。
	// 形式: [-r ][--filter=X ...][exec ]<script> <args...>。PackageDir は含めない。
	Scope string
	// Reason は判定の理由（人間向け）。
	Reason string
	// LongRunning は watch / dev / storybook などの常駐プロセスか（検証ジョブではない）。
	LongRunning bool
	// Recursive は -r / --recursive が指定されたか。
	Recursive bool
	// Mutates は作業ツリーを書き換えるコマンドか（lint:fix など）。Sandbox ではなく依頼元で実行する必要がある。
	Mutates bool
}

// ScriptReader は package.json の scripts を読む関数。dir は package.json のあるディレクトリ。
type ScriptReader func(dir string) (map[string]string, error)

// Classify は pnpm の引数（"pnpm" の後ろ）を分類する。
//
// 判定の順序:
//  1. pnpm のグローバルオプション（-C/--dir, --filter/-F, -r, -w など）を読む。
//  2. サブコマンドを判定する。install / add / dlx などは常に素通し（依存同期ラッパーに任せる）。
//  3. スクリプト名をプロジェクト設定 proj.Scripts（"<package root>:<script>" → "<filter>:<script>" → "<script>"）で引く。
//  4. 設定に無ければスクリプト名（と package.json の本文）の規則で分類する。
//  5. 分からないものは素通し。
//
// 常駐プロセス（dev / storybook / --watch）は既定で素通しにする。設定で "preview" を指定すると preview ジョブとして回す。
func Classify(argv []string, cwd string, proj *config.Project, worktreeRoot string, readScripts func(dir string) (map[string]string, error)) Decision {
	d := Decision{Action: ActionPassthrough, PackageDir: filepath.Clean(cwd)}
	if cwd == "" {
		d.PackageDir = ""
	}
	g, rest := parseGlobalFlags(argv)
	applyGlobal(&d, g, cwd)

	// pnpm recursive / m / multi は -r と同じ。
	for len(rest) > 0 && (rest[0] == "recursive" || rest[0] == "m" || rest[0] == "multi") {
		d.Recursive = true
		g2, r2 := parseGlobalFlags(rest[1:])
		applyGlobal(&d, g2, cwd)
		g.workspaceRoot = g.workspaceRoot || g2.workspaceRoot
		rest = r2
	}
	if g.workspaceRoot {
		d.PackageDir = findWorkspaceRoot(d.PackageDir, worktreeRoot)
	}
	if len(rest) == 0 {
		d.Reason = "サブコマンドが無い（pnpm のヘルプ・バージョン表示など）"
		return d
	}

	cmd := rest[0]
	rest = rest[1:]
	switch {
	case cmd == "run" || cmd == "run-script":
		d.Subcommand = "run"
		g2, r2 := parseGlobalFlags(rest)
		applyGlobal(&d, g2, cwd)
		if g2.workspaceRoot && !g.workspaceRoot {
			d.PackageDir = findWorkspaceRoot(d.PackageDir, worktreeRoot)
		}
		if len(r2) == 0 {
			d.Reason = "pnpm run にスクリプト名が無い（一覧表示）"
			return d
		}
		return classifyScript(d, r2[0], r2[1:], proj, worktreeRoot, readScripts)
	case cmd == "test" || cmd == "t" || cmd == "tst":
		d.Subcommand = "test"
		return classifyScript(d, "test", rest, proj, worktreeRoot, readScripts)
	case cmd == "start":
		d.Subcommand = "start"
		return classifyScript(d, "start", rest, proj, worktreeRoot, readScripts)
	case cmd == "restart":
		d.Subcommand = "restart"
		d.LongRunning = true
		d.Script = "restart"
		d.Reason = "pnpm restart は常駐プロセスを起動する"
		return finishScope(d)
	case cmd == "exec":
		d.Subcommand = "exec"
		g2, r2 := parseGlobalFlags(rest)
		applyGlobal(&d, g2, cwd)
		if g2.shellMode {
			d.Reason = "pnpm exec --shell-mode は任意のシェル文字列のため分類しない"
			return d
		}
		if len(r2) == 0 {
			d.Reason = "pnpm exec に実行ファイルが無い"
			return d
		}
		return classifyExec(d, r2[0], r2[1:], proj, worktreeRoot)
	case cmd == "dlx" || cmd == "create":
		d.Subcommand = cmd
		d.Reason = "dlx / create はパッケージを取得して実行するため devpool では扱わない"
		return d
	case installLike[cmd]:
		d.Subcommand = cmd
		d.Reason = "依存関係の操作（install など）は依存同期ラッパーに任せる"
		return d
	case builtinCommands[cmd]:
		d.Subcommand = cmd
		d.Reason = "pnpm の組み込みコマンド（ジョブではない）"
		return d
	case strings.HasPrefix(cmd, "-"):
		d.Reason = "解釈できないオプション: " + cmd
		return d
	}

	// 暗黙の実行: スクリプトがあればスクリプト、無ければ pnpm exec と同じ。
	var scripts map[string]string
	if readScripts != nil && d.PackageDir != "" {
		if s, err := readScripts(d.PackageDir); err == nil {
			scripts = s
		}
	}
	if _, ok := scripts[cmd]; ok {
		return classifyScript(d, cmd, rest, proj, worktreeRoot, readScripts)
	}
	if knownBinary(cmd) {
		return classifyExec(d, cmd, rest, proj, worktreeRoot)
	}
	if ci := classifyScriptName(cmd); ci.known {
		// --filter の対象や読めない package.json にあるスクリプトとみなす。
		return classifyScript(d, cmd, rest, proj, worktreeRoot, readScripts)
	}
	d.Script = cmd
	d.Args = append([]string(nil), rest...)
	d.Reason = "未知のスクリプト・コマンド: " + cmd
	return finishScope(d)
}

// globalFlags は pnpm のグローバルオプションの解析結果。
type globalFlags struct {
	dir           string
	dirSet        bool
	filters       []string
	recursive     bool
	workspaceRoot bool
	shellMode     bool
}

// 値を取る pnpm のオプション（"--opt value" と "--opt=value" の両方を受け付ける）。
var valueFlags = map[string]bool{
	"-C": true, "--dir": true, "--filter": true, "-F": true, "--filter-prod": true,
	"--test-pattern": true, "--changed-files-ignore-pattern": true, "--reporter": true,
	"--loglevel": true, "--workspace-concurrency": true, "--resume-from": true,
	"--store-dir": true, "--virtual-store-dir": true, "--modules-dir": true, "--lockfile-dir": true,
	"--global-dir": true, "--registry": true, "--node-options": true, "--report-summary-file": true,
}

// parseGlobalFlags は先頭のオプションを読み、最初の非オプション以降を返す。
func parseGlobalFlags(argv []string) (globalFlags, []string) {
	var g globalFlags
	i := 0
	for i < len(argv) {
		a := argv[i]
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		name, val, hasEq := strings.Cut(a, "=")
		// -Cdir / -Fsel の短縮形。
		if !hasEq && len(a) > 2 && !strings.HasPrefix(a, "--") && (a[:2] == "-C" || a[:2] == "-F") {
			name, val, hasEq = a[:2], a[2:], true
		}
		if valueFlags[name] && !hasEq {
			if i+1 < len(argv) {
				val = argv[i+1]
				i++
			}
		}
		switch name {
		case "-C", "--dir":
			g.dir, g.dirSet = val, true
		case "--filter", "-F", "--filter-prod":
			if val != "" {
				g.filters = append(g.filters, val)
			}
		case "-r", "--recursive":
			g.recursive = true
		case "-w", "--workspace-root":
			g.workspaceRoot = true
		case "-c", "--shell-mode":
			g.shellMode = true
		}
		i++
	}
	return g, argv[i:]
}

func applyGlobal(d *Decision, g globalFlags, cwd string) {
	if g.dirSet {
		dir := g.dir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		d.PackageDir = filepath.Clean(dir)
	}
	d.Filters = append(d.Filters, g.filters...)
	if g.recursive {
		d.Recursive = true
	}
}

// findWorkspaceRoot は dir から上にたどって pnpm-workspace.yaml のあるディレクトリを探す（stop より上には行かない）。
func findWorkspaceRoot(dir, stop string) string {
	if dir == "" {
		return dir
	}
	cur := dir
	for {
		if _, err := os.Stat(filepath.Join(cur, "pnpm-workspace.yaml")); err == nil {
			return cur
		}
		if stop != "" && filepath.Clean(cur) == filepath.Clean(stop) {
			return dir
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return dir
		}
		cur = parent
	}
}

// classifyScript はスクリプト実行（pnpm run X / pnpm X / pnpm test）を分類する。
func classifyScript(d Decision, script string, args []string, proj *config.Project, worktreeRoot string, readScripts ScriptReader) Decision {
	d.Script = script
	d.Args = append([]string(nil), args...)

	var body string
	if readScripts != nil && d.PackageDir != "" {
		if s, err := readScripts(d.PackageDir); err == nil {
			body = s[script]
		}
	}

	if v, key, ok := lookupProjectScript(proj, d, script, false, worktreeRoot); ok {
		return applyConfigValue(d, v, key, args)
	}

	ci := classifyScriptName(script)
	if !ci.known && body != "" {
		ci = classifyScriptBody(body)
		if ci.known {
			ci.reason = "スクリプト本文 " + quoteForReason(body) + " から判定: " + ci.reason
		}
	} else if ci.known && body != "" && !ci.long {
		// 名前は検証ジョブでも、本文が watch で常駐する場合は常駐扱い。
		if bi := classifyScriptBody(body); bi.known && bi.long {
			ci.long = true
			ci.reason += "（本文が常駐プロセス: " + quoteForReason(body) + "）"
		}
	}
	if !ci.known {
		d.Reason = "未知のスクリプト: " + script
		return finishScope(d)
	}
	d.Kind = ci.kind
	d.Mutates = ci.mutates
	if ci.long || hasWatchArg(args, false) {
		d.LongRunning = true
		d.Kind = core.KindPreview
		d.Reason = "常駐プロセス（" + script + "）は検証ジョブにしないため素通し。設定で preview に回せる"
		if !ci.long {
			d.Reason = "watch 系の引数があるため常駐扱いで素通し"
		}
		return finishScope(d)
	}
	d.Action = ActionRoute
	d.Reason = "スクリプト " + script + " → " + string(ci.kind) + "（" + ci.reason + "）"
	return finishScope(d)
}

// classifyExec は pnpm exec <bin>（または暗黙の exec）を分類する。
func classifyExec(d Decision, bin string, args []string, proj *config.Project, worktreeRoot string) Decision {
	d.Exec = true
	d.Script = bin
	d.Args = append([]string(nil), args...)
	if v, key, ok := lookupProjectScript(proj, d, bin, true, worktreeRoot); ok {
		return applyConfigValue(d, v, key, args)
	}
	ci := classifyBinary(bin, args)
	if !ci.known {
		d.Reason = "未知の実行ファイル: " + bin
		return finishScope(d)
	}
	d.Kind = ci.kind
	d.Mutates = ci.mutates
	if ci.long {
		d.LongRunning = true
		d.Kind = core.KindPreview
		d.Reason = "常駐プロセス（" + bin + " " + ci.reason + "）は素通し"
		return finishScope(d)
	}
	if ci.passthrough {
		d.Kind = ""
		d.Reason = bin + " " + ci.reason
		return finishScope(d)
	}
	d.Action = ActionRoute
	d.Reason = "実行ファイル " + bin + " → " + string(ci.kind) + "（" + ci.reason + "）"
	return finishScope(d)
}

// lookupProjectScript はプロジェクト設定 Scripts を引く。
// キーの順序: "<package root>:<name>" → "<filter>:<name>" → "<name>"。exec 形式では name の代わりに "exec:<bin>"。
func lookupProjectScript(proj *config.Project, d Decision, name string, exec bool, worktreeRoot string) (value, key string, ok bool) {
	if proj == nil || len(proj.Scripts) == 0 {
		return "", "", false
	}
	if exec {
		name = "exec:" + name
	}
	var keys []string
	if rel := relPackageRoot(worktreeRoot, d.PackageDir); rel != "" {
		keys = append(keys, rel+":"+name)
	}
	for _, f := range d.Filters {
		keys = append(keys, f+":"+name)
	}
	keys = append(keys, name)
	for _, k := range keys {
		if v, found := proj.Scripts[k]; found {
			return strings.TrimSpace(v), k, true
		}
	}
	return "", "", false
}

// relPackageRoot は Worktree ルートからの相対パス（同じなら "."）。求められなければ空。
func relPackageRoot(root, dir string) string {
	if root == "" || dir == "" {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(dir))
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

// applyConfigValue はプロジェクト設定の値を判定に反映する。
func applyConfigValue(d Decision, v, key string, args []string) Decision {
	switch v {
	case ScriptValuePassthrough, "":
		d.Reason = "プロジェクト設定 scripts[" + key + "] = passthrough"
		return finishScope(d)
	case ScriptValueDeny:
		d.Action = ActionDeny
		d.Reason = "プロジェクト設定 scripts[" + key + "] = deny"
		return finishScope(d)
	}
	k, err := core.ParseKind(v)
	if err != nil {
		d.Reason = "プロジェクト設定 scripts[" + key + "] の値が不正なため素通し: " + v
		return finishScope(d)
	}
	d.Kind = k
	if k == core.KindPreview {
		d.LongRunning = true
		d.Action = ActionRoute
		d.Reason = "プロジェクト設定 scripts[" + key + "] = preview（常駐プロセスとして管理）"
		return finishScope(d)
	}
	if hasWatchArg(args, d.Exec) {
		d.LongRunning = true
		d.Reason = "プロジェクト設定 scripts[" + key + "] = " + v + " だが watch 系の引数があるため素通し"
		return finishScope(d)
	}
	d.Action = ActionRoute
	d.Reason = "プロジェクト設定 scripts[" + key + "] = " + v
	return finishScope(d)
}

// finishScope は Scope を組み立てる。
func finishScope(d Decision) Decision {
	var parts []string
	if d.Recursive {
		parts = append(parts, "-r")
	}
	fs := append([]string(nil), d.Filters...)
	sort.Strings(fs)
	for _, f := range fs {
		parts = append(parts, "--filter="+shellQuote(f))
	}
	if d.Exec {
		parts = append(parts, "exec")
	}
	if d.Script != "" {
		parts = append(parts, shellQuote(d.Script))
	}
	for _, a := range normalizeArgs(d.Args) {
		parts = append(parts, shellQuote(a))
	}
	d.Scope = strings.Join(parts, " ")
	return d
}

// safeBoolFlags は値を取らないことが確かなフラグ。これと "--k=v" だけのときに限り並べ替える。
//
// 省略可能な値を取るフラグは入れない。例えば vitest 4 の --silent [value] / --update [type]（-u）は
// 直後の位置引数を値として読むため、並べ替えると別の意味の呼び出しが同じ Scope になる
// （"--silent a.test.ts b.test.ts" と "a.test.ts --silent b.test.ts" は対象のテストが違う）。
var safeBoolFlags = map[string]bool{
	"--run": true, "--coverage": true, "--passWithNoTests": true, "--no-color": true,
	"--color": true, "--noEmit": true, "--pretty": true, "--incremental": true, "--skipLibCheck": true,
	"--fix": true, "--cache": true, "--quiet": true, "--headed": true,
	"--no-file-parallelism": true, "--typecheck": true, "--allowOnly": true, "--isolate": true,
	"--no-isolate": true, "--clearScreen": true,
}

// normalizeArgs は安全な場合だけフラグを並べ替える。
// すべてのフラグが "--k=v" か safeBoolFlags のときに限り、フラグを辞書順で先頭に、位置引数を元の順で後ろに置く。
// それ以外（値を取るか分からないフラグがある、"--" がある）は元の順序のまま返す。
func normalizeArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	var flags, pos []string
	for _, a := range args {
		if a == "--" {
			return append([]string(nil), args...)
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			if strings.Contains(a, "=") || safeBoolFlags[a] {
				flags = append(flags, a)
				continue
			}
			return append([]string(nil), args...)
		}
		pos = append(pos, a)
	}
	sort.Strings(flags)
	return append(flags, pos...)
}

// hasWatchArg は watch / UI モードを示す引数があるか。exec 形式（vitest など）では -w も watch とみなす。
func hasWatchArg(args []string, execForm bool) bool {
	for _, a := range args {
		name, val, hasEq := strings.Cut(a, "=")
		switch name {
		case "--watch", "--watchAll", "--ui":
			if hasEq && (val == "false" || val == "0") {
				continue
			}
			return true
		case "-w":
			if execForm {
				return true
			}
		}
	}
	return false
}

// installLike は依存関係を操作するコマンド。
var installLike = map[string]bool{
	"install": true, "i": true, "add": true, "remove": true, "rm": true, "uninstall": true, "un": true,
	"update": true, "up": true, "upgrade": true, "install-test": true, "it": true, "import": true,
	"rebuild": true, "rb": true, "prune": true, "fetch": true, "dedupe": true, "link": true, "ln": true,
	"unlink": true, "patch": true, "patch-commit": true, "patch-remove": true, "approve-builds": true,
	"ignored-builds": true, "setup": true, "self-update": true, "env": true,
}

// builtinCommands はジョブではない pnpm の組み込みコマンド。
var builtinCommands = map[string]bool{
	"why": true, "list": true, "ls": true, "ll": true, "la": true, "outdated": true, "audit": true,
	"licenses": true, "store": true, "root": true, "bin": true, "config": true, "c": true, "get": true,
	"set": true, "init": true, "publish": true, "pack": true, "deploy": true, "server": true,
	"doctor": true, "cache": true, "help": true, "completion": true, "sbom": true, "cat-file": true,
	"cat-index": true, "find-hash": true, "login": true, "logout": true, "whoami": true, "owner": true,
	"dist-tag": true, "version": true, "stop": true, "catalog": true, "exec-env": true,
}

// quoteForReason は理由表示用にスクリプト本文を短くする。
func quoteForReason(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 60 {
		s = s[:60] + "…"
	}
	return "\"" + s + "\""
}

// shellQuote は空白や記号を含む引数を単一引用符で囲む。
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%+=:,./_-", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
