package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/daemon"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/levels"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// baseSubmit は共通オプションから投入要求を組み立てる。
func baseSubmit(f *flags) (ipc.SubmitRequest, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return ipc.SubmitRequest{}, err
	}
	timeout, err := f.i("timeout", 0)
	if err != nil {
		return ipc.SubmitRequest{}, err
	}
	if f.has("timeout") && (timeout < 1 || int64(timeout) > int64((1<<63-1)/time.Second)) {
		return ipc.SubmitRequest{}, fmt.Errorf("--timeout は有効な正の秒数で指定してください")
	}
	prio, err := f.i("priority", 0)
	if err != nil {
		return ipc.SubmitRequest{}, err
	}
	env := os.Environ()
	agent, session := shim.AgentFromEnv(shim.EnvMap(env))
	req := ipc.SubmitRequest{
		Cwd: cwd, Env: env, Mode: f.s("mode"), TimeoutSec: timeout, Priority: prio,
		Exclusive: f.b("exclusive"), Force: f.b("force"), NoQueue: f.b("no-queue"), Async: f.b("async"), DryRun: f.b("dry-run"),
		Agent: agent, Session: session, Source: "cli",
		Human: f.b("human") || agent == "",
	}
	if pj := os.Getenv(core.EnvJobID); pj != "" {
		if id, err := strconv.ParseInt(pj, 10, 64); err == nil {
			req.ParentJob = id
		}
	}
	return req, nil
}

func submitAndStream(req ipc.SubmitRequest, f *flags) int {
	argv := req.Argv
	env := req.Env
	return streamJob(ipc.Request{Op: "submit", Submit: &req}, streamOpts{
		quiet: f.b("quiet"), json: f.b("json"), async: req.Async,
		onChild: func() int {
			// 親ジョブの内側から呼ばれた: 親の資源でそのまま実行する（デッドロック防止）
			if len(argv) == 0 {
				errorf("親ジョブの内側では既定コマンドを解決できません。コマンドを直接実行してください")
				return exitUsage
			}
			return execDirect(argv, env)
		},
	})
}

// cmdKind は typecheck / test / lint / build / e2e。
func cmdKind(name string, args []string) int {
	var bools, values []string
	switch name {
	case "typecheck":
		bools = []string{"src", "full", "cold"}
	case "test":
		bools = []string{"changed", "sql", "unit"}
	case "lint", "build":
		bools = []string{"cold"}
	case "e2e":
		bools = []string{"headless", "headed", "changed"}
		values = []string{"browser"}
	}
	f := parseFlags(args, bools, values)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	req, err := baseSubmit(f)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	req.Cold = f.b("cold")
	req.Args = append(append([]string{}, f.pos...), f.rest...)
	switch name {
	case "typecheck":
		if f.b("src") && f.b("full") {
			errorf("--src と --full は同時に指定できません")
			return exitUsage
		}
		req.Kind = string(core.KindTypecheckFull)
		if f.b("src") {
			req.Kind = string(core.KindTypecheckSrc)
		}
	case "test":
		req.Kind = string(core.KindUnitTest)
		if f.b("sql") {
			req.Kind = string(core.KindSQLTest)
		}
		if f.b("changed") {
			extra, err := changedTestArgs(req, f)
			if err != nil {
				errorf("%v", err)
				return exitUsage
			}
			if extra == nil {
				info(f.b("quiet"), "変更されたテストファイルがありません。テストは実行しません")
				return exitOK
			}
			req.Args = append(req.Args, extra...)
		}
	case "lint":
		req.Kind = string(core.KindLint)
	case "build":
		req.Kind = string(core.KindBuild)
	case "e2e":
		req.Kind = string(core.KindE2E)
		if f.b("headed") && f.b("headless") {
			errorf("--headed と --headless は同時に指定できません")
			return exitUsage
		}
		req.Headed = f.b("headed")
		req.Browser = f.s("browser")
		if f.b("changed") {
			req.Extra = map[string]string{"changed": "1"}
		}
	}
	return submitAndStream(req, f)
}

// changedTestArgs は test --changed の追加引数。
// inplace では vitest の --changed に任せる。sandbox では Git の管理情報を持ち込まないため、
// 変更されたテストファイルをフィルタとして渡す（ソースだけの変更から関連テストは推定しない）。
func changedTestArgs(req ipc.SubmitRequest, f *flags) ([]string, error) {
	info, err := worktree.Detect(req.Cwd)
	if err != nil {
		return nil, fmt.Errorf("Git の Worktree ではありません: %v", err)
	}
	p := pathsOrDie()
	projects, _ := config.LoadProjects(p)
	proj, _ := worktree.MatchProject(info, projects)
	mode := core.ExecMode(req.Mode)
	kc := config.KindConfig{}
	if proj != nil {
		kc, _ = proj.KindFor(core.JobKind(req.Kind))
		if mode == "" {
			mode = proj.ModeFor(core.JobKind(req.Kind))
		}
	}
	if mode == "" || mode == core.ModeInPlace {
		return []string{"--changed"}, nil
	}
	files, err := levels.ChangedFiles(info.Root, "")
	if err != nil {
		return nil, err
	}
	var out []string
	prefix := strings.TrimSuffix(kc.Dir, "/")
	for _, fl := range files {
		if !strings.Contains(fl, ".test.") && !strings.Contains(fl, ".spec.") {
			continue
		}
		if _, err := os.Stat(filepath.Join(info.Root, fl)); err != nil {
			continue // 削除されたテスト
		}
		if prefix != "" && prefix != "." {
			if !strings.HasPrefix(fl, prefix+"/") {
				continue
			}
			fl = strings.TrimPrefix(fl, prefix+"/")
		}
		out = append(out, fl)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if !f.b("quiet") {
		fmt.Fprintf(os.Stderr, "[devpool] 変更されたテストファイル %d 件を実行します（sandbox ではソースだけの変更から関連テストを推定しません）\n", len(out))
	}
	return out, nil
}

// cmdRun は任意のコマンドをジョブとして実行する。
func cmdRun(args []string) int {
	f := parseFlags(args, []string{"from-hook"}, []string{"kind", "scope"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	if f.b("help") {
		fmt.Print(runUsage)
		return exitOK
	}
	if f.hadDD && len(f.pos) != 0 {
		errorf("コマンド全体を -- の後に指定してください")
		return exitUsage
	}
	argv := f.rest
	if !f.hadDD {
		argv = f.pos
	}
	if len(argv) == 0 {
		errorf("実行するコマンドを -- の後に指定してください（例: devpool run --kind unit-test -- pnpm vitest run a.test.ts）")
		return exitUsage
	}
	req, err := baseSubmit(f)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	req.Argv = argv
	if code, ok := foregroundServer(req, f); ok {
		return code
	}
	req.Kind = f.s("kind")
	if req.Kind == "" {
		req.Kind = string(core.KindCustom)
	}
	if _, err := core.ParseKind(req.Kind); err != nil {
		errorf("%v", err)
		return exitUsage
	}
	req.Scope = f.s("scope")
	if req.Mode == "" {
		req.Mode = string(core.ModeInPlace)
	}
	if f.b("from-hook") {
		// Claude Code のフック（rewrite モード）が挿入した呼び出し。シムと同じ規則で種別を決める。
		if code, ok := applyFromHook(&req, f.has("kind"), f.has("scope")); !ok {
			return code
		}
	}
	return submitAndStream(req, f)
}

func jobIDArg(f *flags) (int64, bool) {
	if len(f.pos) != 1 || f.hadDD {
		errorf("ジョブ ID を 1 つ指定してください")
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(f.pos[0], "#"), 10, 64)
	if err != nil || id <= 0 {
		errorf("ジョブ ID が不正です: %s", f.pos[0])
		return 0, false
	}
	return id, true
}

func cmdCancel(args []string) int {
	f := parseFlags(args, nil, nil)
	id, ok := jobIDArg(f)
	if f.err != nil || !ok {
		return exitUsage
	}
	if f.b("dry-run") {
		if f.b("json") {
			printJSON(map[string]any{"job_id": id, "dry_run": true})
		} else {
			fmt.Printf("[dry-run] job %d を取り消す\n", id)
		}
		return exitOK
	}
	var response map[string]any
	if err := callReq(ipc.Request{Op: "cancel", JobID: id}, &response); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitInternal)
	}
	if f.b("json") {
		printJSON(response)
	} else if !f.b("quiet") {
		fmt.Printf("job %d の取り消しを要求しました\n", id)
	}
	return exitOK
}

// cmdSkip は待機中の検査を省略する。AI エージェントからはユーザーの承認（--approved）を求める。
func cmdSkip(args []string) int {
	f := parseFlags(args, []string{"approved"}, []string{"reason"})
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	id, ok := jobIDArg(f)
	if !ok {
		return exitUsage
	}
	agent, _ := shim.AgentFromEnv(shim.EnvMap(os.Environ()))
	var out map[string]any
	if err := callReq(ipc.Request{Op: "skip", JobID: id, Params: mustJSON(map[string]any{
		"reason": f.s("reason"), "approved": f.b("approved"), "agent": agent})}, &out); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitInternal)
	}
	if f.b("json") {
		printJSON(out)
	} else {
		fmt.Printf("job %d: %v\n", id, out["message"])
	}
	return exitOK
}

func cmdLogs(args []string) int {
	f := parseFlags(args, []string{"follow"}, nil)
	id, ok := jobIDArg(f)
	if f.err != nil || !ok {
		return exitUsage
	}
	return streamJob(ipc.Request{Op: "logs", JobID: id, Follow: f.b("follow")}, streamOpts{quiet: true})
}

// cmdResult はジョブの結果。--wait なら終了まで待ち、元のコマンドの終了コードを返す。
// 待たない場合、未終了なら 75 を返す。
func cmdResult(args []string) int {
	f := parseFlags(args, []string{"wait", "follow"}, nil)
	id, ok := jobIDArg(f)
	if f.err != nil || !ok {
		return exitUsage
	}
	if f.b("wait") || f.b("follow") {
		return streamJob(ipc.Request{Op: "result", JobID: id, Wait: true, Follow: f.b("follow")}, streamOpts{quiet: f.b("quiet"), json: f.b("json")})
	}
	var v daemon.JobView
	if err := callReq(ipc.Request{Op: "result", JobID: id}, &v); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitInternal)
	}
	if f.b("json") {
		printJSON(v)
	} else {
		printJobDetail(v)
	}
	if !v.State.Terminal() {
		return core.ExitTempFail
	}
	return v.ExitCode
}

func printJobDetail(v daemon.JobView) {
	fmt.Printf("job %d  %s  %s  %s\n", v.ID, v.Kind, v.Mode, v.State)
	fmt.Printf("  コマンド: %s\n", v.Command)
	if v.Project != "" {
		fmt.Printf("  プロジェクト: %s  Worktree: %s\n", v.Project, v.Worktree)
	}
	fmt.Printf("  予測 %s（%s）  ピーク %s\n", core.FormatMB(float64(v.EstimateMB)), v.Basis, core.FormatMB(float64(v.PeakMB)))
	fmt.Printf("  待機 %s  実行 %s\n", dur(v.WaitSeconds), dur(v.RunSeconds))
	if v.State.Terminal() {
		fmt.Printf("  終了コード %d\n", v.ExitCode)
	}
	if v.Message != "" {
		fmt.Printf("  %s\n", v.Message)
	}
}

func cmdExplain(args []string) int {
	f := parseFlags(args, nil, nil)
	id, ok := jobIDArg(f)
	if f.err != nil || !ok {
		return exitUsage
	}
	var out map[string]any
	if err := callReq(ipc.Request{Op: "explain", JobID: id}, &out); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitInternal)
	}
	if f.b("json") {
		printJSON(out)
	} else {
		fmt.Println(out["explain"])
		if choices, _ := out["choices"].([]any); len(choices) > 0 {
			fmt.Println("選べる対応:")
			for _, c := range choices {
				fmt.Printf("  %v\n", c)
			}
		}
	}
	return exitOK
}

func dur(sec float64) string {
	d := time.Duration(sec * float64(time.Second))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%.0fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
}
