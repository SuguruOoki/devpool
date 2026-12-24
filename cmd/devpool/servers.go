package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/daemon"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

const serverHelp = "devpool servers [list|audit] [--json] | devpool servers explain [--cwd PATH] [--as-agent] [--json] -- node|pnpm ..."

func cmdServers(args []string) int {
	f := parseFlags(args, []string{"as-agent"}, []string{"cwd"})
	if f.err != nil || len(f.pos) > 1 {
		errorf("%s", serverHelp)
		return exitUsage
	}
	if f.b("help") {
		fmt.Println(serverHelp)
		return exitOK
	}
	if len(f.pos) == 0 || f.pos[0] == "list" || f.pos[0] == "audit" {
		if f.hadDD || f.has("cwd") || f.b("as-agent") {
			errorf("%s", serverHelp)
			return exitUsage
		}
		if len(f.pos) > 0 && f.pos[0] == "audit" {
			return serverAudit(f.b("json"))
		}
		var ss []daemon.ServerView
		if err := call("service.list", nil, &ss); err != nil {
			errorf("%v", err)
			return remoteCode(err, exitUnavailable)
		}
		if f.b("json") {
			printJSON(ss)
			return exitOK
		}
		if len(ss) == 0 {
			fmt.Println("自動管理中の開発サーバーはありません")
		}
		for _, s := range ss {
			fmt.Println(s.Summary)
		}
		return exitOK
	}
	if f.pos[0] != "explain" || len(f.rest) == 0 {
		errorf("%s", serverHelp)
		return exitUsage
	}
	cwd, err := filepath.Abs(f.s("cwd"))
	if err != nil {
		errorf("作業ディレクトリを確認できません")
		return exitUsage
	}
	return serverExplain(f, cwd)
}

func serverAudit(asJSON bool) int {
	var report daemon.ServerAuditReport
	if err := ipc.CallTimeout(pathsOrDie().Socket(), ipc.Request{Op: "service.audit", Version: ipc.ProtocolVersion}, &report, 6*time.Second); err != nil {
		errorf("稼働中の daemon に照会できません。devpool up で起動を確認してください（%v）", err)
		return exitUnavailable
	}
	if asJSON {
		printJSON(report)
		return exitOK
	}
	if len(report.Servers) == 0 {
		fmt.Println("登録プロジェクトで判定できた開発用 Node プロセスはありません")
	}
	for _, a := range report.Servers {
		state := "管理外"
		if a.Managed {
			state = "管理中"
		}
		fmt.Printf("%d %s %s/%s %s %s  %s\n", a.PID, state, a.Project, a.Worktree, a.Role, a.Agent, a.Reason)
	}
	if report.Incomplete {
		fmt.Println("一部のプロセスを確認できませんでした")
	}
	return exitOK
}

type serverExplanation struct {
	Action  string             `json:"action"`
	Reason  string             `json:"reason"`
	Shim    bool               `json:"shim_on_path"`
	AsAgent bool               `json:"as_agent"`
	Project string             `json:"project,omitempty"`
	Profile string             `json:"profile,omitempty"`
	Server  *shim.ServerInputs `json:"server,omitempty"`
}

// No daemon, listeners, package commands, PID inspection or writes.
func serverExplain(f *flags, cwd string) int {
	x := serverExplanation{AsAgent: f.b("as-agent")}
	finish := func(action, reason string) int {
		x.Action, x.Reason = action, reason
		if f.b("json") {
			printJSON(x)
		} else {
			fmt.Printf("%s  %s（PATH 上のシム %t）\n", action, reason, x.Shim)
			if x.Server != nil {
				fmt.Printf("  %s  %s  port=%d  watch=%t", x.Project, x.Server.Role, x.Server.Port, x.Server.Watch)
				fmt.Println()
			}
		}
		if action == "reject" {
			return exitUnavailable
		}
		return exitOK
	}
	name := f.rest[0]
	if name != "node" && name != "pnpm" {
		return finish("passthrough", "対象は PATH から呼ぶ node と pnpm です")
	}
	if bin, e := exec.LookPath(name); e == nil {
		me, _ := os.Executable()
		fi, err1 := os.Stat(bin)
		self, err2 := os.Stat(me)
		x.Shim = err1 == nil && err2 == nil && os.SameFile(fi, self)
	}
	p := pathsOrDie()
	cfg, err := config.Load(p)
	if err != nil {
		return finish("passthrough", "全体設定を確認できません")
	}
	wt, err := worktree.Detect(cwd)
	if err != nil {
		return finish("passthrough", "Git Worktree を確認できません")
	}
	projects, err := config.LoadProjects(p)
	if err != nil {
		return finish("passthrough", "プロジェクト設定を確認できません")
	}
	proj, ok := worktree.MatchProject(wt, projects)
	if !ok {
		return finish("passthrough", "登録対象外の Worktree です")
	}
	x.Project, x.Profile = proj.Name, proj.ServerProfile
	if x.Profile == "" {
		return finish("passthrough", "server_profile が設定されていません")
	}
	s := shim.MatchServer(name, f.rest[1:], cwd, proj, wt.Root)
	if s.Role == "" {
		return finish("passthrough", "自動管理する開発サーバーの起動形式に該当しません。通常の pnpm の分類は別に適用されます")
	}
	env := os.Environ()
	e := shim.EnvMap(env)
	if x.AsAgent {
		e["DEVPOOL_AGENT"] = "diagnostic"
	}
	if ok, why := shim.ShouldIntercept(e, shim.InterceptConfig{Disabled: !cfg.Agents.InterceptPnpm}); !ok {
		return finish("passthrough", why)
	}
	in, err := shim.InspectServer(s, wt.Root, wt.Head, cwd, f.rest, env)
	x.Server = &in
	if err != nil {
		return finish("reject", err.Error())
	}
	if !x.Shim {
		return finish("bypass", "この PATH ではコマンドが devpool を経由しません")
	}
	return finish("manage", "自動管理対象です。空きポート、メモリ、他のジョブとの排他は投入時に確認します")
}
