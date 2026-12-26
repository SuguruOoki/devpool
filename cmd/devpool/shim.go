package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/integrate"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// shimMain は pnpm などのシムとして呼ばれたときの入口。
//
// 方針:
//   - 人間の端末（エージェントのマーカーが無い）・未登録のリポジトリ・devpool のジョブの内側では素通しする
//   - 素通し先は PATH 上で次に見つかる本物（依存同期ラッパー → mise のシム → pnpm）。シム自身は飛ばす
//   - 登録済みの開発サーバーは daemon 不通なら開始しない。通常の既存ジョブは警告して素通し
func shimMain(name string, args []string) int {
	env := os.Environ()
	envm := shim.EnvMap(env)
	p := pathsOrDie()
	real, passEnv, code := shimTarget(name, env, envm)
	if code != 0 {
		return code
	}
	passthrough := func() int { return execDirect(append([]string{real}, args...), passEnv) }

	if name == "node" && !shim.NodeCandidate(args) {
		return passthrough()
	}
	if skipCheck(p, name, args, envm) {
		return core.ExitOK
	}
	if ok, _ := shim.ShouldIntercept(envm, shim.InterceptConfig{}); !ok {
		return passthrough()
	}
	cfg, err := config.Load(p)
	if err != nil {
		return passthrough()
	}
	ok, _ := shim.ShouldIntercept(envm, shim.InterceptConfig{Disabled: !cfg.Agents.InterceptPnpm})
	if !ok || name != "pnpm" && name != "node" {
		return passthrough()
	}
	cwd, err := os.Getwd()
	if err != nil {
		return passthrough()
	}
	projects, _ := config.LoadProjects(p)
	wt, proj, err := worktree.Route(cwd, projects)
	if err != nil || proj == nil {
		return passthrough() // 登録外のリポジトリには影響させない
	}
	if s := shim.MatchServer(name, args, cwd, proj, wt.Root); s.Role != "" {
		return streamServer(s, name, real, args, cwd, passEnv, proj.ServerProfile, streamOpts{quiet: envm["DEVPOOL_QUIET"] == "1"})
	}
	if name == "node" {
		return passthrough()
	}
	dec := shim.Classify(args, cwd, proj, wt.Root, readPackageScripts)
	switch dec.Action {
	case shim.ActionDeny:
		fmt.Fprintf(os.Stderr, "[devpool] %s: このコマンドは %s の設定で実行しません（%s）\n", name, proj.Name, dec.Reason)
		return core.ExitUnavailable
	case shim.ActionRoute:
	default:
		return passthrough()
	}
	agent, session := shim.AgentFromEnv(envm)
	req := ipc.SubmitRequest{
		Cwd: cwd, Argv: append([]string{real}, args...), Env: passEnv, Kind: string(dec.Kind),
		Mode:  string(core.ModeInPlace), // エージェントが自分の Worktree で実行しようとしたものはその場で実行する（順番と予算だけ制御）
		Scope: dec.Scope, Agent: agent, Session: session, Source: "shim",
	}
	if pj := envm[core.EnvJobID]; pj != "" {
		if id, err := strconv.ParseInt(pj, 10, 64); err == nil {
			req.ParentJob = id
		}
	}
	if err := ensureDaemon(p); err != nil {
		fmt.Fprintf(os.Stderr, "[devpool] daemon に接続できないため、%s をそのまま実行します: %v\n", name, err)
		return passthrough()
	}
	quiet := envm["DEVPOOL_QUIET"] == "1"
	return streamJob(ipc.Request{Op: "submit", Submit: &req}, streamOpts{quiet: quiet, onChild: passthrough})
}

// skipCheck は、devpool skip で省略が選ばれた git commit のフック内で、その検査だけを外す。
func skipCheck(p paths.Paths, name string, args []string, envm map[string]string) bool {
	kind := core.JobKind(envm[core.EnvSkipCheck])
	if name != "pnpm" || envm[core.EnvActive] == "" || !kind.Skippable() {
		return false
	}
	cwd, err := os.Getwd()
	if err != nil {
		return false
	}
	projects, _ := config.LoadProjects(p)
	wt, proj, err := worktree.Route(cwd, projects)
	if err != nil || proj == nil {
		return false
	}
	if dec := shim.Classify(args, cwd, proj, wt.Root, readPackageScripts); dec.Action != shim.ActionRoute || dec.Kind != kind {
		return false
	}
	fmt.Fprintf(os.Stderr, "[devpool] %s を省略しました（未実行）: pnpm %s\n", kind, strings.Join(args[:min(len(args), 2)], " "))
	return true
}

func setEnvList(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return append(out, prefix+value)
}

// readPackageScripts は package.json の scripts を読む（シムの分類用）。
func readPackageScripts(dir string) (map[string]string, error) {
	return shim.ReadPackageScripts(dir)
}

// shimTarget is also used by untyped foreground "devpool run" calls. Resolve
// the same binary and child environment for both paths to share a lease.
func shimTarget(name string, env []string, envm map[string]string) (string, []string, int) {
	p := pathsOrDie()
	self, _ := os.Executable()
	skip := []string{p.Shims}
	if d := envm[core.EnvShimDir]; d != "" {
		skip = append(skip, d)
	}
	if path, err := exec.LookPath(name); err == nil {
		if link, err := os.Stat(path); err == nil {
			if me, err := os.Stat(self); err == nil && os.SameFile(link, me) {
				skip = append(skip, filepath.Dir(path))
			}
		}
	}
	// pnpm-shim（~/.local/bin/pnpm の付け替え）を適用済みなら、付け替える前の本物
	// （依存同期ラッパーなど）を優先する。PATH から探すとラッパーを飛ばしてしまうため。
	real := ""
	if name == "pnpm" {
		if rp, ok, _ := integrate.RealPnpm(p.Data); ok {
			if st, err := os.Stat(rp); err == nil && !st.IsDir() {
				real = rp
			}
		}
	}
	if real == "" {
		r, err := shim.ResolveReal(name, envm["PATH"], skip, self)
		if err != nil {
			fmt.Fprintf(os.Stderr, "devpool shim: 本物の %s が見つかりません: %v\n", name, err)
			return "", nil, 127
		}
		real = r
	}
	depth := shim.ShimDepth(envm)
	if name != "node" && depth >= shim.MaxShimDepth {
		fmt.Fprintf(os.Stderr, "devpool shim: %s のシムが循環しています（%s=%d）。PATH の設定を確認してください\n", name, shim.EnvShimDepth, depth)
		return "", nil, 70
	}
	// 本物に渡す環境ではシムのディレクトリを PATH から外す。依存同期ラッパーが
	// PATH から pnpm を探し直したときにシムへ戻ってくる循環を防ぐ。
	passEnv := env
	if name != "node" {
		passEnv = setEnvList(env, shim.EnvShimDepth, strconv.Itoa(depth+1))
		passEnv = setEnvList(passEnv, "PATH", shim.StripPath(envm["PATH"], skip))
	}
	return real, passEnv, 0
}

func streamServer(s shim.Server, name, real string, args []string, cwd string, env []string, profile string, opts streamOpts) int {
	if s.Reject != "" {
		errorf("%s", s.Reject)
		return core.ExitUnavailable
	}
	// No unmanaged fallback. An older daemon cannot silently accept this op.
	req := ipc.SubmitRequest{Cwd: cwd, Argv: append([]string{real}, args...), Env: env,
		Extra: map[string]string{"launcher": name, "client_pid": strconv.Itoa(os.Getpid()), "profile": profile}}
	return streamJob(ipc.Request{Op: "service.start", Submit: &req}, opts)
}

// Preserve explicit execution modes, timeouts, async and custom kinds.
// In the simple foreground form, "run -- pnpm dev" is the very same server
// as "pnpm dev", even if the global node link is not installed.
func foregroundServer(req ipc.SubmitRequest, f *flags) (int, bool) {
	if req.Human || req.ParentJob != 0 || len(req.Argv) < 2 || req.Async || req.Force || req.Exclusive || req.NoQueue ||
		f.has("kind") || f.has("scope") || f.has("mode") || f.has("priority") || f.has("timeout") {
		return 0, false
	}
	name, args := req.Argv[0], req.Argv[1:]
	if name != "pnpm" && name != "node" || name == "node" && !shim.NodeCandidate(args) {
		return 0, false
	}
	p := pathsOrDie()
	cfg, err := config.Load(p)
	if err != nil {
		return 0, false
	}
	envm := shim.EnvMap(req.Env)
	if ok, _ := shim.ShouldIntercept(envm, shim.InterceptConfig{Disabled: !cfg.Agents.InterceptPnpm}); !ok {
		return 0, false
	}
	wt, err := worktree.Detect(req.Cwd)
	if err != nil {
		return 0, false
	}
	projects, err := config.LoadProjects(p)
	if err != nil {
		return 0, false
	}
	proj, ok := worktree.MatchProject(wt, projects)
	if !ok {
		return 0, false
	}
	s := shim.MatchServer(name, args, req.Cwd, proj, wt.Root)
	if s.Role == "" {
		return 0, false
	}
	if req.DryRun {
		in, err := shim.InspectServer(s, wt.Root, wt.Head, req.Cwd, req.Argv, req.Env)
		if err != nil {
			errorf("%v", err)
			return exitUnavailable, true
		}
		if f.b("json") {
			printJSON(map[string]any{"dry_run": true, "kind": core.KindPreview, "mode": core.ModeInPlace, "project": proj.Name, "server": in})
		} else {
			fmt.Printf("dry-run: server %s（port %d / inplace / %s）\n", s.Role, in.Port, proj.Name)
		}
		return exitOK, true
	}
	real, env, code := shimTarget(name, req.Env, envm)
	if code != 0 {
		return code, true
	}
	return streamServer(s, name, real, args, req.Cwd, env, proj.ServerProfile, streamOpts{quiet: f.b("quiet"), json: f.b("json")}), true
}
