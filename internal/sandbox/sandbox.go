// Package sandbox はスナップショットを検証専用のディレクトリ（Sandbox）に増分同期する。
//
// 構成:
//
//	Dir/src                    スナップショットを実体化したツリー（ジョブはここで動く）
//	Dir/.devpool-sandbox.json  状態（現在のマニフェスト、Worktree、依存関係の指紋など）
//	Dir/.devpool-index.json    実体化したファイルの stat とハッシュ（変更検出用）
//	Dir/.devpool-sandbox.lock  同期・準備の排他ロック
//
// 安全性:
//   - 実体化は clonefile(2)（copy-on-write）かコピーだけで行い、ハードリンクは使わない。
//     Sandbox 内での書き込みが元の Worktree やオブジェクトストアに波及することはない。
//   - 参照先が絶対パス、または Sandbox の外に出るシンボリックリンクは実体化しない。
//   - 親ディレクトリがシンボリックリンクに置き換えられていても辿らない（外部への書き込み・削除を防ぐ）。
//   - 同期の前に「同期中」の印を状態ファイルに書き、終わったら消す。中断された場合、
//     次の同期で全ファイルを再ハッシュして検証する。
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/snapshot"
)

const (
	stateFileName = ".devpool-sandbox.json"
	indexFileName = ".devpool-index.json"
	lockFileName  = ".devpool-sandbox.lock"
	stateVersion  = 1
	// maxPending は Prepare 用に覚えておく変更パスの上限。超えたら「すべて変わった」とみなす。
	maxPending = 5000
	// maxKept は SyncResult.Kept に載せる件数の上限。
	maxKept = 200
)

// ErrBusy は別の同期・準備が同じ Sandbox を使っていることを表す。
var ErrBusy = errors.New("sandbox: busy (another sync or prepare is running)")

// ErrObjectMissing はマニフェストが参照するオブジェクトがストアに無いことを表す（GC 済みなど）。
var ErrObjectMissing = errors.New("sandbox: snapshot object missing from store")

// State は Sandbox の永続状態。
type State struct {
	Version       int       `json:"version"`
	Project       string    `json:"project"`
	ManifestID    string    `json:"manifest_id"` // 現在実体化されているスナップショット
	Worktree      string    `json:"worktree"`    // そのスナップショットの取り込み元
	Head          string    `json:"head"`
	Branch        string    `json:"branch"`
	SyncedAt      time.Time `json:"synced_at"`
	LastCold      bool      `json:"last_cold"`
	Syncing       bool      `json:"syncing"` // 同期中の印。true のまま残っていれば中断された
	SyncingTo     string    `json:"syncing_to,omitempty"`
	SyncStartedAt time.Time `json:"sync_started_at,omitempty"`

	DepsFingerprint    string    `json:"deps_fingerprint"` // 最後に準備が成功したときの依存関係の指紋
	PreparedAt         time.Time `json:"prepared_at"`
	PendingFingerprint string    `json:"pending_fingerprint,omitempty"` // 次の Prepare で記録する指紋
	PendingChanged     []string  `json:"pending_changed,omitempty"`     // 最後の準備成功以降に変わったパス
	PendingAll         bool      `json:"pending_all,omitempty"`         // 変更パスが多すぎる・不明
}

// Sandbox は 1 つの検証専用ディレクトリ。
// Sync・Prepare はロックファイルでプロセス間の同時実行を防ぐ（使用中なら ErrBusy）。
// Sync・Prepare・SetDepsFingerprint を 1 つの Sandbox 値に対して複数の goroutine から同時に呼ばないこと。
// State は同期中・準備中でも別の goroutine から呼んでよい（最後に読み書きした状態の写しを返す）。
type Sandbox struct {
	Dir     string
	Project string
	state   State

	pubMu sync.Mutex
	pub   State // State() が返す写し（loadState・saveState のたびに更新する）
}

// Open は Sandbox を開く（無ければ作る）。別のプロジェクトの Sandbox ならエラー。
func Open(dir, project string) (*Sandbox, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	// src は Sync が作る。ここで作ると、src が消されていた場合（node_modules ごと失われた場合）に
	// Sync がそれを検出できず、依存関係の準備をやり直さなくなる。
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	sb := &Sandbox{Dir: abs, Project: project}
	if err := sb.loadState(); err != nil {
		return nil, err
	}
	if sb.state.Project != "" && project != "" && sb.state.Project != project {
		return nil, fmt.Errorf("sandbox: %s belongs to project %q, not %q", abs, sb.state.Project, project)
	}
	if project != "" {
		sb.state.Project = project
	}
	sb.publish()
	return sb, nil
}

// SrcDir は実体化したツリーのディレクトリ。
func (sb *Sandbox) SrcDir() string { return filepath.Join(sb.Dir, "src") }

// State は現在の状態の写しを返す。別の goroutine が Sync・Prepare している最中に呼んでもよい。
func (sb *Sandbox) State() State {
	sb.pubMu.Lock()
	defer sb.pubMu.Unlock()
	st := sb.pub
	st.PendingChanged = append([]string(nil), sb.pub.PendingChanged...)
	return st
}

// publish は sb.state の写しを State() 用に公開する。sb.state を書き換える goroutine から呼ぶ。
func (sb *Sandbox) publish() {
	st := sb.state
	st.PendingChanged = append([]string(nil), sb.state.PendingChanged...)
	sb.pubMu.Lock()
	sb.pub = st
	sb.pubMu.Unlock()
}

func (sb *Sandbox) statePath() string { return filepath.Join(sb.Dir, stateFileName) }
func (sb *Sandbox) indexPath() string { return filepath.Join(sb.Dir, indexFileName) }
func (sb *Sandbox) lockPath() string  { return filepath.Join(sb.Dir, lockFileName) }

// loadState は状態ファイルを読む。壊れていれば「中断された」とみなして全件検証させる。
func (sb *Sandbox) loadState() error {
	b, err := os.ReadFile(sb.statePath())
	if errors.Is(err, fs.ErrNotExist) {
		sb.state = State{Version: stateVersion, Project: sb.state.Project}
		sb.publish()
		return nil
	}
	if err != nil {
		return err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		sb.state = State{Version: stateVersion, Project: sb.Project, Syncing: true}
		sb.publish()
		return nil
	}
	sb.state = st
	sb.publish()
	return nil
}

func (sb *Sandbox) saveState() error {
	sb.state.Version = stateVersion
	if err := snapshot.WriteJSONAtomic(sb.statePath(), sb.state, 0o600); err != nil {
		return err
	}
	sb.publish()
	return nil
}

func (sb *Sandbox) lock() (func(), error) {
	unlock, err := snapshot.FileLock(sb.lockPath(), false, false)
	if errors.Is(err, snapshot.ErrBusy) {
		return nil, ErrBusy
	}
	return unlock, err
}

// SyncOptions は同期の設定。
type SyncOptions struct {
	// Preserve は消さない未追跡のパス（node_modules, .turbo, *.tsbuildinfo, dist など）。
	Preserve []string
	// CleanOnSwitch は Worktree・スナップショットを切り替えたときに消す生成物。
	CleanOnSwitch []string
	// Cold はマニフェストに無いものを node_modules を除いてすべて消す。
	Cold bool
	// KeepUnknown は Preserve にも CleanOnSwitch にも当たらない未知の未追跡パスを
	// 消さずに残し、SyncResult.Kept で報告する。既定（false）では消す。
	// 前回のジョブの生成物が次の検証に混ざる偽陽性を防ぐため。
	KeepUnknown bool
	// ColdCleanup は Cold のときに追加で消すもの。node_modules の中を消すには
	// "node_modules/.cache/**" のように node_modules を含むパスで書く。
	ColdCleanup []string
	// ForceFull は状態を信用せず、全ファイルを再ハッシュして検証する。
	ForceFull bool
	// DepsFiles・DepsExtra を渡すと、マニフェストから依存関係の指紋を計算し、
	// 次の Prepare で使う指紋として記録する（SyncResult.DepsFingerprint）。
	DepsFiles []string
	DepsExtra map[string]string
}

// SyncResult は同期の結果。
type SyncResult struct {
	ManifestID      string        `json:"manifest_id"`
	Added           int           `json:"added"`         // 新しく実体化したパス
	Updated         int           `json:"updated"`       // 内容・種別が変わったパス
	Deleted         int           `json:"deleted"`       // スナップショットから消えたパス
	ModeChanged     int           `json:"mode_changed"`  // 実行ビットだけ変わったパス
	Repaired        int           `json:"repaired"`      // マニフェストと食い違っていた（ジョブが書き換えた等）ので戻したパス
	StaleRemoved    int           `json:"stale_removed"` // マニフェストに無い生成物を消した数
	Kept            []string      `json:"kept,omitempty"`
	KeptCount       int           `json:"kept_count"` // 残した未知の未追跡パスの数（Kept は先頭のみ）
	Skipped         []string      `json:"skipped,omitempty"`
	Warnings        []string      `json:"warnings,omitempty"`
	Duration        time.Duration `json:"duration"`
	FullResync      bool          `json:"full_resync"`
	WorktreeChanged bool          `json:"worktree_changed"`
	ManifestChanged bool          `json:"manifest_changed"`
	DepsFingerprint string        `json:"deps_fingerprint,omitempty"`
	NeedsPrepare    bool          `json:"needs_prepare"`
}

// indexEntry は実体化したファイルの記録。
type indexEntry struct {
	St snapshot.FileStat `json:"st"`
	H  string            `json:"h"`
}

func (sb *Sandbox) loadIndex() map[string]indexEntry {
	idx := map[string]indexEntry{}
	b, err := os.ReadFile(sb.indexPath())
	if err != nil {
		return idx
	}
	if json.Unmarshal(b, &idx) != nil {
		return map[string]indexEntry{}
	}
	return idx
}

// recordIntent は m のパスのうち prev（前回の同期で実体化したパス）に無いものを索引に書き足す。
// 書き足したエントリはハッシュが空なので、内容が一致しているとはみなされない（信用されない）。
// 書き足すパスが無ければ何もしない。
func (sb *Sandbox) recordIntent(prev map[string]indexEntry, m *snapshot.Manifest) error {
	var wal map[string]indexEntry
	for p := range m.Entries {
		if _, ok := prev[p]; ok {
			continue
		}
		if wal == nil {
			wal = make(map[string]indexEntry, len(prev)+len(m.Entries))
			for k, v := range prev {
				wal[k] = v
			}
		}
		wal[p] = indexEntry{}
	}
	if wal == nil {
		return nil
	}
	return snapshot.WriteJSONAtomic(sb.indexPath(), wal, 0o600)
}

// ensureRealDir は dir が（シンボリックリンクでない）実ディレクトリであるようにする。
// 無ければ作り、シンボリックリンクやファイルに置き換えられていれば、それ自体を消して（リンク先は
// 辿らない）作り直す。作った・作り直した場合は true を返す。
func ensureRealDir(dir string) (bool, error) {
	fi, err := os.Lstat(dir)
	switch {
	case err == nil && fi.IsDir():
		return false, nil
	case err == nil:
		if err := os.Remove(dir); err != nil {
			return false, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	return true, nil
}

// syncer は 1 回の同期の作業状態。
type syncer struct {
	sb    *Sandbox
	store *snapshot.Store
	src   string
	res   *SyncResult
	dirOK map[string]bool // 実ディレクトリ（シンボリックリンクでない）と確認済みの相対ディレクトリ
	// unknownDirs は cleanStale が中へ進んだ未知のディレクトリ（走査順）。
	unknownDirs []string
}

// Sync は Sandbox をマニフェスト m の内容に合わせる。
func (sb *Sandbox) Sync(ctx context.Context, store *snapshot.Store, m *snapshot.Manifest, opt SyncOptions) (SyncResult, error) {
	t0 := time.Now()
	res := SyncResult{}
	if m == nil {
		return res, errors.New("sandbox: nil manifest")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res.ManifestID = m.ID
	if m.Root != "" && snapshot.PathWithin(sb.Dir, m.Root) {
		// 同期すると依頼元の Worktree の中に書き込むことになる（設定の誤りなど）。
		return res, fmt.Errorf("sandbox: %s is inside the worktree %s; refusing to write into the source", sb.Dir, m.Root)
	}
	unlock, err := sb.lock()
	if err != nil {
		return res, err
	}
	defer unlock()
	if err := sb.loadState(); err != nil {
		return res, err
	}
	if sb.state.Project == "" {
		sb.state.Project = sb.Project
	}
	runlock, err := store.ReadLock()
	if err != nil {
		return res, err
	}
	defer runlock()

	src := sb.SrcDir()
	created, err := ensureRealDir(src)
	if err != nil {
		return res, err
	}
	// 既に使われていた Sandbox で src が消えていた・シンボリックリンク等に置き換えられていた場合、
	// 中身（node_modules を含む）は失われたので全件を実体化し直し、依存関係の準備もやり直させる。
	srcLost := created && (sb.state.ManifestID != "" || sb.state.Syncing || !sb.state.PreparedAt.IsZero())
	if srcLost {
		res.Warnings = append(res.Warnings, "src was missing or not a real directory; recreated it (full resync, prepare will run again)")
		sb.state.DepsFingerprint = ""
		sb.state.PreparedAt = time.Time{}
	}
	st := sb.state
	full := opt.ForceFull || st.Syncing || srcLost
	var old *snapshot.Manifest
	if st.ManifestID != "" {
		old, err = store.Load(st.ManifestID)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("previous manifest unavailable (%v); verifying all files", err))
			old = nil
			full = true
		}
	} else if !dirEmpty(src) {
		full = true
	}
	var prevTarget *snapshot.Manifest
	if st.Syncing && st.SyncingTo != "" && st.SyncingTo != m.ID && st.SyncingTo != st.ManifestID {
		prevTarget, _ = store.Load(st.SyncingTo)
	}
	res.FullResync = full
	res.WorktreeChanged = st.Worktree != m.Root
	res.ManifestChanged = st.ManifestID != m.ID
	switched := res.WorktreeChanged || res.ManifestChanged

	// 同期中の印を先に書く。
	sb.state.Syncing = true
	sb.state.SyncingTo = m.ID
	sb.state.SyncStartedAt = time.Now().UTC()
	if err := sb.saveState(); err != nil {
		return res, err
	}

	s := &syncer{sb: sb, store: store, src: src, res: &res, dirOK: map[string]bool{"": true}}
	// 索引は前回の同期で実体化したパスの一覧でもある。前のマニフェストが読めないときの削除に使う。
	prevIdx := sb.loadIndex()
	idx := prevIdx
	if full {
		idx = map[string]indexEntry{}
	}
	newIdx := make(map[string]indexEntry, len(m.Entries))
	// これから実体化しうるパスを索引に先に書き足す。同期が中断され、同期先のマニフェストが後で
	// GC されても、次の同期はこの索引から途中まで実体化したファイルを消せる。
	if err := sb.recordIntent(prevIdx, m); err != nil {
		return s.fail(t0, err)
	}

	// 1. スナップショットから消えたパスを削除する（追加より先に行い、ファイル ↔ ディレクトリの入れ替えに備える）。
	toDelete := map[string]bool{}
	for _, om := range []*snapshot.Manifest{old, prevTarget} {
		if om == nil {
			continue
		}
		for p := range om.Entries {
			if _, ok := m.Entries[p]; !ok {
				toDelete[p] = true
			}
		}
	}
	for p := range prevIdx {
		if _, ok := m.Entries[p]; !ok {
			toDelete[p] = true
		}
	}
	delPaths := sortedKeys(toDelete)
	for _, p := range delPaths {
		if ctx.Err() != nil {
			return s.fail(t0, ctx.Err())
		}
		removed, err := s.removeEntry(p)
		if err != nil {
			return s.fail(t0, err)
		}
		if removed {
			res.Deleted++
		}
	}
	s.removeEmptyParents(delPaths, opt.Preserve)

	// 2. マニフェストに無いもの（前のスナップショットの生成物・ジョブの出力）を片付ける。
	// 実体化より先に行う: 大文字・小文字を区別しないファイルシステムでは、名前の大文字・小文字だけが
	// 違う既存のディレクトリ（例: "Components" と "components"）の中に実体化されることがあり、
	// 実体化の後に片付けると、cold モードで実体化したばかりのファイルを消してしまう。
	if err := s.cleanStale(ctx, m, opt, switched); err != nil {
		return s.fail(t0, err)
	}
	// 片付けで消したディレクトリが「実ディレクトリ確認済み」に残らないよう、確認をやり直させる。
	s.dirOK = map[string]bool{"": true}

	// 3. マニフェストの各パスを検証し、必要なら実体化する。
	for i, p := range m.Paths() {
		if i%256 == 0 && ctx.Err() != nil {
			return s.fail(t0, ctx.Err())
		}
		e := m.Entries[p]
		var oe snapshot.Entry
		inOld := false
		if old != nil {
			oe, inOld = old.Entries[p]
		}
		action, ie, err := s.syncEntry(p, e, idx, full)
		if err != nil {
			return s.fail(t0, err)
		}
		if ie != nil {
			newIdx[p] = *ie
		}
		if action == actNone || action == actSkipped {
			continue
		}
		switch {
		case !inOld:
			res.Added++
		case oe.Hash != e.Hash || oe.Mode.IsSymlink() != e.Mode.IsSymlink() || oe.LinkTarget != e.LinkTarget:
			res.Updated++
		case oe.Mode != e.Mode:
			res.ModeChanged++
		default:
			res.Repaired++
		}
	}

	// 4. 状態を保存して同期中の印を消す。
	if err := snapshot.WriteJSONAtomic(sb.indexPath(), newIdx, 0o600); err != nil {
		return s.fail(t0, err)
	}
	changes := snapshot.Diff(old, m)
	if old == nil || full {
		sb.state.PendingAll = true
		sb.state.PendingChanged = nil
	} else if !sb.state.PendingAll {
		sb.state.PendingChanged = mergePending(sb.state.PendingChanged, changes.All())
		if len(sb.state.PendingChanged) > maxPending {
			sb.state.PendingAll = true
			sb.state.PendingChanged = nil
		}
	}
	if len(opt.DepsFiles) > 0 {
		fp, _ := FingerprintManifest(m, opt.DepsFiles, opt.DepsExtra)
		sb.state.PendingFingerprint = fp
		res.DepsFingerprint = fp
	}
	sb.state.ManifestID = m.ID
	sb.state.Worktree = m.Root
	sb.state.Head = m.Head
	sb.state.Branch = m.Branch
	sb.state.SyncedAt = time.Now().UTC()
	sb.state.LastCold = opt.Cold
	sb.state.Syncing = false
	sb.state.SyncingTo = ""
	sb.state.SyncStartedAt = time.Time{}
	if err := sb.saveState(); err != nil {
		return s.fail(t0, err)
	}
	if res.DepsFingerprint != "" {
		res.NeedsPrepare = sb.NeedsPrepare(res.DepsFingerprint)
	}
	res.Duration = time.Since(t0)
	return res, nil
}

// fail は途中で失敗した結果を返す（同期中の印は残し、次回は全件検証させる）。
func (s *syncer) fail(t0 time.Time, err error) (SyncResult, error) {
	s.res.Duration = time.Since(t0)
	return *s.res, err
}

func (s *syncer) warn(format string, args ...any) {
	s.res.Warnings = append(s.res.Warnings, fmt.Sprintf(format, args...))
}

type action int

const (
	actNone    action = iota // 既に一致していた
	actContent               // 内容を実体化した
	actChmod                 // 実行ビットだけ直した
	actSkipped               // 安全でないため実体化しなかった
)

// syncEntry は 1 つのパスを m の内容に合わせる。
func (s *syncer) syncEntry(p string, e snapshot.Entry, idx map[string]indexEntry, full bool) (action, *indexEntry, error) {
	if !snapshot.RelPathOK(p) {
		s.skip(p, "unsafe path in manifest")
		return actSkipped, nil, nil
	}
	dst := s.abs(p)
	parentOK, err := s.parentsAreDirs(path.Dir(p))
	if err != nil {
		return actNone, nil, err
	}
	if e.Mode.IsSymlink() {
		if why := unsafeLink(p, e.LinkTarget); why != "" {
			s.skip(p, why)
			// 古い版が残っていれば消す（ディレクトリは消さない）。
			if parentOK {
				if fi, err := os.Lstat(dst); err == nil && !fi.IsDir() {
					_ = os.Remove(dst)
				}
			}
			return actSkipped, nil, nil
		}
		if parentOK {
			if fi, err := os.Lstat(dst); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
				if cur, err := os.Readlink(dst); err == nil && cur == e.LinkTarget {
					return actNone, &indexEntry{St: snapshot.StatOf(fi), H: e.Hash}, nil
				}
			}
		}
		if err := s.materializeSymlink(p, e.LinkTarget); err != nil {
			return actNone, nil, err
		}
		fi, err := os.Lstat(dst)
		if err != nil {
			return actNone, nil, err
		}
		return actContent, &indexEntry{St: snapshot.StatOf(fi), H: e.Hash}, nil
	}

	if parentOK {
		if fi, err := os.Lstat(dst); err == nil && fi.Mode().IsRegular() {
			st := snapshot.StatOf(fi)
			contentOK := false
			if ie, ok := idx[p]; ok && !full && ie.H == e.Hash && ie.St == st {
				contentOK = true
			} else if fi.Size() == e.Size {
				if h, _, err := snapshot.HashFile(dst); err == nil && h == e.Hash {
					contentOK = true
				}
			}
			if contentOK {
				wantExec := e.Mode == snapshot.ModeExecutable
				isExec := fi.Mode().Perm()&0o100 != 0
				if wantExec == isExec {
					return actNone, &indexEntry{St: st, H: e.Hash}, nil
				}
				if err := os.Chmod(dst, fs.FileMode(e.Mode.Perm())); err != nil {
					return actNone, nil, err
				}
				fi2, err := os.Lstat(dst)
				if err != nil {
					return actNone, nil, err
				}
				return actChmod, &indexEntry{St: snapshot.StatOf(fi2), H: e.Hash}, nil
			}
		}
	}
	ie, err := s.materializeFile(p, e)
	if err != nil {
		return actNone, nil, err
	}
	return actContent, ie, nil
}

func (s *syncer) skip(p, why string) {
	s.res.Skipped = append(s.res.Skipped, p)
	s.warn("%s: %s", p, why)
}

// abs は相対パスを Sandbox 内の絶対パスにする。
func (s *syncer) abs(rel string) string {
	if rel == "" || rel == "." {
		return s.src
	}
	return filepath.Join(s.src, filepath.FromSlash(rel))
}

// parentsAreDirs は relDir までの各要素が実ディレクトリ（シンボリックリンクでない）か確かめる。
// 存在しない要素があれば false を返す（エラーではない）。
func (s *syncer) parentsAreDirs(relDir string) (bool, error) {
	if relDir == "." || relDir == "" {
		return true, nil
	}
	if s.dirOK[relDir] {
		return true, nil
	}
	parent := path.Dir(relDir)
	ok, err := s.parentsAreDirs(parent)
	if err != nil || !ok {
		return ok, err
	}
	fi, err := os.Lstat(s.abs(relDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		return false, err
	}
	if !fi.IsDir() {
		return false, nil
	}
	s.dirOK[relDir] = true
	return true, nil
}

// ensureDir は relDir までのディレクトリを作る。途中にファイルやシンボリックリンクがあれば
// それを消して（リンク先は辿らない）ディレクトリに置き換える。
func (s *syncer) ensureDir(relDir string) error {
	if relDir == "." || relDir == "" || s.dirOK[relDir] {
		return nil
	}
	if err := s.ensureDir(path.Dir(relDir)); err != nil {
		return err
	}
	full := s.abs(relDir)
	fi, err := os.Lstat(full)
	switch {
	case err == nil && fi.IsDir():
	case err == nil:
		s.warn("%s: replaced non-directory with directory", relDir)
		if err := os.Remove(full); err != nil {
			return err
		}
		if err := os.Mkdir(full, 0o755); err != nil {
			return err
		}
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(full, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	default:
		return err
	}
	s.dirOK[relDir] = true
	return nil
}

// prepareTarget は dst の場所を空ける。ディレクトリが居座っていれば中身ごと消す
// （RemoveAll はシンボリックリンクを辿らない）。
func (s *syncer) prepareTarget(rel string) error {
	dst := s.abs(rel)
	fi, err := os.Lstat(dst)
	if err == nil && fi.IsDir() {
		s.warn("%s: removed directory to place a file", rel)
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		s.forgetDir(rel)
	}
	return nil
}

// forgetDir は rel とその配下の「実ディレクトリ確認済み」の記録を消す。
func (s *syncer) forgetDir(rel string) {
	delete(s.dirOK, rel)
	prefix := rel + "/"
	for d := range s.dirOK {
		if strings.HasPrefix(d, prefix) {
			delete(s.dirOK, d)
		}
	}
}

// materializeFile はオブジェクトを一時ファイルに複製し、モードを付けてから原子的に置き換える。
func (s *syncer) materializeFile(rel string, e snapshot.Entry) (*indexEntry, error) {
	if !snapshot.ValidID(e.Hash) || !s.store.HasObject(e.Hash) {
		return nil, fmt.Errorf("%w: %s (%s)", ErrObjectMissing, rel, e.Hash)
	}
	dir := path.Dir(rel)
	if err := s.ensureDir(dir); err != nil {
		return nil, err
	}
	if err := s.prepareTarget(rel); err != nil {
		return nil, err
	}
	tmp := snapshot.TempName(s.abs(dir))
	if _, err := snapshot.CloneOrCopy(s.store.ObjectPath(e.Hash), tmp); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if err := os.Chmod(tmp, fs.FileMode(e.Mode.Perm())); err != nil {
		return nil, err
	}
	// 増分ツールが変更を見落とさないよう、mtime は実体化した時刻にする（git checkout と同じ）。
	now := time.Now()
	if err := os.Chtimes(tmp, now, now); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, s.abs(rel)); err != nil {
		return nil, err
	}
	ok = true
	fi, err := os.Lstat(s.abs(rel))
	if err != nil {
		return nil, err
	}
	return &indexEntry{St: snapshot.StatOf(fi), H: e.Hash}, nil
}

// materializeSymlink はシンボリックリンクを一時名で作ってから原子的に置き換える。
func (s *syncer) materializeSymlink(rel, target string) error {
	dir := path.Dir(rel)
	if err := s.ensureDir(dir); err != nil {
		return err
	}
	if err := s.prepareTarget(rel); err != nil {
		return err
	}
	tmp := snapshot.TempName(s.abs(dir))
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.abs(rel)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// removeEntry は前のスナップショットにあったパスを消す。親がシンボリックリンクなら辿らずに諦める。
func (s *syncer) removeEntry(rel string) (bool, error) {
	if !snapshot.RelPathOK(rel) {
		return false, nil
	}
	ok, err := s.parentsAreDirs(path.Dir(rel))
	if err != nil || !ok {
		return false, err
	}
	dst := s.abs(rel)
	fi, err := os.Lstat(dst)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if fi.IsDir() {
		// ファイルだった場所がディレクトリになっている（ジョブが作った等）。後の片付けに任せる。
		return false, nil
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// removeEmptyParents は削除したパスの親ディレクトリのうち空になったものを消す（Preserve は残す）。
func (s *syncer) removeEmptyParents(deleted []string, preserve []string) {
	seen := map[string]bool{}
	for _, p := range deleted {
		for d := path.Dir(p); d != "." && d != "/" && d != ""; d = path.Dir(d) {
			if seen[d] {
				break
			}
			seen[d] = true
			if snapshot.MatchAny(preserve, d) {
				break
			}
			if ok, _ := s.parentsAreDirs(d); !ok {
				break
			}
			if err := os.Remove(s.abs(d)); err != nil {
				break // 空でない（または既に無い）
			}
			delete(s.dirOK, d)
		}
	}
}

// cleanStale はマニフェストに無いファイルを規則に従って消す・残す。
func (s *syncer) cleanStale(ctx context.Context, m *snapshot.Manifest, opt SyncOptions, switched bool) error {
	manifestDirs := map[string]bool{}
	for p := range m.Entries {
		for d := path.Dir(p); d != "." && d != ""; d = path.Dir(d) {
			if manifestDirs[d] {
				break
			}
			manifestDirs[d] = true
		}
	}
	keptDirs := map[string]bool{}
	n := 0
	err := filepath.WalkDir(s.src, func(full string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if errors.Is(werr, fs.ErrNotExist) {
				return nil
			}
			return werr
		}
		if full == s.src {
			return nil
		}
		n++
		if n%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		rel := filepath.ToSlash(strings.TrimPrefix(full, s.src+string(filepath.Separator)))
		name := d.Name()
		isDir := d.IsDir()
		skipDir := func() error {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, snapshot.TempPrefix) {
			// 中断された同期の一時ファイル。
			_ = os.RemoveAll(full)
			return skipDir()
		}
		if _, ok := m.Entries[rel]; ok {
			return skipDir()
		}
		if isDir && manifestDirs[rel] {
			return nil
		}
		if isDir && name == "node_modules" {
			return filepath.SkipDir // node_modules はどのモードでも残す
		}
		if opt.Cold {
			if err := os.RemoveAll(full); err != nil {
				return err
			}
			s.res.StaleRemoved++
			return skipDir()
		}
		if snapshot.MatchAny(opt.Preserve, rel) {
			return skipDir()
		}
		if snapshot.MatchAny(opt.CleanOnSwitch, rel) {
			if !switched {
				// 同じスナップショットの再同期では増分ビルドの出力として残す。
				return skipDir()
			}
			if err := os.RemoveAll(full); err != nil {
				return err
			}
			s.res.StaleRemoved++
			return skipDir()
		}
		if !opt.KeepUnknown {
			// 未知の未追跡ファイル: 既定では消す（前回のジョブの生成物を残さない）。
			// ただしディレクトリの中に Preserve・CleanOnSwitch に当たるものがあり得るので、
			// ディレクトリは中へ進み、空になったら後で消す。
			if isDir {
				if dirMayHoldKept(rel, opt) {
					s.unknownDirs = append(s.unknownDirs, full)
					return nil
				}
			}
			if err := os.RemoveAll(full); err != nil {
				return err
			}
			s.res.StaleRemoved++
			return skipDir()
		}
		// KeepUnknown: 残して報告する。ディレクトリは中へ進み、
		// 中の CleanOnSwitch に一致するものは消す。報告は最上位のパスだけ。
		parent := path.Dir(rel)
		if !keptDirs[parent] {
			s.res.KeptCount++
			if len(s.res.Kept) < maxKept {
				if isDir {
					s.res.Kept = append(s.res.Kept, rel+"/")
				} else {
					s.res.Kept = append(s.res.Kept, rel)
				}
			}
		}
		if isDir {
			keptDirs[rel] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 中へ進んだ未知のディレクトリは、空になっていれば深い順に消す。
	for i := len(s.unknownDirs) - 1; i >= 0; i-- {
		if os.Remove(s.unknownDirs[i]) == nil {
			s.res.StaleRemoved++
		}
	}
	s.unknownDirs = nil
	if opt.Cold {
		return s.coldCleanupInNodeModules(opt.ColdCleanup)
	}
	return nil
}

// dirMayHoldKept は未知のディレクトリ rel の中に、Preserve か CleanOnSwitch に
// 当たるパス（または node_modules）があり得るかを返す。パターンが rel の下を
// 指し得ないなら、ディレクトリごと消してよい。
func dirMayHoldKept(rel string, opt SyncOptions) bool {
	for _, pats := range [][]string{opt.Preserve, opt.CleanOnSwitch} {
		for _, pat := range pats {
			// '/' を含まない・"**" で始まるパターンはどの深さにも当たり得る（prefix が空）。
			prefix := snapshot.LiteralPrefix(pat)
			if prefix == "" || prefix == rel || strings.HasPrefix(prefix, rel+"/") || strings.HasPrefix(rel, prefix+"/") {
				return true
			}
		}
	}
	return false
}

// coldCleanupInNodeModules は ColdCleanup のうち node_modules の中を指すパターンを適用する。
// node_modules 全体を走査しないよう、パターンの先頭の固定部分から下だけを見る。
func (s *syncer) coldCleanupInNodeModules(patterns []string) error {
	for _, pat := range patterns {
		prefix := snapshot.LiteralPrefix(pat)
		if prefix == "" || !hasSegment(prefix, "node_modules") || !snapshot.RelPathOK(prefix) {
			continue
		}
		if ok, err := s.parentsAreDirs(path.Dir(prefix)); err != nil || !ok {
			continue
		}
		root := s.abs(prefix)
		if _, err := os.Lstat(root); err != nil {
			continue
		}
		err := filepath.WalkDir(root, func(full string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			rel := filepath.ToSlash(strings.TrimPrefix(full, s.src+string(filepath.Separator)))
			if snapshot.Match(pat, rel) {
				if err := os.RemoveAll(full); err != nil {
					return err
				}
				s.res.StaleRemoved++
				if d.IsDir() {
					return filepath.SkipDir
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// unsafeLink はシンボリックリンクを実体化してはならない理由を返す（安全なら ""）。
// 参照先が絶対パスのもの、Sandbox の外に出るもの、途中に ".." を挟むもの（例: "a/../.."）は拒否する。
// 途中の ".." はリンクを経由すると字面と実際の解決先が食い違いうるため、先頭の ".." だけを許す。
func unsafeLink(rel, target string) string {
	if target == "" {
		return "empty symlink target"
	}
	if strings.HasPrefix(target, "/") || filepath.IsAbs(target) {
		return fmt.Sprintf("symlink target %q is absolute (not materialized)", target)
	}
	seenNormal := false
	for _, seg := range strings.Split(target, "/") {
		switch seg {
		case "", ".":
		case "..":
			if seenNormal {
				return fmt.Sprintf("symlink target %q has '..' after a directory name (not materialized)", target)
			}
		default:
			seenNormal = true
		}
	}
	joined := path.Clean(path.Join(path.Dir(rel), target))
	if joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
		return fmt.Sprintf("symlink target %q escapes the sandbox (not materialized)", target)
	}
	return ""
}

func hasSegment(p, seg string) bool {
	for _, s := range strings.Split(p, "/") {
		if s == seg {
			return true
		}
	}
	return false
}

func dirEmpty(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return true
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return len(names) == 0
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mergePending(a, b []string) []string {
	set := map[string]bool{}
	for _, p := range a {
		set[p] = true
	}
	for _, p := range b {
		set[p] = true
	}
	return sortedKeys(set)
}
