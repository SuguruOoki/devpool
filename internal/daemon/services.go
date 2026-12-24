package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/shim"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// serverRun belongs to one foreground command (possibly multiple subscribers).
// Identity and limits are immutable. The run mutex protects all mutable state.
// There is no parallel job registry: scheduling, ownership, cancel, shutdown,
// recovery and exit codes are those of the normal daemon.
type serverRun struct {
	root, head                              string
	inputs                                  shim.ServerInputs
	startLimit, idleLimit                   time.Duration
	leases                                  map[*client]serverLease
	primary                                 *client
	lastUse                                 time.Time
	listening, connected, observed, closing bool
}

type serverLease struct {
	agent sysinfo.Basic
	owner string
}

func serverEstimate(cfg config.Config, kc config.KindConfig) int64 {
	if kc.EstimateMB > 0 {
		return kc.EstimateMB
	}
	est := cfg.EstimateMB(core.KindPreview)
	return est
}

func serverLimit(seconds int) time.Duration {
	if seconds <= 0 {
		seconds = 180
	}
	return time.Duration(seconds) * time.Second
}

// Only monitor a named, same-user agent ancestor. A short-lived shell is not
// an agent. A missing ancestor falls back to socket lifetime and idle timeout.
// Never send a signal to a wrapper, agent or process discovered this way.
func agentAncestor(pid int) sysinfo.Basic {
	for n := 0; n < 24 && pid > 1; n++ {
		b, err := sysinfo.GetBasic(pid)
		if err != nil || b.UID != os.Getuid() {
			break
		}
		switch strings.ToLower(b.Name) {
		case "claude", "claude-code", "codex", "codex-aarch64-ap", "codex-x86_64-app":
			return b
		}
		pid = b.PPID
	}
	return sysinfo.Basic{}
}

func agentGone(b sysinfo.Basic) bool {
	if b.PID == 0 {
		return false
	}
	cur, err := sysinfo.GetBasic(b.PID)
	return errors.Is(err, sysinfo.ErrNoProcess) || err == nil && (cur.UID != b.UID || !cur.StartTime.Equal(b.StartTime))
}

func (d *Daemon) previewRuns() []*run {
	d.mu.Lock()
	defer d.mu.Unlock()
	var runs []*run
	for _, r := range d.runs {
		if r.longLived {
			runs = append(runs, r)
		}
	}
	return runs
}

func (d *Daemon) startServer(cl *client, raw *ipc.SubmitRequest) *run {
	reject := func(msg string) *run {
		cl.send(ipc.Event{Type: ipc.EvRejected, Code: core.ExitTempFail, State: string(core.StateRejected), Message: msg})
		return nil
	}
	if raw == nil || len(raw.Argv) < 2 || !filepath.IsAbs(raw.Argv[0]) || !filepath.IsAbs(raw.Cwd) {
		return reject("開発サーバーの起動引数が不正です")
	}
	launcher := raw.Extra["launcher"]
	if (launcher != "pnpm" && launcher != "node") || filepath.Base(raw.Argv[0]) != launcher {
		return reject("起動経路を確認できません")
	}
	cfg, projects := d.configSnapshot()
	env := shim.EnvMap(raw.Env)
	// pnpm's real executable receives an incremented recursion guard. Check
	// the corresponding original environment, not a nested invocation.
	if launcher == "pnpm" && env[shim.EnvShimDepth] == "1" {
		delete(env, shim.EnvShimDepth)
	}
	if ok, _ := shim.ShouldIntercept(env, shim.InterceptConfig{Disabled: !cfg.Agents.InterceptPnpm}); !ok {
		return reject("AI 経由の起動を確認できません")
	}
	agent, session := shim.AgentFromEnv(env)
	switch agent {
	case "codex", "claude", "orca":
	default:
		agent = "agent"
	}
	pid, err := strconv.Atoi(raw.Extra["client_pid"])
	if err != nil || pid <= 1 {
		return reject("依頼元を確認できません")
	}
	lease := serverLease{agent: agentAncestor(pid), owner: serverOwner(agent, session)}
	wt, err := worktree.Detect(raw.Cwd)
	if err != nil {
		return reject("Worktree の判定に失敗しました")
	}
	p, ok := worktree.MatchProject(wt, projects)
	if !ok || p.ServerProfile == "" || p.ServerProfile != raw.Extra["profile"] {
		return reject("サーバー設定を確認してください。設定変更後は daemon の再読み込みが必要です")
	}
	s := shim.MatchServer(launcher, raw.Argv[1:], raw.Cwd, p, wt.Root)
	in, err := shim.InspectServer(s, wt.Root, wt.Head, raw.Cwd, raw.Argv, raw.Env)
	if err != nil {
		return reject(err.Error())
	}
	d.serviceMu.Lock()
	defer d.serviceMu.Unlock()
	for _, r := range d.previewRuns() {
		r.mu.Lock()
		srv := r.server
		if r.finished {
			r.mu.Unlock()
			continue
		}
		if srv != nil && srv.inputs.Key == in.Key && !srv.closing && r.stopState == "" {
			srv.leases[cl] = lease
			srv.lastUse = time.Now()
			r.clients[cl] = true
			r.detachedAt = time.Time{}
			cl.send(ipc.Event{Type: ipc.EvAttached, JobID: r.id, Message: fmt.Sprintf("同じ Worktree の %s を共有します（job %d / port %d）", in.Role, r.id, in.Port)})
			r.mu.Unlock()
			return r
		}
		why := ""
		port, _ := strconv.Atoi(r.req.Extra["port"])
		if srv != nil {
			port = srv.inputs.Port
		}
		switch {
		case port == in.Port:
			why = "同じポートが予約済みです"
		case r.wt.Root == wt.Root:
			why = "この Worktree では別の条件で起動済みです"
		}
		r.mu.Unlock()
		if why != "" {
			return reject(fmt.Sprintf("%s（job %d）。devpool servers で確認してください", why, r.id))
		}
	}
	if !portFree(in.Port) {
		return reject(fmt.Sprintf("port %d は既に使用中です。既存のプロセスはそのまま残します", in.Port))
	}
	st := &serverRun{root: wt.Root, head: wt.Head, inputs: in, startLimit: serverLimit(cfg.Preview.StartTimeoutSecond),
		idleLimit: serverLimit(cfg.Preview.IdleTimeoutSeconds), leases: map[*client]serverLease{cl: lease}, primary: cl, lastUse: time.Now()}
	// Do not accept arbitrary submit flags (force, async, pin, parent, ...)
	// on this IPC operation, even from another client of the same user.
	req := ipc.SubmitRequest{Cwd: raw.Cwd, Argv: raw.Argv, Env: raw.Env, Agent: agent, Kind: string(core.KindPreview),
		Source: "server", Mode: string(core.ModeInPlace), Scope: in.Role, TimeoutSec: int(st.startLimit / time.Second),
		Extra: map[string]string{"launcher": launcher, "profile": p.ServerProfile, "port": strconv.Itoa(in.Port)}}
	return d.submitRun(cl, req, st)
}

func (d *Daemon) revalidateServer(r *run) error {
	req := r.req
	wt, err := worktree.Detect(req.Cwd)
	changed := errors.New("待機中に Worktree、起動設定または DB スロットが変わったため開始しません")
	if err != nil || wt.Root != r.wt.Root || wt.Head != r.wt.Head || wt.GitDir != r.wt.GitDir || wt.CommonDir != r.wt.CommonDir {
		return changed
	}
	cfg, projects := d.configSnapshot()
	p, ok := worktree.MatchProject(wt, projects)
	if !ok || !cfg.Agents.InterceptPnpm || p.Name != r.proj.Name || p.ServerProfile != req.Extra["profile"] {
		return changed
	}
	s := shim.MatchServer(req.Extra["launcher"], req.Argv[1:], req.Cwd, p, wt.Root)
	in, err := shim.InspectServer(s, wt.Root, wt.Head, req.Cwd, req.Argv, req.Env)
	if err != nil || in != r.server.inputs {
		return changed
	}
	if !portFree(in.Port) {
		return errors.New("待機中にポートが使用されました。ほかのプロセスは停止しません")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.server.leases) == 0 || r.stopState != "" || r.server.closing {
		return errors.New("起動前に依頼元が切断しました")
	}
	return nil
}

// Restrict lsof to live members that have the original start time. In
// particular, an outbound DB connection, a debugger on a second port or
// another person's listener is not evidence of a request to this server.
func serverSockets(ctx context.Context, proc *procmgr.Proc, port, second int) (listening, active, observed bool) {
	if proc == nil || !procmgr.Verify(proc.Owner) {
		return false, false, false
	}
	pids := []string{strconv.Itoa(proc.Owner.PID)}
	for _, child := range proc.Tracker.Known() {
		if child.PID == proc.Owner.PID {
			continue
		}
		if b, err := sysinfo.GetBasic(child.PID); err == nil && b.UID == os.Getuid() && b.StartTime.Equal(child.Start) {
			pids = append(pids, strconv.Itoa(child.PID))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strings.Join(pids, ","), "-iTCP", "-F", "pfnT")
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"}
	raw, err := cmd.Output()
	if err != nil {
		var e *exec.ExitError
		if errors.As(err, &e) && e.ExitCode() == 1 && len(e.Stderr) == 0 && len(raw) == 0 {
			return false, false, true
		}
		return false, false, false
	}
	listening, active = parseSockets(string(raw), port, second)
	return listening, active, true
}

func parseSockets(raw string, port, second int) (listening, active bool) {
	var endpoint, state string
	ports := map[string]bool{}
	connections := map[string]bool{}
	record := func() {
		local, _, remote := strings.Cut(endpoint, "->")
		sep := strings.LastIndexByte(local, ':')
		if sep < 0 {
			return
		}
		n := local[sep+1:]
		if !remote && state == "LISTEN" {
			ports[n] = true
		}
		if remote && state == "ESTABLISHED" {
			connections[n] = true
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		switch {
		case strings.HasPrefix(line, "p") || strings.HasPrefix(line, "f"):
			record()
			endpoint, state = "", ""
		case strings.HasPrefix(line, "n"):
			endpoint = line[1:]
		case strings.HasPrefix(line, "TST="):
			state = line[4:]
		}
	}
	record()
	// turbo run dev may host two Vite applications in one process tree.
	// Count the second app's connections, but not outbound DB / proxy sockets.
	requested := strconv.Itoa(port)
	if second != 0 {
		other := strconv.Itoa(second)
		ready := ports[requested] && ports[other]
		return ready, ready && (connections[requested] || connections[other])
	}
	return ports[requested], ports[requested] && connections[requested]
}

func (r *run) releaseServerLocked(cl *client, msg string) {
	delete(r.server.leases, cl)
	delete(r.clients, cl)
	if cl == r.server.primary {
		r.server.primary = nil
	}
	cl.send(ipc.Event{Type: ipc.EvExit, JobID: r.id, State: string(core.StateCanceled), Code: core.ExitCanceled, Message: msg})
}

func (d *Daemon) monitorServer(r *run, now time.Time) {
	r.mu.Lock()
	s := r.server
	if r.finished || r.stopState != "" || s.closing {
		r.mu.Unlock()
		return
	}
	for cl, l := range s.leases {
		if agentGone(l.agent) {
			r.releaseServerLocked(cl, "起動した AI エージェントが終了しました")
		}
	}
	proc := r.proc
	needSample := len(s.leases) > 0 && proc != nil
	r.mu.Unlock()
	listening, active, observed := false, false, false
	if needSample {
		listening, active, observed = serverSockets(d.ctx, proc, s.inputs.Port, 0)
	}
	r.mu.Lock()
	if r.finished || r.stopState != "" || s.closing {
		r.mu.Unlock()
		return
	}
	becameReady := false
	if needSample {
		previouslyObserved := s.observed
		becameReady = observed && listening && !s.listening
		s.observed = observed
		if observed {
			if listening && (!s.listening || !previouslyObserved) || active {
				s.lastUse = now
			}
			s.listening, s.connected = listening, active
			if listening {
				r.deadline = time.Time{}
			} else if r.deadline.IsZero() {
				// A rebuild may temporarily stop the application.
				r.deadline = now.Add(s.startLimit)
			}
		}
	}
	state, msg := core.StateCanceled, ""
	switch {
	case len(s.leases) == 0:
		msg = "開発サーバーの最後の利用者が切断しました"
	case !r.deadline.IsZero() && !now.Before(r.deadline):
		state = core.StateTimedOut
		if r.rec.StartedAt.IsZero() {
			msg = "開発サーバーの待機上限を超えました"
		} else {
			msg = fmt.Sprintf("起動上限までに管理プロセスの port %d の待受を確認できませんでした", s.inputs.Port)
		}
	case s.listening && observed && !active && now.Sub(s.lastUse) >= s.idleLimit:
		msg = fmt.Sprintf("開発サーバーへの接続が %s 観測されなかったため停止しました（idle）", s.idleLimit)
	}
	if msg != "" {
		s.closing = true
	}
	r.mu.Unlock()
	if msg != "" {
		d.stopRun(r, state, msg)
	} else if becameReady {
		r.broadcast(ipc.Event{Type: ipc.EvNotice, JobID: r.id, Message: fmt.Sprintf("job %d で port %d の待受を確認しました（%s）", r.id, s.inputs.Port, s.inputs.Role)})
	}
}

type ServerView struct {
	JobID       int64  `json:"job_id"`
	Project     string `json:"project"`
	Worktree    string `json:"worktree"`
	Role        string `json:"role"`
	Watch       bool   `json:"watch"`
	Port        int    `json:"port"`
	State       string `json:"state"`
	Leases      int    `json:"leases"`
	MemoryMB    int64  `json:"memory_mb"`
	PeakMB      int64  `json:"peak_mb"`
	IdleSeconds *int   `json:"idle_seconds,omitempty"`
	WaitReason  string `json:"wait_reason,omitempty"`
	Summary     string `json:"summary"`
}

func (d *Daemon) serverViews() []ServerView {
	views := []ServerView{}
	for _, r := range d.previewRuns() {
		if r.server == nil {
			continue
		}
		r.mu.Lock()
		s := r.server
		in := s.inputs
		v := ServerView{JobID: r.id, Project: r.rec.Project, Worktree: r.wt.Root, Role: in.Role, Port: in.Port, Watch: in.Watch, Leases: len(s.leases), PeakMB: r.peakMB}
		switch {
		case r.finished || s.closing || r.stopState != "":
			v.State = "stopping"
		case r.rec.StartedAt.IsZero():
			v.State = "queued"
		case !s.observed && s.listening:
			v.State = "unknown"
		case !s.listening:
			v.State = "starting"
		case s.connected:
			v.State = "connected"
		default:
			v.State = "listening"
			idle := max(0, int(time.Since(s.lastUse).Seconds()))
			v.IdleSeconds = &idle
		}
		r.mu.Unlock()
		if j, ok := d.sched.Get(r.id); ok {
			v.MemoryMB = j.MeasuredMB
			v.WaitReason = j.WaitReason
		}
		v.Summary = fmt.Sprintf("job %d %s %s / %s  %s  port=%d  leases=%d  %s", v.JobID, v.Role, v.Project, filepath.Base(v.Worktree), v.State, v.Port, v.Leases, core.FormatMB(float64(v.MemoryMB)))
		if v.IdleSeconds != nil {
			v.Summary += fmt.Sprintf("  idle=%ds", *v.IdleSeconds)
		}
		if v.WaitReason != "" {
			v.Summary += "  " + v.WaitReason
		}
		views = append(views, v)
	}
	sort.Slice(views, func(i, j int) bool { return views[i].JobID < views[j].JobID })
	return views
}

func serverOwner(agent, session string) string {
	if session == "" || agent == "" {
		return ""
	}
	return agent + "\x00" + session
}

// A lease with no stable session identifier can only be returned by closing
// the wrapper. Never release a different Claude Code session by name alone.
func (d *Daemon) controlServers(op, root string, req ipc.SubmitRequest, all bool) int {
	if op != "preview.release" && op != "preview.stop" {
		return 0
	}
	owner := serverOwner(req.Agent, req.Session)
	n := 0
	for _, r := range d.previewRuns() {
		if r.server == nil || !all && r.wt.Root != root {
			continue
		}
		r.mu.Lock()
		if r.finished || r.server.closing {
			r.mu.Unlock()
			continue
		}
		stop := op == "preview.stop" && req.Human
		changed := stop
		if !stop {
			for cl, l := range r.server.leases {
				if all && req.Human || owner != "" && l.owner == owner {
					r.releaseServerLocked(cl, "devpool release で開発サーバーの利用を終了しました")
					changed = true
				}
			}
			stop = changed && len(r.server.leases) == 0
		}
		if stop {
			r.server.closing = true
		}
		r.mu.Unlock()
		if changed {
			n++
		}
		if stop {
			d.stopRun(r, core.StateCanceled, "開発サーバーの利用を終了しました")
		}
	}
	return n
}
