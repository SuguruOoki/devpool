package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/scan"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// previewManager は開発サーバーをオンデマンドで起動し、lease・idle・LRU・ヘルスチェックで管理する。
// 実体は kind=preview の常駐ジョブで、メモリ予算と同時実行数はスケジューラが管理する。
type previewManager struct {
	mu    sync.Mutex
	items map[string]*previewItem // key = project + "\x00" + worktree
}

type previewItem struct {
	Key        string               `json:"-"`
	Project    string               `json:"project"`
	Worktree   string               `json:"worktree"`
	Name       string               `json:"worktree_name"`
	JobID      int64                `json:"job_id"`
	Port       int                  `json:"port"`
	URL        string               `json:"url"`
	State      string               `json:"state"` // starting / ready / unhealthy / stopped / crashed
	Pinned     bool                 `json:"pinned"`
	Leases     map[string]time.Time `json:"leases"` // 依頼元（agent:session / human）→ 期限
	StartedAt  time.Time            `json:"started_at"`
	LastUsed   time.Time            `json:"last_used"`
	IdleSince  time.Time            `json:"idle_since,omitempty"`
	HealthFail int                  `json:"health_failures"`
	ExitCode   int                  `json:"exit_code,omitempty"`
	Message    string               `json:"message,omitempty"`
	MemoryMB   int64                `json:"memory_mb"`
	run        *run
	stopping   bool
}

func (it *previewItem) live() bool {
	if it.run == nil || it.stopping {
		return false
	}
	it.run.mu.Lock()
	defer it.run.mu.Unlock()
	return !it.run.finished && it.run.stopState == ""
}

func (it *previewItem) clone() previewItem {
	v := *it
	v.Leases = maps.Clone(it.Leases)
	return v
}

func (it *previewItem) pin(d *Daemon, pinned bool) {
	it.Pinned = pinned
	d.sched.SetPreviewPinned(it.JobID, pinned)
}

const previewLeaseTTL = 30 * time.Minute

func newPreviewManager() *previewManager { return &previewManager{items: map[string]*previewItem{}} }

func previewKey(project, wt string) string { return project + "\x00" + wt }

func leaseOwner(agent, session string, human bool) string {
	if human || agent == "" {
		return "human"
	}
	if session != "" {
		return agent + ":" + shortID(session)
	}
	return agent
}

func shortID(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// handle は preview.* の要求を処理する。
func (pm *previewManager) handle(d *Daemon, cl *client, req ipc.Request) bool {
	switch req.Op {
	case "preview.start":
		go pm.start(d, cl, req)
		return true
	case "preview.release", "preview.stop", "preview.pin", "preview.unpin":
		pm.control(d, cl, req)
		return true
	case "preview.list":
		cl.send(ipc.Result(pm.status()))
		return true
	}
	return false
}

type previewParams struct {
	Submit ipc.SubmitRequest `json:"submit"`
	All    bool              `json:"all"`
}

func (pm *previewManager) start(d *Daemon, cl *client, req ipc.Request) {
	var p previewParams
	if err := json.Unmarshal(orEmpty(req.Params), &p); err != nil {
		cl.send(errEvent(core.ExitUsage, "preview の引数が不正です: %v", err))
		return
	}
	sr := p.Submit
	wt, err := worktree.Detect(sr.Cwd)
	if err != nil {
		cl.send(errEvent(core.ExitUsage, "Git の Worktree ではありません: %v", err))
		return
	}
	d.mu.Lock()
	projects := d.projects
	cfg := d.cfg
	d.mu.Unlock()
	proj, ok := worktree.MatchProject(wt, projects)
	if !ok {
		cl.send(errEvent(core.ExitUnavailable, "登録済みプロジェクトの Worktree ではありません（devpool project add）"))
		return
	}
	pv := proj.Preview
	if pv.Enabled != "" {
		cl.send(errEvent(core.ExitUnavailable, "%s の preview は無効です: %s", proj.Name, pv.Enabled))
		return
	}
	if len(pv.Command) == 0 {
		cl.send(errEvent(core.ExitUnavailable, "%s には preview のコマンドが設定されていません", proj.Name))
		return
	}
	owner := leaseOwner(sr.Agent, sr.Session, sr.Human)
	key := previewKey(proj.Name, wt.Root)
	d.serviceMu.Lock()
	locked := true
	defer func() {
		if locked {
			d.serviceMu.Unlock()
		}
	}()
	// 既存の preview を再利用する
	pm.mu.Lock()
	if it, ok := pm.items[key]; ok && it.live() {
		it.Leases[owner] = time.Now().Add(previewLeaseTTL)
		it.LastUsed = time.Now()
		it.IdleSince = time.Time{}
		if sr.Pin {
			it.pin(d, true)
		}
		view := it.clone()
		pm.mu.Unlock()
		cl.send(ipc.Result(view))
		return
	}
	pm.mu.Unlock()

	reserved := map[int]bool{}
	for _, other := range d.previewRuns() {
		if other.wt.Root == wt.Root {
			cl.send(errEvent(core.ExitTempFail, "同じ Worktree の開発サーバーを確認してください（job %d）", other.id))
			return
		}
		p, _ := strconv.Atoi(other.req.Extra["port"])
		reserved[p] = true
	}
	port := pv.Port
	if port > 0 {
		if reserved[port] || !portFree(port) {
			cl.send(errEvent(core.ExitTempFail, "ポート %d は使用中です%s。preview は起動しません", port, describeListener(port)))
			return
		}
	} else {
		port = pm.allocatePort(reserved)
		if port == 0 {
			cl.send(errEvent(core.ExitTempFail, "preview 用の空きポート（5170〜5199）がありません"))
			return
		}
	}
	argv := append([]string{}, pv.Command...)
	for _, a := range pv.PortArgs {
		argv = append(argv, strings.ReplaceAll(a, "{port}", strconv.Itoa(port)))
	}
	env := append([]string{}, sr.Env...)
	for k, v := range pv.Env {
		env = setEnv(env, k, v)
	}
	if pv.PortEnv != "" {
		env = setEnv(env, pv.PortEnv, strconv.Itoa(port))
	}
	est := pv.EstimateMB
	if est == 0 {
		est = cfg.EstimateMB(core.KindPreview)
	}
	sub := ipc.SubmitRequest{
		Cwd: filepath.Join(wt.Root, pv.Dir), Argv: argv, Env: env, Kind: string(core.KindPreview), Mode: string(core.ModeInPlace),
		Async: true, Agent: sr.Agent, Session: sr.Session, Source: "preview", Human: sr.Human, Pin: sr.Pin,
		Scope: "preview " + wt.Name, NoQueue: sr.NoQueue, TimeoutSec: 0,
	}
	sub.Extra = map[string]string{"port": strconv.Itoa(port)}
	if pv.Watch {
		sub.Extra["watch"] = "1"
	}
	// 投入の経過は依頼元に中継する（出力はログにだけ書く）
	forward := newSinkClient(func(ev ipc.Event) error {
		switch ev.Type {
		case ipc.EvAccepted, ipc.EvQueued, ipc.EvPreparing, ipc.EvStarted, ipc.EvNotice:
			cl.send(ipc.Event{Type: ipc.EvNotice, JobID: ev.JobID, Message: ev.Message})
		case ipc.EvRejected, ipc.EvExit, ipc.EvSuperseded:
			cl.send(ipc.Event{Type: ipc.EvNotice, JobID: ev.JobID, Message: ev.Message, State: ev.State, Code: ev.Code})
		}
		return nil
	})
	defer forward.close()
	r := d.submit(forward, sub)
	if r == nil {
		forward.flush(time.Second)
		cl.send(errEvent(core.ExitTempFail, "preview を起動できませんでした"))
		return
	}
	r.detach(forward)
	it := &previewItem{Key: key, Project: proj.Name, Worktree: wt.Root, Name: wt.Name, JobID: r.id, Port: port,
		URL: fmt.Sprintf("http://localhost:%d%s", port, pv.HealthPath), State: "starting", Pinned: sr.Pin,
		Leases: map[string]time.Time{owner: time.Now().Add(previewLeaseTTL)}, StartedAt: time.Now(), LastUsed: time.Now(), run: r}
	if pv.HealthPath == "" {
		it.URL = fmt.Sprintf("http://localhost:%d/", port)
	}
	pm.mu.Lock()
	pm.items[key] = it
	r.mu.Lock()
	finished := r.finished
	if !finished {
		r.onFinish = append(r.onFinish, func() { pm.onExit(d, key, r) })
	}
	r.mu.Unlock()
	pm.mu.Unlock()
	if finished {
		pm.onExit(d, key, r)
	}
	d.serviceMu.Unlock()
	locked = false

	timeout := time.Duration(cfg.Preview.StartTimeoutSecond) * time.Second
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	cl.send(ipc.Event{Type: ipc.EvNotice, JobID: r.id, Message: fmt.Sprintf("preview を起動しています（job %d, port %d）", r.id, port)})
	for time.Now().Before(deadline) {
		select {
		case <-r.done:
			rec := r.snapshotRecord()
			cl.send(errEvent(core.ExitInternal, "preview が起動中に終了しました（exit %d）: %s。ログ: devpool logs %d", rec.ExitCode, rec.Message, r.id))
			return
		case <-time.After(time.Second):
		}
		if r.snapshotRecord().StartedAt.IsZero() {
			continue // 待機中
		}
		if healthy(d, r, port, pv.HealthPath) {
			pm.mu.Lock()
			if !it.live() {
				pm.mu.Unlock()
				continue
			}
			it.State = "ready"
			view := it.clone()
			pm.mu.Unlock()
			_ = d.store.AddEvent("info", "preview.ready", fmt.Sprintf("%s %s port=%d job=%d", proj.Name, wt.Name, port, r.id))
			cl.send(ipc.Result(view))
			return
		}
	}
	d.stopRun(r, core.StateTimedOut, fmt.Sprintf("preview が %s 以内に応答しなかったため停止しました", timeout))
	cl.send(errEvent(core.ExitTimeout, "preview が %s 以内に応答しませんでした（ログ: devpool logs %d）", timeout, r.id))
}

func (pm *previewManager) onExit(d *Daemon, key string, r *run) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	it, ok := pm.items[key]
	if !ok || it.run != r {
		return
	}
	rec := r.snapshotRecord()
	it.ExitCode = rec.ExitCode
	it.Message = rec.Message
	if rec.State == core.StateFailed || (rec.State == core.StateSucceeded && it.State == "ready") {
		it.State = "crashed"
		_ = d.store.AddEvent("warn", "preview.crash", fmt.Sprintf("%s %s job=%d exit=%d", it.Project, it.Name, r.id, rec.ExitCode))
	} else {
		it.State = "stopped"
	}
	// 停止済みのものは少しの間だけ表示に残す
	go func() {
		time.Sleep(10 * time.Minute)
		pm.mu.Lock()
		if cur, ok := pm.items[key]; ok && cur.run == r {
			delete(pm.items, key)
		}
		pm.mu.Unlock()
	}()
}

func (pm *previewManager) control(d *Daemon, cl *client, req ipc.Request) {
	var p previewParams
	_ = json.Unmarshal(orEmpty(req.Params), &p)
	wt, err := worktree.Detect(p.Submit.Cwd)
	if err != nil && !p.All {
		cl.send(errEvent(core.ExitUsage, "Git の Worktree ではありません（すべてを対象にするには --all）"))
		return
	}
	owner := leaseOwner(p.Submit.Agent, p.Submit.Session, p.Submit.Human)
	pm.mu.Lock()
	var targets []*previewItem
	for _, it := range pm.items {
		if p.All || it.Worktree == wt.Root {
			targets = append(targets, it)
		}
	}
	var stop []*run
	for _, it := range targets {
		switch req.Op {
		case "preview.release":
			if p.All {
				it.Leases = map[string]time.Time{}
			} else {
				delete(it.Leases, owner)
			}
			if len(it.Leases) == 0 && it.IdleSince.IsZero() {
				it.IdleSince = time.Now()
			}
		case "preview.pin":
			it.pin(d, true)
		case "preview.unpin":
			it.pin(d, false)
		case "preview.stop":
			if it.live() {
				it.stopping = true
				stop = append(stop, it.run)
			}
		}
	}
	n := len(targets)
	pm.mu.Unlock()
	n += d.controlServers(req.Op, wt.Root, p.Submit, p.All)
	for _, r := range stop {
		d.stopRun(r, core.StateCanceled, "devpool preview --stop により停止しました")
	}
	cl.send(ipc.Result(map[string]any{"op": req.Op, "count": n}))
}

// tick はヘルスチェック・lease の期限切れ・idle 停止を行う。
func (pm *previewManager) tick(d *Daemon) {
	d.mu.Lock()
	idle := time.Duration(d.cfg.Preview.IdleTimeoutSeconds) * time.Second
	d.mu.Unlock()
	if idle <= 0 {
		idle = 180 * time.Second
	}
	now := time.Now()
	pm.mu.Lock()
	var stop []*previewItem
	for _, it := range pm.items {
		if !it.live() {
			continue
		}
		for o, exp := range it.Leases {
			if now.After(exp) {
				delete(it.Leases, o)
			}
		}
		if j, ok := d.sched.Get(it.JobID); ok {
			it.MemoryMB = j.MeasuredMB
		}
		if len(it.Leases) == 0 {
			if it.IdleSince.IsZero() {
				it.IdleSince = now
			}
			if !it.Pinned && now.Sub(it.IdleSince) > idle {
				stop = append(stop, it)
			}
		} else {
			it.IdleSince = time.Time{}
		}
	}
	items := make([]*previewItem, 0, len(pm.items))
	for _, it := range pm.items {
		if it.live() && it.State != "starting" {
			items = append(items, it)
		}
	}
	pm.mu.Unlock()
	for _, it := range items {
		ok := healthy(d, it.run, it.Port, "")
		pm.mu.Lock()
		if !it.live() || pm.items[it.Key] != it {
			pm.mu.Unlock()
			continue
		}
		if ok {
			it.HealthFail = 0
			it.State = "ready"
		} else {
			it.HealthFail++
			if it.HealthFail >= 3 {
				it.State = "unhealthy"
			}
		}
		pm.mu.Unlock()
	}
	for _, it := range stop {
		pm.stopIdle(d, it, idle, fmt.Sprintf("利用者がいない状態が %s 続いたため停止しました（idle）", idle))
	}
}

func (pm *previewManager) idleItems() []*previewItem {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	var out []*previewItem
	for _, it := range pm.items {
		if it.live() && !it.Pinned && len(it.Leases) == 0 {
			view := it.clone()
			out = append(out, &view)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].LastUsed.Before(out[b].LastUsed) }) // LRU
	return out
}

func (pm *previewManager) reclaimableMB() int64 {
	var n int64
	for _, it := range pm.idleItems() {
		n += it.MemoryMB
	}
	return n
}

// reclaimIdle は利用者のいない pin されていない preview を古い順にすべて止める。
func (pm *previewManager) reclaimIdle(d *Daemon) {
	for _, it := range pm.idleItems() {
		pm.stopIdle(d, it, 0, "他のジョブのためにメモリを回収しました（利用者のいない preview を停止）")
	}
}

func (pm *previewManager) stopIdle(d *Daemon, it *previewItem, after time.Duration, msg string) {
	pm.mu.Lock()
	cur := pm.items[it.Key]
	ok := cur != nil && cur.run == it.run && cur.live() && !cur.Pinned && len(cur.Leases) == 0 && (after == 0 || !cur.IdleSince.IsZero() && time.Since(cur.IdleSince) >= after)
	if ok {
		cur.stopping = true
	}
	pm.mu.Unlock()
	if ok {
		d.stopRun(it.run, core.StateCanceled, msg)
	}
}

type previewStatus struct {
	Items []previewItem `json:"items"`
}

func (pm *previewManager) status() any {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	st := previewStatus{Items: []previewItem{}}
	for _, it := range pm.items {
		v := it.clone()
		st.Items = append(st.Items, v)
	}
	sort.Slice(st.Items, func(a, b int) bool { return st.Items[a].StartedAt.Before(st.Items[b].StartedAt) })
	for i := range st.Items {
		it := &st.Items[i]
		pin := ""
		if it.Pinned {
			pin = " pinned"
		}
		leases := make([]string, 0, len(it.Leases))
		for o := range it.Leases {
			leases = append(leases, o)
		}
		sort.Strings(leases)
		idle := ""
		if !it.IdleSince.IsZero() {
			idle = fmt.Sprintf(" idle %s", time.Since(it.IdleSince).Round(time.Second))
		}
		it.Message = strings.TrimSpace(fmt.Sprintf("%s %s %s %s job %d %s lease[%s]%s%s", it.Project, it.Name, it.State, it.URL, it.JobID,
			core.FormatMB(float64(it.MemoryMB)), strings.Join(leases, ","), idle, pin))
	}
	return map[string]any{"items": summarizeItems(st.Items)}
}

func summarizeItems(items []previewItem) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		b, _ := json.Marshal(it)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		m["summary"] = it.Message
		out = append(out, m)
	}
	return out
}

func (pm *previewManager) managedPIDs() map[int]string { return nil }
func (pm *previewManager) close()                      {}

// allocatePort は 5170〜5199 から、使用中でも他の preview の割り当てでもないポートを選ぶ。
func (pm *previewManager) allocatePort(used map[int]bool) int {
	pm.mu.Lock()
	for _, it := range pm.items {
		if it.live() {
			used[it.Port] = true
		}
	}
	pm.mu.Unlock()
	for p := 5170; p <= 5199; p++ {
		if used[p] {
			continue
		}
		if portFree(p) {
			return p
		}
	}
	return 0
}

// portFree は IPv4 と IPv6 の loopback の両方で待ち受けできるか（vite は localhost=::1 で待ち受けることがある）。
func portFree(port int) bool {
	for _, addr := range []string{fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("[::1]:%d", port)} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			if strings.Contains(addr, "::1") && strings.Contains(err.Error(), "assign requested address") {
				continue // IPv6 が無効
			}
			return false
		}
		l.Close()
	}
	return true
}

func describeListener(port int) string {
	for pid, ports := range scan.ListeningPorts() {
		for _, p := range ports {
			if p == port {
				return fmt.Sprintf("（pid %d が待ち受け中）", pid)
			}
		}
	}
	return ""
}

var previewHTTP = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func healthy(d *Daemon, r *run, port int, path string) bool {
	r.mu.Lock()
	proc := r.proc
	r.mu.Unlock()
	if ok, _, _ := serverSockets(d.ctx, proc, port, 0); !ok {
		return false
	}
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://localhost:%d%s", port, path), nil)
	if err != nil {
		return false
	}
	resp, err := previewHTTP.Do(req)
	if err != nil {
		// HTTP でなくても TCP で待ち受けていれば起動済みとみなす
		c, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), time.Second)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}
	resp.Body.Close()
	return resp.StatusCode < 500
}

var _ = os.Getpid
var _ = config.Default
