package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/integrate"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/redact"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// envIntegrateHome はテスト・動作確認用に統合先のホームディレクトリを差し替える環境変数。
// 実際の ~/.claude* や ~/.codex* に触れずに integrate / agent / hook を確かめるために使う。
const envIntegrateHome = "DEVPOOL_INTEGRATE_HOME"

// envHookMode はフックの動作（advise / rewrite）を設定ファイルを変えずに切り替える環境変数。
const envHookMode = "DEVPOOL_HOOK_MODE"

// integrateHome は統合先のホームディレクトリ（--home > DEVPOOL_INTEGRATE_HOME > 実際のホーム）。
func integrateHome(f *flags) (string, error) {
	h := ""
	if f != nil {
		h = f.s("home")
	}
	if h == "" {
		h = os.Getenv(envIntegrateHome)
	}
	if h == "" {
		var err error
		if h, err = os.UserHomeDir(); err != nil {
			return "", err
		}
	}
	if !filepath.IsAbs(h) {
		return "", fmt.Errorf("ホームディレクトリは絶対パスで指定してください: %s", h)
	}
	return filepath.Clean(h), nil
}

// selfBinary は自分自身の実行ファイル（シンボリックリンクは解決済み）。
func selfBinary() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(self); err == nil {
		self = r
	}
	return self, nil
}

// devpoolBinPath は設定ファイルやフックに書く devpool の場所。インストール先（~/.devpool/bin/devpool）が
// 自分自身を指していればそれを使い（ビルドし直しても場所が変わらない）、そうでなければ自分自身の絶対パス。
func devpoolBinPath(p paths.Paths) (string, error) {
	self, err := selfBinary()
	if err != nil {
		return "", err
	}
	installed := filepath.Join(p.Bin, "devpool")
	if r, err := filepath.EvalSymlinks(installed); err == nil {
		if a, err1 := os.Stat(r); err1 == nil {
			if b, err2 := os.Stat(self); err2 == nil && os.SameFile(a, b) {
				return installed, nil
			}
		}
	}
	return self, nil
}

func integrateEnv(p paths.Paths, f *flags) (integrate.Env, error) {
	home, err := integrateHome(f)
	if err != nil {
		return integrate.Env{}, err
	}
	bin, err := devpoolBinPath(p)
	if err != nil {
		return integrate.Env{}, err
	}
	return integrate.Env{Home: home, DataDir: p.Data, DevpoolBin: bin, ShimPath: filepath.Join(p.Shims, "pnpm")}, nil
}

// displayPath はホームディレクトリを ~ に置き換えた表示用のパス。
func displayPath(home, path string) string {
	for _, h := range []string{home, resolvedOr(home)} {
		if h == "" {
			continue
		}
		if rel, err := filepath.Rel(h, path); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return "~/" + filepath.ToSlash(rel)
		}
	}
	return path
}

func resolvedOr(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// ---- devpool agent claude|codex ----

// cmdAgent は Claude Code / Codex を、この起動に限った PATH と環境変数で起動する。
//
// グローバルな設定は変えない:
//   - PATH の先頭に devpool のシムのディレクトリを足し、DEVPOOL_AGENT・DEVPOOL_SHIM_DIR・DEVPOOL_SESSION を設定する。
//     シムは登録したプロジェクト以外のリポジトリ・人間の端末では素通しするので、他の作業には影響しない。
//   - chrome-devtools MCP は devpool 経由で起動するよう、その起動に限った設定で包む（Claude は --mcp-config、Codex は -c）。
//   - AI ツールのサンドボックスや権限確認を無効にするフラグは付けない。
func cmdAgent(args []string) int {
	f := parseFlags(args, []string{"no-guide", "project-mcp"}, []string{"home"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if f.b("help") || len(f.pos) != 1 || (f.pos[0] != "claude" && f.pos[0] != "codex") {
		fmt.Fprint(os.Stderr, `使い方: devpool agent claude|codex [--dry-run] [--no-guide] [--project-mcp] [-- エージェントに渡す引数]

  この起動に限って PATH の先頭に devpool のシムを足し、登録したプロジェクトの重いコマンド（pnpm typecheck など）を
  devpool のスケジューラに回します。人間の端末や他のリポジトリには影響しません。
  --dry-run      起動せずに、実行するコマンドと追加する環境変数を表示する
  --no-guide     devpool の使い方の案内（システムプロンプト）を追加しない
  --project-mcp  （claude）作業ディレクトリの .mcp.json のうち承認済みのサーバーも取り込む
`)
		if f.b("help") {
			return exitOK
		}
		return exitUsage
	}
	agent := f.pos[0]
	p := pathsOrDie()
	dry := f.b("dry-run")

	home, err := integrateHome(f)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	bin, err := devpoolBinPath(p)
	if err != nil {
		errorf("devpool の場所を特定できません: %v", err)
		return exitInternal
	}
	self, _ := selfBinary()
	cwd, err := os.Getwd()
	if err != nil {
		errorf("%v", err)
		return exitInternal
	}
	if !dry {
		if err := p.EnsureAll(); err != nil {
			errorf("ディレクトリを作成できません: %v", err)
			return exitInternal
		}
		if err := ensureShims(p); err != nil {
			errorf("シムの作成に失敗しました: %v", err)
			return exitInternal
		}
		cleanupStaleAgentDirs(p)
	}
	real, err := shim.ResolveReal(agent, os.Getenv("PATH"), []string{p.Shims}, self)
	if err != nil {
		errorf("%s が PATH に見つかりません: %v", agent, err)
		return 127
	}
	session := fmt.Sprintf("%s-%d", agent, os.Getpid())
	guide := integrate.AgentGuide(integrate.GuideOptions{DevpoolCommand: guideDevpoolCommand(bin)})
	opts := integrate.LaunchOptions{
		SessionID: session, Cwd: cwd, IncludeProjectMCPJSON: f.b("project-mcp"),
		ClaudeBin: real, CodexBin: real, ExtraArgs: f.rest, NoGuide: f.b("no-guide"), Guide: guide,
	}
	// 生成する MCP 設定（他のサーバーの env を含み得る）は devpool の run ディレクトリの下の
	// この起動専用のディレクトリ（0700）に置き、終了時に消す。
	agentDir := filepath.Join(p.Run, fmt.Sprintf("agent-%d", os.Getpid()))
	opts.DataDir = agentDir

	var argv []string
	var files map[string][]byte
	switch agent {
	case "claude":
		argv, files, err = integrate.ClaudeLaunch(home, bin, opts)
	case "codex":
		argv, err = integrate.CodexLaunch(home, bin, opts)
	}
	if err != nil {
		errorf("%s の起動設定を作れません: %v", agent, err)
		return exitInternal
	}

	added := map[string]string{
		"PATH":            p.Shims + string(os.PathListSeparator) + "（元の PATH。重複するシムのディレクトリは除く）",
		core.EnvAgent:     agent,
		core.EnvShimDir:   p.Shims,
		core.EnvSession:   session,
		shim.EnvShimDepth: "（削除）",
	}
	env := agentEnv(os.Environ(), p.Shims, agent, session)

	if dry {
		fmt.Printf("[dry-run] 起動するコマンド（%s）:\n", displayPath(home, real))
		for i, a := range redact.Args(argv) {
			if i == 0 {
				continue
			}
			fmt.Printf("  %s\n", shortenArg(a, 160))
		}
		fmt.Println("[dry-run] この起動に限って設定する環境変数:")
		keys := make([]string, 0, len(added))
		for k := range added {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			// 値はすべて devpool 自身が決めたもの（秘密ではない）。念のためトークン形式だけ伏せる。
			fmt.Printf("  %s=%s\n", k, redact.String(added[k]))
		}
		for path, content := range files {
			fmt.Printf("[dry-run] 生成するファイル（0600。終了時に削除）: %s\n", path)
			if names := mcpServerNames(content); len(names) > 0 {
				fmt.Printf("  MCP サーバー: %s（%s は devpool 経由で起動）\n", strings.Join(names, ", "), integrate.MCPServerName)
			}
		}
		fmt.Println("[dry-run] グローバルな設定ファイルは変更しません。サンドボックスや権限確認を無効にするフラグは付けません")
		return exitOK
	}

	if len(files) > 0 {
		if err := writePrivateFiles(agentDir, files); err != nil {
			_ = os.RemoveAll(agentDir)
			errorf("MCP 設定を書き出せません: %v", err)
			return exitInternal
		}
	}
	defer os.RemoveAll(agentDir)
	return runAgentChild(argv, env)
}

// guideDevpoolCommand は案内に書く devpool のコマンド。PATH の devpool が同じ実行ファイルなら "devpool"。
func guideDevpoolCommand(bin string) string {
	if lp, err := exec.LookPath("devpool"); err == nil {
		a, err1 := os.Stat(resolvedOr(lp))
		b, err2 := os.Stat(resolvedOr(bin))
		if err1 == nil && err2 == nil && os.SameFile(a, b) {
			return "devpool"
		}
	}
	return bin
}

// agentEnv はエージェントに渡す環境変数。PATH の先頭にシムのディレクトリを足す（既存の同じディレクトリは外す）。
// シムの深さは引き継がない（エージェントのシェルで最初に呼ばれる pnpm が深さ 0 から数える）。
func agentEnv(environ []string, shimDir, agent, session string) []string {
	m := shim.EnvMap(environ)
	path := shim.StripPath(m["PATH"], []string{shimDir})
	if path == "" {
		path = shimDir
	} else {
		path = shimDir + string(os.PathListSeparator) + path
	}
	out := setEnvList(environ, "PATH", path)
	out = setEnvList(out, core.EnvAgent, agent)
	out = setEnvList(out, core.EnvShimDir, shimDir)
	out = setEnvList(out, core.EnvSession, session)
	return unsetEnvList(out, shim.EnvShimDepth)
}

func unsetEnvList(env []string, key string) []string {
	prefix := key + "="
	out := env[:0:0]
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

func shortenArg(a string, max int) string {
	a = strings.ReplaceAll(a, "\n", "⏎")
	r := []rune(a)
	if len(r) <= max {
		return a
	}
	return string(r[:max]) + fmt.Sprintf("…（全 %d 文字）", len(r))
}

func mcpServerNames(content []byte) []string {
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(content, &doc) != nil {
		return nil
	}
	names := make([]string, 0, len(doc.MCPServers))
	for k := range doc.MCPServers {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// writePrivateFiles はファイルを 0700 のディレクトリに 0600 で書く（dir の外のパスは拒否する）。
func writePrivateFiles(dir string, files map[string][]byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	for path, content := range files {
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("想定外の出力先です: %s", path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		fh, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := fh.Write(content); err != nil {
			fh.Close()
			return err
		}
		if err := fh.Close(); err != nil {
			return err
		}
	}
	return nil
}

var agentDirPattern = regexp.MustCompile(`^agent-([0-9]+)$`)

// cleanupStaleAgentDirs は異常終了した devpool agent が残した生成ファイルを消す（プロセスが無いものだけ）。
func cleanupStaleAgentDirs(p paths.Paths) {
	entries, err := os.ReadDir(p.Run)
	if err != nil {
		return
	}
	for _, e := range entries {
		m := agentDirPattern.FindStringSubmatch(e.Name())
		if m == nil || !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err != nil || pid <= 0 || pid == os.Getpid() {
			continue
		}
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			_ = os.RemoveAll(filepath.Join(p.Run, e.Name()))
		}
	}
}

// runAgentChild はエージェントを子プロセスとして起動し、終了コードをそのまま返す。
//
// シグナルの扱い: 端末の前面で起動した場合、子は同じプロセスグループにいるので、端末の Ctrl+C（SIGINT）・
// Ctrl+\（SIGQUIT）は子にも直接届く。ここで重ねて送ると子は 2 回受け取る（Claude Code は Ctrl+C 2 回で終了する）ため、
// そのときは SIGINT・SIGQUIT を転送しない。SIGTERM・SIGHUP は devpool agent 自体に送られた場合に備えて常に転送する
// （重複して届いても害はない）。端末の前面でない場合（パイプ・背面ジョブ・kill で送られた場合）はすべて転送する。
func runAgentChild(argv []string, env []string) int {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		errorf("%s を起動できません: %v", argv[0], err)
		return 127
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				sig, _ := s.(syscall.Signal)
				if (sig == syscall.SIGINT || sig == syscall.SIGQUIT) && terminalSignalsReachUs() {
					continue
				}
				_ = cmd.Process.Signal(s)
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)
	return procmgr.ExitCodeOf(cmd.ProcessState, err)
}

// terminalSignalsReachUs は、標準入力が端末で、その端末の前面のプロセスグループが自分のグループか
// （= 端末の Ctrl+C が同じグループの子にも直接届くか）を返す。シグナルを受けた時点で判定する
// （ジョブ制御で前面・背面が入れ替わることがあるため）。/dev/null などの端末でない入力では false。
func terminalSignalsReachUs() bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	if errno != 0 {
		return false
	}
	return int(pgrp) == syscall.Getpgrp()
}

// ---- devpool integrate ----

func cmdIntegrate(args []string) int {
	f := parseFlags(args, []string{"yes", "all"}, []string{"home", "save", "plan"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if f.b("help") || len(f.pos) == 0 {
		fmt.Fprint(os.Stderr, `使い方: devpool integrate <status|plan|apply|revert> [項目...] [--yes] [--dry-run] [--json]

  グローバルな設定への統合（任意。devpool agent claude|codex を使う場合は不要）。項目:
    pnpm-shim    ~/.local/bin/pnpm のシンボリックリンクを devpool のシムに向ける
    node-shim    ~/.local/bin/node が空いている場合に限り AI の登録済みサーバー起動を管理する
    mcp-claude   ~/.claude.json の chrome-devtools MCP を devpool 経由で起動する
    mcp-codex    ~/.codex/config.toml の chrome-devtools MCP を devpool 経由で起動する
    claude-hook  ~/.claude/settings.json の PreToolUse に devpool のフックを追加する

  status                 各項目の状態
  plan [項目...]          変更内容（差分）を表示する。--save <file> で計画を保存
  apply <項目...>|--all   差分を表示する。--yes を付けたときだけ適用する（元のファイルはバックアップ）
  apply --plan <file>    保存した計画を適用する（計画の後に対象が変わっていれば適用しない）
  revert [項目...]        適用済みの項目を元に戻す。--yes を付けたときだけ実行する
`)
		if f.b("help") {
			return exitOK
		}
		return exitUsage
	}
	p := pathsOrDie()
	env, err := integrateEnv(p, f)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	sub, rest := f.pos[0], f.pos[1:]
	items, err := parseItems(rest)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	switch sub {
	case "status":
		return integrateStatus(env, items, f.b("json"))
	case "plan":
		return integratePlan(p, env, items, f)
	case "apply":
		return integrateApply(p, env, items, f)
	case "revert":
		return integrateRevert(env, items, f)
	}
	errorf("不明なサブコマンドです: %s（status / plan / apply / revert）", sub)
	return exitUsage
}

func parseItems(names []string) ([]integrate.ItemName, error) {
	known := map[integrate.ItemName]bool{}
	for _, it := range integrate.Items() {
		known[it] = true
	}
	var out []integrate.ItemName
	seen := map[integrate.ItemName]bool{}
	for _, n := range names {
		it := integrate.ItemName(n)
		if !known[it] {
			return nil, fmt.Errorf("不明な項目です: %s（%s）", n, joinItems(integrate.Items()))
		}
		if !seen[it] {
			seen[it] = true
			out = append(out, it)
		}
	}
	return out, nil
}

func joinItems(items []integrate.ItemName) string {
	s := make([]string, len(items))
	for i, it := range items {
		s[i] = string(it)
	}
	return strings.Join(s, " / ")
}

func statusLabel(st integrate.Status) string {
	switch {
	case st.Drift != "":
		return "要確認"
	case st.Applied && st.Recorded:
		return "適用済み"
	case st.Applied:
		return "適用済み（記録なし）"
	default:
		return "未適用"
	}
}

func integrateStatus(env integrate.Env, items []integrate.ItemName, asJSON bool) int {
	if len(items) == 0 {
		items = integrate.Items()
	}
	var all []integrate.Status
	code := exitOK
	for _, it := range items {
		st, err := integrate.StatusOf(env, it)
		if err != nil {
			st = integrate.Status{Item: it, Detail: err.Error()}
			code = exitInternal
		}
		all = append(all, st)
	}
	if asJSON {
		printJSON(all)
		return code
	}
	fmt.Println("グローバル設定への統合（任意。devpool agent claude|codex を使う場合は不要）")
	for _, st := range all {
		fmt.Printf("  %-12s %-10s %s\n", st.Item, statusLabel(st), displayPath(env.Home, st.File))
		if st.Drift != "" {
			fmt.Printf("               注意: %s\n", st.Drift)
		}
		if st.Detail != "" {
			fmt.Printf("               %s\n", redact.String(st.Detail))
		}
	}
	return code
}

// planItems は項目ごとの計画を作る。pnpm-shim はシムの実体が無いと計画できないので先に用意する
// （devpool 管理下のディレクトリだけに書く）。
func planItems(p paths.Paths, env integrate.Env, items []integrate.ItemName) ([]integrate.Plan, []error) {
	var plans []integrate.Plan
	var errs []error
	for _, it := range items {
		if it == integrate.ItemPnpmShim {
			if err := ensureShims(p); err != nil {
				errs = append(errs, fmt.Errorf("%s: シムを用意できません: %w", it, err))
				continue
			}
		}
		pl, err := integrate.PlanItem(env, it)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", it, err))
			continue
		}
		plans = append(plans, pl)
	}
	return plans, errs
}

func printPlan(env integrate.Env, pl integrate.Plan) {
	// 差分の表示は integrate がマスク済み。念のためトークン形式の文字列もここで伏せる。
	text := strings.Replace(pl.Text(), pl.File, displayPath(env.Home, pl.File), 1)
	fmt.Print(redact.String(text))
	if !strings.HasSuffix(text, "\n") {
		fmt.Println()
	}
}

func integratePlan(p paths.Paths, env integrate.Env, items []integrate.ItemName, f *flags) int {
	if len(items) == 0 {
		items = integrate.Items()
	}
	plans, errs := planItems(p, env, items)
	if f.b("json") {
		printJSON(plans)
	} else {
		for _, pl := range plans {
			printPlan(env, pl)
			fmt.Println()
		}
	}
	for _, e := range errs {
		errorf("%v", e)
	}
	if path := f.s("save"); path != "" {
		b, err := json.MarshalIndent(plans, "", "  ")
		if err == nil {
			err = os.WriteFile(path, append(b, '\n'), 0o600)
		}
		if err != nil {
			errorf("計画を保存できません: %v", err)
			return exitInternal
		}
		if !f.b("json") {
			fmt.Printf("計画を保存しました: %s（devpool integrate apply --plan %s --yes で適用）\n", path, path)
		}
	}
	if !f.b("json") {
		fmt.Println("何も変更していません。適用するには devpool integrate apply <項目> --yes")
	}
	if len(errs) > 0 {
		return exitInternal
	}
	return exitOK
}

func loadPlans(path string) ([]integrate.Plan, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var plans []integrate.Plan
	if err := json.Unmarshal(b, &plans); err != nil {
		var one integrate.Plan
		if err2 := json.Unmarshal(b, &one); err2 != nil || one.Item == "" {
			return nil, fmt.Errorf("%s: 計画の形式ではありません: %v", path, err)
		}
		plans = []integrate.Plan{one}
	}
	return plans, nil
}

var actionLabels = map[string]string{
	"applied":            "適用しました",
	"already-applied":    "既に適用済みです（変更なし）",
	"restored-exact":     "適用前の内容に戻しました",
	"inverse-edit":       "devpool が変えた部分だけを戻しました（他の変更は残しています）",
	"removed-created":    "devpool が作ったものを削除しました",
	"nothing-to-revert":  "戻すものはありません",
	"drift-not-reverted": "外部で変更されていたため戻していません",
}

func actionLabel(a string) string {
	if l, ok := actionLabels[a]; ok {
		return l
	}
	return a
}

func printResult(env integrate.Env, r integrate.Result) {
	fmt.Printf("✓ %s: %s（%s）\n", r.Item, actionLabel(r.Action), displayPath(env.Home, r.File))
	if r.Backup != "" {
		fmt.Printf("    バックアップ: %s\n", displayPath(env.Home, r.Backup))
	}
	for _, n := range r.Notes {
		fmt.Printf("    注意: %s\n", redact.String(n))
	}
}

func integrateApply(p paths.Paths, env integrate.Env, items []integrate.ItemName, f *flags) int {
	var plans []integrate.Plan
	var errs []error
	if path := f.s("plan"); path != "" {
		loaded, err := loadPlans(path)
		if err != nil {
			errorf("%v", err)
			return exitUsage
		}
		want := map[integrate.ItemName]bool{}
		for _, it := range items {
			want[it] = true
		}
		for _, pl := range loaded {
			if len(want) == 0 || want[pl.Item] {
				plans = append(plans, pl)
			}
		}
	} else {
		if len(items) == 0 {
			if !f.b("all") {
				errorf("適用する項目を指定してください（%s、またはすべてなら --all）", joinItems(integrate.Items()))
				return exitUsage
			}
			items = integrate.Items()
		}
		plans, errs = planItems(p, env, items)
	}
	for _, e := range errs {
		errorf("%v", e)
	}
	pending := 0
	for _, pl := range plans {
		printPlan(env, pl)
		fmt.Println()
		if !pl.NoOp {
			pending++
		}
	}
	if !f.b("yes") || f.b("dry-run") {
		if pending > 0 {
			fmt.Println("何も変更していません。上の差分を確認し、適用するには --yes を付けて再実行してください（元のファイルはバックアップします）")
		} else {
			fmt.Println("変更はありません")
		}
		if len(errs) > 0 {
			return exitInternal
		}
		return exitOK
	}
	code := exitOK
	if len(errs) > 0 {
		code = exitInternal
	}
	for _, pl := range plans {
		if pl.Item == integrate.ItemPnpmShim {
			if err := ensureShims(p); err != nil {
				errorf("%s: シムを用意できません: %v", pl.Item, err)
				code = exitInternal
				continue
			}
		}
		r, err := integrate.ApplyItem(env, pl)
		if err != nil {
			if errors.Is(err, integrate.ErrChangedSincePlan) {
				errorf("%s: %v", pl.Item, err)
			} else {
				errorf("%s: 適用できませんでした: %v", pl.Item, err)
			}
			code = exitInternal
			continue
		}
		printResult(env, r)
	}
	if code == exitOK {
		fmt.Println("新しく起動したセッションから反映されます（起動中の Claude Code / Codex には反映されません）。元に戻すには devpool integrate revert <項目> --yes")
	}
	return code
}

// recordedItems は integrations.json に適用の記録がある項目。
func recordedItems(dataDir string) ([]integrate.ItemName, error) {
	m, err := integrate.LoadManifest(dataDir)
	if err != nil {
		return nil, err
	}
	return manifestItems(m), nil
}

func manifestItems(m integrate.Manifest) []integrate.ItemName {
	var out []integrate.ItemName
	for _, it := range integrate.Items() {
		if m.Items[it] != nil {
			out = append(out, it)
		}
	}
	return out
}

func integrateRevert(env integrate.Env, items []integrate.ItemName, f *flags) int {
	if len(items) == 0 {
		rec, err := recordedItems(env.DataDir)
		if err != nil {
			errorf("適用の記録を読めません: %v", err)
			return exitInternal
		}
		items = rec
	}
	if len(items) == 0 {
		fmt.Println("適用済みの統合はありません（元に戻すものはありません）")
		return exitOK
	}
	dry := f.b("dry-run") || !f.b("yes")
	code := revertItems(env, items, dry)
	if dry {
		fmt.Println("何も変更していません。実行するには --yes を付けて再実行してください")
	}
	return code
}

func revertItems(env integrate.Env, items []integrate.ItemName, dry bool) int {
	code := exitOK
	for _, it := range items {
		st, err := integrate.StatusOf(env, it)
		if err != nil {
			errorf("%s: 状態を確認できません: %v", it, err)
			code = exitInternal
			continue
		}
		if dry {
			fmt.Printf("[dry-run] %s を元に戻します: %s（現在: %s）\n", it, displayPath(env.Home, st.File), statusLabel(st))
			if st.Drift != "" {
				fmt.Printf("    注意: %s\n", st.Drift)
			}
			if !st.Recorded {
				fmt.Println("    適用の記録が無いため、戻すものは無い見込みです")
			}
			continue
		}
		r, err := integrate.RevertItem(env, it)
		if err != nil {
			errorf("%s: 元に戻せませんでした: %v", it, err)
			code = exitInternal
			continue
		}
		printResult(env, r)
	}
	return code
}

// integrationDoctorChecks は doctor 用に各統合項目の状態を返す。
func integrationDoctorChecks(p paths.Paths) []check {
	env, err := integrateEnv(p, nil)
	if err != nil {
		return []check{{"warn", "エージェント統合", err.Error()}}
	}
	var out []check
	for _, it := range integrate.Items() {
		title := "統合 " + string(it)
		st, err := integrate.StatusOf(env, it)
		if err != nil {
			out = append(out, check{"warn", title, "状態を確認できません: " + redact.String(err.Error())})
			continue
		}
		where := displayPath(env.Home, st.File)
		switch {
		case st.Drift != "":
			out = append(out, check{"warn", title, st.Drift + "（" + where + "）"})
		case st.Applied:
			out = append(out, check{"ok", title, "適用済み（" + where + "）"})
		default:
			out = append(out, check{"info", title, "未適用（任意。devpool agent claude|codex を使えば不要。差分は devpool integrate plan " + string(it) + "）"})
		}
	}
	return out
}

// ---- devpool hook ----

// cmdHook は AI エージェントのフックとして呼ばれる。フックの失敗でエージェントを止めないよう、終了コードは常に 0。
func cmdHook(args []string) int {
	f := parseFlags(args, nil, []string{"home"})
	if f.err != nil || len(f.pos) != 1 {
		fmt.Fprintln(os.Stderr, "使い方: devpool hook claude-pretooluse [--mode advise|rewrite] | devpool hook codex-pretooluse")
		return exitOK
	}
	switch f.pos[0] {
	case "claude-pretooluse":
		return hookClaudePreToolUse(f, os.Stdin, os.Stdout)
	case "codex-pretooluse":
		fmt.Fprintln(os.Stderr, "devpool: codex-pretooluse は未対応です（Codex の PreToolUse フックの統合は未実装）。Codex では devpool agent codex の PATH のシムが重いコマンドを捕捉します")
		return exitOK
	}
	fmt.Fprintf(os.Stderr, "devpool: 不明なフックです: %s\n", f.pos[0])
	return exitOK
}

func hookClaudePreToolUse(f *flags, in io.Reader, out io.Writer) (code int) {
	code = exitOK
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "devpool hook: 内部エラーのため何もしません: %v\n", r)
			fmt.Fprint(out, "{}\n")
			code = exitOK
		}
	}()
	input, err := io.ReadAll(io.LimitReader(in, 4<<20))
	if err != nil {
		fmt.Fprintf(os.Stderr, "devpool hook: 入力を読めません: %v\n", err)
		fmt.Fprint(out, "{}\n")
		return exitOK
	}
	p := pathsOrDie()
	mode := integrate.HookMode(f.s("mode"))
	if mode == "" {
		mode = integrate.HookMode(os.Getenv(envHookMode))
	}
	if mode != integrate.HookRewrite {
		mode = integrate.HookAdvise
	}
	home, _ := integrateHome(f)
	dp, err := devpoolBinPath(p)
	if err != nil {
		dp = "devpool"
	}
	shimActive := os.Getenv(core.EnvShimDir) != ""
	if !shimActive {
		if _, ok, _ := integrate.RealPnpm(p.Data); ok {
			shimActive = true
		}
	}
	projects, err := config.LoadProjects(p)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devpool hook: プロジェクト設定を読めません: %v\n", err)
	}
	opt := integrate.HookOptions{Mode: mode, ShimActive: shimActive, DevpoolCommand: dp, Home: home}
	res, _ := integrate.ClaudePreToolUseWith(input, opt, hookClassifier(projects))
	_, _ = out.Write(res)
	return exitOK
}

// hookClassifier はフックが渡す "pnpm ..." を、シムと同じ規則で分類する。登録外のリポジトリ・
// シムからの呼び出しに限る種別（shim_only）・無効な種別は回さない（PATH のシムに任せる）。
func hookClassifier(projects []config.Project) func(cmd, cwd string) (bool, string) {
	return func(cmd, cwd string) (bool, string) {
		words, err := integrate.ShellWords(cmd)
		if err != nil || len(words) == 0 {
			return false, ""
		}
		dec, proj, ok := classifyPnpm(words[1:], cwd, projects)
		if !ok || dec.Action != shim.ActionRoute {
			return false, ""
		}
		if kc, found := proj.KindFor(dec.Kind); found && (kc.ShimOnly != "" || kc.Disabled != "") {
			return false, ""
		}
		return true, string(dec.Kind)
	}
}

// classifyPnpm は pnpm の引数（"pnpm" を除く）を、作業ディレクトリの属するプロジェクトの設定で分類する。
func classifyPnpm(args []string, cwd string, projects []config.Project) (shim.Decision, *config.Project, bool) {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return shim.Decision{}, nil, false
	}
	wt, err := worktree.Detect(cwd)
	if err != nil {
		return shim.Decision{}, nil, false
	}
	proj, ok := worktree.MatchProject(wt, projects)
	if !ok {
		return shim.Decision{}, nil, false
	}
	return shim.Classify(args, cwd, proj, wt.Root, readPackageScripts), proj, true
}

// applyFromHook は `devpool run --from-hook -- pnpm ...`（フックの書き換え）の要求に、シムと同じ分類で
// 種別と範囲を設定し、本物の pnpm を解決する。拒否すべきものは終了コードを返す（ok=false）。
func applyFromHook(req *ipc.SubmitRequest, kindGiven, scopeGiven bool) (code int, ok bool) {
	req.Source = "hook"
	if len(req.Argv) == 0 || filepath.Base(req.Argv[0]) != "pnpm" {
		return 0, true
	}
	p := pathsOrDie()
	projects, _ := config.LoadProjects(p)
	dec, proj, matched := classifyPnpm(req.Argv[1:], req.Cwd, projects)
	if !matched {
		return 0, true
	}
	switch dec.Action {
	case shim.ActionDeny:
		errorf("%s: このコマンドは %s の設定で実行しません（%s）", strings.Join(req.Argv, " "), proj.Name, dec.Reason)
		return exitUnavailable, false
	case shim.ActionRoute:
		if !kindGiven {
			req.Kind = string(dec.Kind)
		}
		if !scopeGiven {
			req.Scope = dec.Scope
		}
	}
	// 本物の pnpm を直接指定する（PATH のシムを経由させない）。pnpm-shim の適用済みなら記録した本物を優先する。
	self, _ := selfBinary()
	skip := []string{p.Shims}
	if d := os.Getenv(core.EnvShimDir); d != "" {
		skip = append(skip, d)
	}
	if rp, ok, _ := integrate.RealPnpm(p.Data); ok {
		if st, err := os.Stat(rp); err == nil && !st.IsDir() {
			req.Argv = append([]string{rp}, req.Argv[1:]...)
			return 0, true
		}
	}
	if real, err := shim.ResolveReal("pnpm", envValueOf(req.Env, "PATH"), skip, self); err == nil {
		req.Argv = append([]string{real}, req.Argv[1:]...)
	}
	return 0, true
}

func envValueOf(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return env[i][len(prefix):]
		}
	}
	return ""
}
