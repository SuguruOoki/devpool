package daemon

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// This diagnostic must never grant ownership. Do not send raw argv, cwd,
// environment, session identifiers or hashes to the client.
type ServerAudit struct {
	PID      int    `json:"pid"`
	Project  string `json:"project"`
	Worktree string `json:"worktree"`
	Role     string `json:"role"`
	Managed  bool   `json:"managed"`
	Agent    string `json:"agent,omitempty"`
	Code     string `json:"code"`
	Reason   string `json:"reason"`
}

type ServerAuditReport struct {
	Servers    []ServerAudit `json:"servers"`
	Incomplete bool          `json:"incomplete"`
}

func (a *ServerAudit) classify(env map[string]string, older, enabled bool) {
	name, _ := shim.AgentFromEnv(env)
	switch name {
	case "codex", "claude", "orca":
		a.Agent = name
	case "":
	default:
		a.Agent = "agent"
	}
	switch {
	case a.Managed:
		a.Code, a.Reason = "managed", "所有権を確認済み"
	case older:
		a.Code, a.Reason = "predates_daemon", "現在の daemon より前から稼働中。起動後の取り込みは行いません"
	case !enabled:
		a.Code, a.Reason = "disabled", "設定で自動管理が無効です"
	case len(env) == 0:
		a.Code, a.Reason = "unknown_env", "起動環境を確認できません"
	default:
		if shim.DisabledByEnv(env) {
			a.Code, a.Reason = "opted_out", "DEVPOOL_DISABLE が有効です"
		} else if env[core.EnvActive] != "" || env[core.EnvJobID] != "" || shim.ShimDepth(env) > 0 {
			a.Code, a.Reason = "nested", "親コマンドから再入防止の設定を継承しています"
		} else if a.Agent == "" {
			a.Code, a.Reason = "no_agent_marker", "AI エージェントを示す環境変数が見つかりません"
		} else {
			a.Code, a.Reason = "unknown_path", "解決後の実行パスからは、絶対パス指定や起動時の PATH を特定できません"
		}
	}
}

func (d *Daemon) auditServers() ServerAuditReport {
	rep := ServerAuditReport{Servers: []ServerAudit{}}
	cfg, projects := d.configSnapshot()
	table := d.processTable(false)
	if len(table) == 0 {
		rep.Incomplete = true
		return rep
	}
	owned := d.managedPIDs()
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
	defer cancel()
	byDir := make(map[string]worktree.Info)
	for _, p := range table {
		if p.UID != os.Getuid() || (p.Name != "node" && filepath.Base(p.Path) != "node") {
			continue
		}
		if ctx.Err() != nil {
			rep.Incomplete = true
			break
		}
		args, env, err := sysinfo.GetArgsEnv(p.PID)
		if err != nil {
			rep.Incomplete = true
			continue
		}
		if len(args) < 2 || !shim.NodeCandidate(args[1:]) {
			continue
		}
		dir, err := sysinfo.GetCwd(p.PID)
		if err != nil || !filepath.IsAbs(dir) {
			rep.Incomplete = true
			continue
		}
		wt, ok := byDir[dir]
		if !ok {
			wt, err = worktree.DetectContext(ctx, dir)
			if err != nil {
				if ctx.Err() != nil {
					rep.Incomplete = true
				}
				continue
			}
			byDir[dir] = wt
		}
		proj, ok := worktree.MatchProject(wt, projects)
		if !ok {
			continue
		}
		s := shim.MatchServer("node", args[1:], dir, proj, wt.Root)
		if s.Role == "" {
			continue
		}
		cur, err := sysinfo.GetBasic(p.PID)
		if err != nil || cur.UID != p.UID || !cur.StartTime.Equal(p.StartTime) {
			continue
		}
		a := ServerAudit{PID: p.PID, Project: proj.Name, Worktree: wt.Name, Role: s.Role, Managed: owned[p.PID] != ""}
		a.classify(shim.EnvMap(env), p.StartTime.Before(d.startedAt), cfg.Agents.InterceptPnpm)
		rep.Servers = append(rep.Servers, a)
	}
	return rep
}
