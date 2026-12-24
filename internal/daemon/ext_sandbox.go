package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/sandbox"
	"github.com/SuguruOoki/devpool/internal/snapshot"
)

// sandboxManager は検証専用環境（プロジェクトごとに 1 つ）を管理する。
// 1 つの Sandbox で同時に動くジョブはスケジューラのロック（sandbox:<project>）で 1 つに限る。
type sandboxManager struct {
	d         *Daemon
	mu        sync.Mutex
	store     *snapshot.Store
	root      string
	boxes     map[string]*sandbox.Sandbox // project → Sandbox
	inUse     map[string]int64            // project → job id
	lastSync  map[string]sandbox.SyncResult
	preparing map[int]string // 準備コマンドの PID → job:<id>:prepare
	refs      map[string]int // 待機中・実行中のジョブが参照するスナップショット
}

func newSandboxManager(d *Daemon) (*sandboxManager, error) {
	if err := os.MkdirAll(d.paths.Sandboxes, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(d.paths.Snapshots, 0o700); err != nil {
		return nil, err
	}
	return &sandboxManager{
		d: d, store: snapshot.NewStore(d.paths), root: d.paths.Sandboxes,
		boxes: map[string]*sandbox.Sandbox{}, inUse: map[string]int64{}, lastSync: map[string]sandbox.SyncResult{},
		preparing: map[int]string{}, refs: map[string]int{},
	}, nil
}

func (sm *sandboxManager) box(project string) (*sandbox.Sandbox, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sb, ok := sm.boxes[project]; ok {
		return sb, nil
	}
	sb, err := sandbox.Open(filepath.Join(sm.root, project, "0"), project)
	if err != nil {
		return nil, err
	}
	sm.boxes[project] = sb
	return sb, nil
}

// capture は投入時点の Worktree の内容をスナップショットにする（HEAD・staged・unstaged・未追跡・削除・rename・mode・symlink）。
func (sm *sandboxManager) capture(ctx context.Context, r *run) (string, error) {
	if r.wt.Root == "" {
		return "", errors.New("Git の Worktree ではありません")
	}
	sm.d.mu.Lock()
	opt := snapshot.OptionsFromConfig(sm.d.cfg.Snapshot, r.proj.Sandbox.Exclude)
	sm.d.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	sm.d.captureMu.Lock()
	defer sm.d.captureMu.Unlock()
	m, err := sm.store.Capture(cctx, r.wt.Root, opt)
	if err != nil {
		return "", err
	}
	sm.mu.Lock()
	sm.refs[m.ID]++
	sm.mu.Unlock()
	r.mu.Lock()
	r.onFinish = append(r.onFinish, func() {
		sm.mu.Lock()
		sm.refs[m.ID]--
		if sm.refs[m.ID] <= 0 {
			delete(sm.refs, m.ID)
		}
		sm.mu.Unlock()
	})
	r.mu.Unlock()
	return m.ID, nil
}

// prepare はスナップショットを Sandbox に同期し、依存関係の準備を行い、実行環境を返す。
func (sm *sandboxManager) prepare(ctx context.Context, d *Daemon, r *run) (*prepared, error) {
	proj := r.proj
	sb, err := sm.box(proj.Name)
	if err != nil {
		return nil, err
	}
	sm.mu.Lock()
	if other, busy := sm.inUse[proj.Name]; busy && other != r.id {
		sm.mu.Unlock()
		return nil, fmt.Errorf("sandbox %s は job %d が使用中です", proj.Name, other)
	}
	sm.inUse[proj.Name] = r.id
	sm.mu.Unlock()
	release := func() {
		sm.mu.Lock()
		if sm.inUse[proj.Name] == r.id {
			delete(sm.inUse, proj.Name)
		}
		sm.mu.Unlock()
	}
	r.mu.Lock()
	r.onFinish = append(r.onFinish, release)
	r.mu.Unlock()

	m, err := sm.store.Load(r.rec.SnapshotID)
	if err != nil {
		return nil, fmt.Errorf("スナップショット %s を読めません: %w", r.rec.SnapshotID, err)
	}
	t0 := time.Now()
	res, err := sb.Sync(ctx, sm.store, m, sandbox.SyncOptions{
		Preserve: proj.Sandbox.Preserve, CleanOnSwitch: proj.Sandbox.CleanOnSwitch,
		Cold: r.rec.Cold, ColdCleanup: r.kindCfg.ColdCleanup, DepsFiles: proj.Sandbox.DepsFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("同期に失敗しました: %w", err)
	}
	sm.mu.Lock()
	sm.lastSync[proj.Name] = res
	sm.mu.Unlock()
	msg := fmt.Sprintf("sandbox を同期しました（追加 %d / 更新 %d / 削除 %d / mode %d / 修復 %d, %s", res.Added, res.Updated, res.Deleted, res.ModeChanged, res.Repaired, time.Since(t0).Round(10*time.Millisecond))
	if res.FullResync {
		msg += ", 全件検証"
	}
	if r.rec.Cold {
		msg += ", コールド: 生成物と増分ビルドの記録を削除"
	}
	msg += "）"
	r.broadcast(ipc.Event{Type: ipc.EvPreparing, JobID: r.id, Message: msg})
	for _, w := range res.Warnings {
		r.broadcast(ipc.Event{Type: ipc.EvNotice, JobID: r.id, Message: "sandbox: " + w})
	}
	src := sb.SrcDir()
	env := sm.env(d, r, src)
	steps, err := sb.PlanPrepare(proj.Sandbox.Prepare)
	if err != nil {
		return nil, err
	}
	if len(steps) > 0 {
		names := make([]string, 0, len(steps))
		for _, s := range steps {
			names = append(names, firstNonEmptyStr(s.Name, strings.Join(s.Command, " ")))
		}
		r.broadcast(ipc.Event{Type: ipc.EvPreparing, JobID: r.id, Message: "依存関係を準備しています: " + strings.Join(names, ", ")})
	}
	runner := sandbox.RunnerFunc(func(ctx context.Context, dir string, argv []string, env []string) (int, error) {
		return sm.runStep(ctx, d, r, dir, argv, env)
	})
	if err := sb.Prepare(ctx, proj.Sandbox.Prepare, env, runner); err != nil {
		return nil, err
	}
	rel := relOrAbs(r.wt.Root, r.rec.Cwd)
	if filepath.IsAbs(rel) {
		return nil, fmt.Errorf("作業ディレクトリ %s が Worktree の外です", r.rec.Cwd)
	}
	dir := filepath.Join(src, rel)
	if !snapshot.PathWithin(dir, src) {
		return nil, fmt.Errorf("作業ディレクトリ %s が sandbox の外です", rel)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("sandbox に %s がありません", rel)
	}
	p := &prepared{Dir: dir, Env: env}
	if proj.Sandbox.RewriteOutput {
		p.SrcDir = src
		p.WorktreeRoot = r.wt.Root
	}
	return p, nil
}

// env は Sandbox で使う環境変数。依頼元の環境はそのまま渡さず、明示した値と引き継ぎ指定のものだけにする。
func (sm *sandboxManager) env(d *Daemon, r *run, src string) []string {
	keep := map[string]bool{}
	for _, k := range r.proj.Sandbox.EnvPassthrough {
		keep[k] = true
	}
	env := filterEnv(r.req.Env, func(k string) bool { return keep[k] })
	for k, v := range r.proj.Sandbox.Env {
		env = setEnv(env, k, v)
	}
	// Tool-specific trust settings must be explicitly opted into by the project.
	env = setEnv(env, core.EnvActive, "1")
	env = setEnv(env, core.EnvJobID, strconv.FormatInt(r.id, 10))
	env = setEnv(env, core.EnvSandboxRoot, src)
	env = setEnv(env, core.EnvWorktreeRoot, r.wt.Root)
	for k, v := range d.kindEnv(r) {
		env = setEnv(env, k, v)
	}
	return env
}

// runStep は準備コマンドを devpool の所有プロセスとして実行し、出力をジョブのログに書く。
func (sm *sandboxManager) runStep(ctx context.Context, d *Daemon, r *run, dir string, argv []string, env []string) (int, error) {
	path, err := lookPath(argv[0], envValue(env, "PATH"), dir)
	if err != nil {
		return 127, fmt.Errorf("コマンドが見つかりません: %s", argv[0])
	}
	r.write("stderr", []byte(fmt.Sprintf("[devpool] sandbox: %s（%s）\n", strings.Join(argv, " "), relOrAbs(filepath.Dir(dir), dir))))
	w := &streamWriter{r: r, stream: "stderr"}
	proc, err := procmgr.Start(procmgr.Spec{Argv: append([]string{path}, argv[1:]...), Dir: dir, Env: env, Stdout: w, Stderr: w,
		Role: "prepare", RefID: strconv.FormatInt(r.id, 10)})
	if err != nil {
		return 126, err
	}
	ref := fmt.Sprintf("job:%d:prepare", r.id)
	_ = d.store.PutOwned(ref, proc.Owner)
	sm.mu.Lock()
	sm.preparing[proc.Owner.PID] = ref
	sm.mu.Unlock()
	defer func() {
		sm.mu.Lock()
		delete(sm.preparing, proc.Owner.PID)
		sm.mu.Unlock()
		_ = d.store.DeleteOwned(ref)
	}()
	select {
	case <-proc.Done():
	case <-ctx.Done():
		procmgr.TerminateProc(proc, 5*time.Second)
		proc.WaitOutput(2 * time.Second)
		return 130, ctx.Err()
	}
	code := proc.ExitCode()
	procmgr.TerminateProc(proc, 3*time.Second) // 残った子孫を回収
	proc.WaitOutput(2 * time.Second)
	return code, nil
}

func firstNonEmptyStr(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

type sandboxView struct {
	Project    string    `json:"project"`
	Dir        string    `json:"dir"`
	Snapshot   string    `json:"snapshot,omitempty"`
	Worktree   string    `json:"worktree,omitempty"`
	SyncedAt   time.Time `json:"synced_at,omitempty"`
	PreparedAt time.Time `json:"prepared_at,omitempty"`
	InUseBy    int64     `json:"in_use_by,omitempty"`
	Summary    string    `json:"summary"`
}

func (sm *sandboxManager) status() any {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	var items []sandboxView
	for project, sb := range sm.boxes {
		st := sb.State()
		v := sandboxView{Project: project, Dir: sb.Dir, Snapshot: shortID(st.ManifestID), Worktree: filepath.Base(st.Worktree),
			SyncedAt: st.SyncedAt, PreparedAt: st.PreparedAt, InUseBy: sm.inUse[project]}
		use := "空き"
		if v.InUseBy != 0 {
			use = fmt.Sprintf("job %d が使用中", v.InUseBy)
		}
		v.Summary = fmt.Sprintf("%s: %s（snapshot %s from %s, 同期 %s, 依存の準備 %s）", project, use, firstNonEmptyStr(v.Snapshot, "-"),
			firstNonEmptyStr(v.Worktree, "-"), ago(st.SyncedAt), ago(st.PreparedAt))
		items = append(items, v)
	}
	sort.Slice(items, func(a, b int) bool { return items[a].Project < items[b].Project })
	if items == nil {
		items = []sandboxView{}
	}
	return map[string]any{"items": items}
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "未実施"
	}
	return time.Since(t).Round(time.Second).String() + " 前"
}

func (sm *sandboxManager) managedPIDs() map[int]string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	out := map[int]string{}
	for pid, ref := range sm.preparing {
		out[pid] = ref
	}
	return out
}

func (sm *sandboxManager) close() {}

// cleanup は参照されていない古いスナップショットのオブジェクトを消す。
func (sm *sandboxManager) cleanup(d *Daemon, dry bool, cutoff time.Time) []cleanupItem {
	keep := map[string]bool{}
	sm.mu.Lock()
	for id := range sm.refs {
		keep[id] = true
	}
	for _, sb := range sm.boxes {
		if id := sb.State().ManifestID; id != "" {
			keep[id] = true
		}
	}
	sm.mu.Unlock()
	// まだ開いていない Sandbox の状態も参照として残す
	if ents, err := os.ReadDir(sm.root); err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			if sb, err := sandbox.Open(filepath.Join(sm.root, e.Name(), "0"), e.Name()); err == nil {
				if id := sb.State().ManifestID; id != "" {
					keep[id] = true
				}
			}
		}
	}
	var opts []snapshot.GCOption
	if dry {
		opts = append(opts, snapshot.DryRun())
	}
	n, freed, err := sm.store.GC(keep, time.Since(cutoff), opts...)
	if err != nil {
		return []cleanupItem{{Path: sm.store.Root, Reason: "スナップショットの GC に失敗: " + err.Error()}}
	}
	if n == 0 {
		return nil
	}
	return []cleanupItem{{Path: sm.store.Root, Bytes: freed, Reason: fmt.Sprintf("参照されていないスナップショットのオブジェクト %d 個", n)}}
}
