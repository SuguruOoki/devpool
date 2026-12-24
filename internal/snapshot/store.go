// Package snapshot は依頼時点の Worktree の内容を凍結し、内容アドレスで保存する。
//
// 取り込む内容は HEAD + staged + unstaged + 未追跡で無視されていないファイル
// （削除・名前の変更・実行ビット・シンボリックリンクを含む）。
// 依頼元の Worktree と .git ディレクトリには決して書き込まない:
//   - git は ls-files / rev-parse などの読み取りコマンドだけを GIT_OPTIONAL_LOCKS=0 で実行する。
//   - ファイルはまず clonefile(2) でストア内に複製し、複製の方をハッシュする。
//     エージェントがハッシュ中にファイルを書き換えても、保存される内容は複製時点のもので一貫する。
//   - 取り込み後に全ファイルを lstat し直し、ファイル一覧も取り直して、途中で変わっていれば最初からやり直す。
//
// ストアの構成（Root = paths.Snapshots）:
//
//	Root/objects/ab/cdef...        内容の sha256 を名前にしたオブジェクト（読み取り専用 0444）
//	Root/manifests/<id>.json       マニフェスト
//	Root/statcache/<sha256(root)>.json  Worktree ごとの stat キャッシュ
//	Root/tmp/                      複製途中の一時ファイル
//	Root/.lock                     GC との排他（取り込み・同期は共有ロック、GC は排他ロック）
package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// ErrUnstable は再試行しても取り込み中に Worktree が変わり続けたことを表す。
var ErrUnstable = errors.New("snapshot: worktree is being modified")

// ErrTooLarge はファイルが上限を超えたことを表す。
var ErrTooLarge = errors.New("snapshot: file too large")

// ErrNotFound はマニフェストが無いことを表す。
var ErrNotFound = errors.New("snapshot: manifest not found")

// errUnstable は 1 回の取り込みの中で変化を検出したこと（再試行する）。
var errUnstable = errors.New("changed during capture")

const (
	// DefaultMaxRetries は Options.MaxRetries が 0 のときの再試行回数。
	DefaultMaxRetries = 3
	// DefaultMaxFileBytes は Options.MaxFileBytes が 0 のときの上限（50MB）。
	DefaultMaxFileBytes = 50 << 20
	// maxListed は Excluded・Skipped に載せる件数の上限。
	maxListed = 1000
)

// racyWindow は stat キャッシュに載せる条件。mtime・ctime が取り込み開始時刻より
// この時間以上前のファイルだけを載せる（同じ時刻のうちに書き換えられた場合の見落としを防ぐ）。
var racyWindow = time.Second

// Store は内容アドレスのスナップショット置き場。
type Store struct {
	Root string
}

// NewStore は paths.Snapshots を使うストアを返す。
func NewStore(p paths.Paths) *Store { return &Store{Root: p.Snapshots} }

// Options は取り込みの設定。
type Options struct {
	// ExcludeUntracked は未追跡ファイルだけに適用する除外パターン（.env, *.pem などの秘密情報）。
	// 追跡済み（コミットに含まれる）ファイルはこれに一致しても取り込む。
	ExcludeUntracked []string
	// ExcludeAlways はすべてのファイルに適用する除外パターン（.git, node_modules など）。
	ExcludeAlways []string
	// Exclude はプロジェクト固有の追加の除外パターン（すべてのファイルに適用）。
	Exclude []string
	// MaxRetries は変化を検出したときの再試行回数。0 なら DefaultMaxRetries、負なら再試行しない。
	MaxRetries int
	// MaxFileBytes は 1 ファイルの上限。超えたら取り込みを拒否する。0 なら DefaultMaxFileBytes、負なら無制限。
	MaxFileBytes int64
	// Concurrency は複製・ハッシュの並列数。0 なら min(4, CPU 数)。
	Concurrency int
}

// OptionsFromConfig は全体設定とプロジェクトの追加除外から Options を作る。
func OptionsFromConfig(sc config.SnapshotConfig, projectExclude []string) Options {
	o := Options{
		ExcludeUntracked: append([]string(nil), sc.ExcludeUntracked...),
		ExcludeAlways:    append([]string(nil), sc.ExcludeAlways...),
		Exclude:          append([]string(nil), projectExclude...),
		MaxRetries:       sc.MaxRetries,
	}
	if sc.MaxFileMB > 0 {
		o.MaxFileBytes = sc.MaxFileMB << 20
	}
	return o
}

func (o Options) retries() int {
	switch {
	case o.MaxRetries < 0:
		return 0
	case o.MaxRetries == 0:
		return DefaultMaxRetries
	}
	return o.MaxRetries
}

func (o Options) maxFileBytes() int64 {
	switch {
	case o.MaxFileBytes < 0:
		return -1
	case o.MaxFileBytes == 0:
		return DefaultMaxFileBytes
	}
	return o.MaxFileBytes
}

func (o Options) concurrency() int {
	if o.Concurrency > 0 {
		return o.Concurrency
	}
	n := runtime.NumCPU()
	if n > 4 {
		n = 4
	}
	if n < 1 {
		n = 1
	}
	return n
}

func (s *Store) objectsDir() string   { return filepath.Join(s.Root, "objects") }
func (s *Store) manifestsDir() string { return filepath.Join(s.Root, "manifests") }
func (s *Store) statcacheDir() string { return filepath.Join(s.Root, "statcache") }
func (s *Store) tmpDir() string       { return filepath.Join(s.Root, "tmp") }
func (s *Store) lockPath() string     { return filepath.Join(s.Root, ".lock") }

var hexRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidID は ID（またはハッシュ）が 64 桁の 16 進か。
func ValidID(id string) bool { return hexRE.MatchString(id) }

// ObjectPath はハッシュに対応するオブジェクトのパス。
func (s *Store) ObjectPath(hash string) string {
	return filepath.Join(s.objectsDir(), hash[:2], hash[2:])
}

// HasObject はオブジェクトがあるか。
func (s *Store) HasObject(hash string) bool {
	if !ValidID(hash) {
		return false
	}
	fi, err := os.Lstat(s.ObjectPath(hash))
	return err == nil && fi.Mode().IsRegular()
}

func (s *Store) ensureDirs() error {
	if s.Root == "" {
		return errors.New("snapshot: store root is empty")
	}
	for _, d := range []string{s.objectsDir(), s.manifestsDir(), s.statcacheDir(), s.tmpDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// ReadLock は GC と排他するための共有ロックを取る（オブジェクトを読む間に保持する）。
func (s *Store) ReadLock() (func(), error) {
	if err := s.ensureDirs(); err != nil {
		return nil, err
	}
	return flock(s.lockPath(), true, true)
}

// listEntry は ls-files の 1 行。
type listEntry struct {
	Path    string
	Tracked bool
	Gitlink bool
}

// listFiles は追跡済み（index）と未追跡で無視されていないファイルを列挙する。
// sig は一覧の同一性の比較に使う値。
func listFiles(ctx context.Context, root string) ([]listEntry, string, error) {
	staged, err := worktree.Output(ctx, root, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, "", err
	}
	others, err := worktree.Output(ctx, root, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, "", err
	}
	h := sha256.New()
	h.Write(staged)
	h.Write([]byte{0, 0})
	h.Write(others)
	sig := hex.EncodeToString(h.Sum(nil))

	seen := map[string]bool{}
	var out []listEntry
	for _, rec := range bytes.Split(staged, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// "<mode> <object> <stage>\t<path>"
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			return nil, "", fmt.Errorf("snapshot: unexpected ls-files --stage record %q", rec)
		}
		meta, p := string(rec[:tab]), string(rec[tab+1:])
		if seen[p] {
			continue // 競合中のファイルは stage ごとに複数行出る
		}
		seen[p] = true
		out = append(out, listEntry{Path: p, Tracked: true, Gitlink: strings.HasPrefix(meta, "160000 ")})
	}
	for _, rec := range bytes.Split(others, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		p := string(rec)
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, listEntry{Path: p})
	}
	return out, sig, nil
}

// validRelPath は ls-files のパスとして安全か（絶対パス・".."・空要素を含まない）。
func validRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\x00") {
		return false
	}
	for _, s := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
		if s == "" || s == "." || s == ".." {
			return false
		}
	}
	return true
}

// dirChecker は Worktree 内の相対ディレクトリが（シンボリックリンクでない）実ディレクトリかを
// 調べ、結果を覚えておく。1 回の取り込み・検証の中だけで使う（goroutine 間で共有しない）。
type dirChecker struct {
	root string
	ok   map[string]bool
}

func newDirChecker(root string) *dirChecker {
	return &dirChecker{root: root, ok: map[string]bool{}}
}

// parentOK は rel の親ディレクトリまでの各要素がすべて実ディレクトリか。
func (c *dirChecker) parentOK(rel string) bool { return c.dirOK(path.Dir(rel)) }

func (c *dirChecker) dirOK(d string) bool {
	if d == "." || d == "" || d == "/" {
		return true
	}
	if v, ok := c.ok[d]; ok {
		return v
	}
	v := c.dirOK(path.Dir(d))
	if v {
		fi, err := os.Lstat(filepath.Join(c.root, filepath.FromSlash(d)))
		v = err == nil && fi.IsDir()
	}
	c.ok[d] = v
	return v
}

// preKind は取り込み時に観測したパスの状態。
type preKind uint8

const (
	preMissing preKind = iota
	preDir
	preFile // 通常ファイル・シンボリックリンク
)

type preState struct {
	Kind preKind
	Stat FileStat
}

// attempt は 1 回の取り込みの結果。
type attempt struct {
	entries  map[string]Entry
	pre      map[string]preState
	sig      string
	skipped  []string
	excluded []string
	warnings []string
	hashed   int
	reused   int
}

// statCache は Worktree ごとの stat → ハッシュの対応。
type statCache struct {
	Root    string                    `json:"root"`
	Entries map[string]statCacheEntry `json:"entries"`
}

type statCacheEntry struct {
	Stat FileStat `json:"st"`
	Hash string   `json:"h"`
}

func (s *Store) statCachePath(root string) string {
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(s.statcacheDir(), hex.EncodeToString(sum[:])+".json")
}

func (s *Store) loadStatCache(root string) *statCache {
	c := &statCache{Root: root, Entries: map[string]statCacheEntry{}}
	b, err := os.ReadFile(s.statCachePath(root))
	if err != nil {
		return c
	}
	var loaded statCache
	if json.Unmarshal(b, &loaded) != nil || loaded.Root != root || loaded.Entries == nil {
		return c
	}
	return &loaded
}

// Capture は root を含む Worktree の現在の内容を取り込み、マニフェストを保存して返す。
// 取り込み中に内容が変わり続けた場合は ErrUnstable を返す。
func (s *Store) Capture(ctx context.Context, root string, opt Options) (*Manifest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	info, err := worktree.DetectContext(ctx, root)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{info.Root, info.CommonDir, info.GitDir} {
		if s.Root != "" && d != "" && PathWithin(s.Root, d) {
			// ストアに書き込むと依頼元の Worktree や .git に書き込むことになる（設定の誤りなど）。
			return nil, fmt.Errorf("snapshot: store %q is inside %s; refusing to write into the source worktree or its git directory", s.Root, d)
		}
	}
	if err := s.ensureDirs(); err != nil {
		return nil, err
	}
	unlock, err := flock(s.lockPath(), true, true)
	if err != nil {
		return nil, err
	}
	defer unlock()

	cache := s.loadStatCache(info.Root)
	retries := opt.retries()
	var reason string
	for n := 0; n <= retries; n++ {
		if n > 0 {
			// 書き込みが落ち着くのを少し待つ。
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(n) * 100 * time.Millisecond):
			}
		}
		start := time.Now()
		at, err := s.captureOnce(ctx, info.Root, opt, cache)
		if err != nil {
			if errors.Is(err, errUnstable) {
				reason = err.Error()
				continue
			}
			return nil, err
		}
		if r, ok := verifyStable(ctx, info.Root, at); !ok {
			reason = r
			continue
		}
		m := &Manifest{
			Root:        info.Root,
			Head:        info.Head,
			Branch:      info.Branch,
			CreatedAt:   time.Now().UTC(),
			Entries:     at.entries,
			Skipped:     at.skipped,
			Excluded:    at.excluded,
			Warnings:    at.warnings,
			Attempts:    n + 1,
			HashedFiles: at.hashed,
			ReusedFiles: at.reused,
		}
		for _, e := range m.Entries {
			m.TotalBytes += e.Size
		}
		m.ID = ComputeID(m.Entries)
		s.saveStatCache(info.Root, at, start)
		if err := WriteJSONAtomic(filepath.Join(s.manifestsDir(), m.ID+".json"), m, 0o600); err != nil {
			return nil, err
		}
		return m, nil
	}
	return nil, fmt.Errorf("%w: %s (%d attempts)", ErrUnstable, reason, retries+1)
}

// saveStatCache は検証に通った取り込みの stat を保存する（失敗しても取り込み自体は成功とする）。
func (s *Store) saveStatCache(root string, at *attempt, start time.Time) {
	limit := start.Add(-racyWindow).UnixNano()
	c := statCache{Root: root, Entries: make(map[string]statCacheEntry, len(at.entries))}
	for p, e := range at.entries {
		if e.Mode.IsSymlink() {
			continue
		}
		st := at.pre[p].Stat
		if st.MtimeNs >= limit || st.CtimeNs >= limit {
			continue
		}
		c.Entries[p] = statCacheEntry{Stat: st, Hash: e.Hash}
	}
	_ = WriteJSONAtomic(s.statCachePath(root), c, 0o600)
}

// hashJob は複製してハッシュするファイル。
type hashJob struct {
	rel  string
	mode Mode
}

// captureOnce は 1 回分の取り込みを行う。
func (s *Store) captureOnce(ctx context.Context, root string, opt Options, cache *statCache) (*attempt, error) {
	list, sig, err := listFiles(ctx, root)
	if err != nil {
		return nil, err
	}
	at := &attempt{
		entries: make(map[string]Entry, len(list)),
		pre:     make(map[string]preState, len(list)),
		sig:     sig,
	}
	limit := opt.maxFileBytes()
	dirs := newDirChecker(root)
	var jobs []hashJob
	for i, le := range list {
		if i%256 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		p := le.Path
		if strings.HasSuffix(p, "/") {
			// 未追跡の入れ子のリポジトリは ls-files --others で "dir/" として出る。
			at.skip(p, "nested git repository is not supported")
			continue
		}
		if !validRelPath(p) {
			at.skip(p, "unsafe path")
			continue
		}
		if le.Gitlink {
			at.skip(p, "submodule (gitlink) is not supported")
			continue
		}
		if MatchAny(opt.ExcludeAlways, p) || MatchAny(opt.Exclude, p) || (!le.Tracked && MatchAny(opt.ExcludeUntracked, p)) {
			if len(at.excluded) < maxListed {
				at.excluded = append(at.excluded, p)
			}
			continue
		}
		if !dirs.parentOK(p) {
			// 親ディレクトリがシンボリックリンクやファイルに置き換えられている。Lstat も clonefile も
			// 途中の要素のリンクは辿ってしまい、Worktree の外のファイルを取り込むおそれがあるので読まない
			// （git も同じパスを削除として扱う）。リンク自体は --others に出るので別のエントリになる。
			at.pre[p] = preState{Kind: preMissing}
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(p))
		fi, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				// index にあるがディスクに無い = 未 stage の削除。
				at.pre[p] = preState{Kind: preMissing}
				continue
			}
			return nil, err
		}
		st := StatOf(fi)
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil, fmt.Errorf("%w: %s disappeared", errUnstable, p)
				}
				return nil, err
			}
			at.pre[p] = preState{Kind: preFile, Stat: st}
			at.entries[p] = Entry{Hash: HashString(target), Mode: ModeSymlink, Size: int64(len(target)), LinkTarget: target}
		case fi.Mode().IsRegular():
			if limit >= 0 && fi.Size() > limit {
				return nil, fmt.Errorf("%w: %s is %d bytes (limit %d); exclude it or raise snapshot.max_file_mb", ErrTooLarge, p, fi.Size(), limit)
			}
			mode := ModeRegular
			if fi.Mode().Perm()&0o100 != 0 {
				mode = ModeExecutable
			}
			at.pre[p] = preState{Kind: preFile, Stat: st}
			if ce, ok := cache.Entries[p]; ok && ce.Stat == st && s.HasObject(ce.Hash) {
				at.entries[p] = Entry{Hash: ce.Hash, Mode: mode, Size: st.Size}
				at.reused++
				continue
			}
			jobs = append(jobs, hashJob{rel: p, mode: mode})
		case fi.IsDir():
			// 追跡済みのパスがディレクトリに置き換わった場合など。中身は --others で列挙される。
			at.pre[p] = preState{Kind: preDir}
		default:
			at.pre[p] = preState{Kind: preFile, Stat: st}
			at.skip(p, "special file (socket/fifo/device) is not supported")
		}
	}
	if err := s.runHashJobs(ctx, root, jobs, at, opt.concurrency()); err != nil {
		return nil, err
	}
	at.hashed = len(jobs)
	sort.Strings(at.skipped)
	sort.Strings(at.excluded)
	return at, nil
}

func (at *attempt) skip(p, why string) {
	if len(at.skipped) < maxListed {
		at.skipped = append(at.skipped, p)
	}
	at.warnings = append(at.warnings, fmt.Sprintf("%s: %s", p, why))
}

// runHashJobs は複製 → ハッシュ → オブジェクトへの移動を並列に行う。
func (s *Store) runHashJobs(ctx context.Context, root string, jobs []hashJob, at *attempt, workers int) error {
	if len(jobs) == 0 {
		return nil
	}
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
		ch       = make(chan hashJob)
	)
	setErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstErr != nil
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				if failed() {
					continue
				}
				hash, size, err := s.storeFile(filepath.Join(root, filepath.FromSlash(j.rel)))
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotRegular) {
						err = fmt.Errorf("%w: %s changed while copying", errUnstable, j.rel)
					}
					setErr(err)
					continue
				}
				mu.Lock()
				at.entries[j.rel] = Entry{Hash: hash, Mode: j.mode, Size: size}
				mu.Unlock()
			}
		}()
	}
	for _, j := range jobs {
		if ctx.Err() != nil {
			setErr(ctx.Err())
			break
		}
		if failed() {
			break
		}
		ch <- j
	}
	close(ch)
	wg.Wait()
	return firstErr
}

// storeFile は src をストアの一時ファイルに複製し、複製をハッシュしてオブジェクトとして保存する。
// 元のファイルは読むだけで、開いたまま待つこともない。
func (s *Store) storeFile(src string) (string, int64, error) {
	tmp := TempName(s.tmpDir())
	if _, err := CloneOrCopy(src, tmp); err != nil {
		return "", 0, err
	}
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmp)
		}
	}()
	hash, size, err := HashFile(tmp)
	if err != nil {
		return "", 0, err
	}
	obj := s.ObjectPath(hash)
	if fi, err := os.Lstat(obj); err == nil && fi.Mode().IsRegular() {
		return hash, size, nil // 既にある（一時ファイルは捨てる）
	}
	if err := os.Chmod(tmp, 0o444); err != nil {
		return "", 0, err
	}
	now := time.Now()
	_ = os.Chtimes(tmp, now, now) // GC の経過時間の判定用（複製は元の mtime を引き継ぐため）
	if err := os.MkdirAll(filepath.Dir(obj), 0o700); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp, obj); err != nil {
		return "", 0, err
	}
	keep = true
	return hash, size, nil
}

// verifyStable は取り込み後に一覧と stat を取り直し、変化が無いか確かめる。
func verifyStable(ctx context.Context, root string, at *attempt) (string, bool) {
	_, sig, err := listFiles(ctx, root)
	if err != nil {
		return "re-listing failed: " + err.Error(), false
	}
	if sig != at.sig {
		return "file list changed during capture", false
	}
	dirs := newDirChecker(root)
	for p, ps := range at.pre {
		var fi os.FileInfo
		var err error
		if dirs.parentOK(p) {
			fi, err = os.Lstat(filepath.Join(root, filepath.FromSlash(p)))
		} else {
			// 取り込み時と同じく、親が実ディレクトリでなければ「無い」とみなす。
			err = fs.ErrNotExist
		}
		switch {
		case err != nil:
			if ps.Kind != preMissing {
				return p + " disappeared during capture", false
			}
		case ps.Kind == preMissing:
			return p + " appeared during capture", false
		case ps.Kind == preDir:
			if !fi.IsDir() {
				return p + " changed type during capture", false
			}
		default:
			if StatOf(fi) != ps.Stat {
				return p + " was modified during capture", false
			}
		}
	}
	return "", true
}

// Load は ID のマニフェストを読む。内容から計算した ID が一致しなければエラー。
func (s *Store) Load(id string) (*Manifest, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("snapshot: invalid manifest id %q", id)
	}
	b, err := os.ReadFile(filepath.Join(s.manifestsDir(), id+".json"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("snapshot: manifest %s: %w", id, err)
	}
	if m.Entries == nil {
		m.Entries = map[string]Entry{}
	}
	if m.ID != id || ComputeID(m.Entries) != id {
		return nil, fmt.Errorf("snapshot: manifest %s is corrupted (id mismatch)", id)
	}
	return &m, nil
}

// List は保存されているマニフェストの ID を返す。
func (s *Store) List() ([]string, error) {
	ents, err := os.ReadDir(s.manifestsDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, e := range ents {
		id := strings.TrimSuffix(e.Name(), ".json")
		if strings.HasSuffix(e.Name(), ".json") && ValidID(id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// GCOption は GC の動作を変える。
type GCOption func(*gcConfig)

type gcConfig struct {
	dryRun bool
	now    time.Time
}

// DryRun は削除せずに、削除されるはずの数と容量だけを数える。
func DryRun() GCOption { return func(c *gcConfig) { c.dryRun = true } }

// gcNow は経過時間の判定に使う現在時刻を差し替える（テスト用）。
func gcNow(t time.Time) GCOption { return func(c *gcConfig) { c.now = t } }

// GC は不要なマニフェストとオブジェクトを消す。
//   - keep に含まれる ID のマニフェストは常に残す。
//   - それ以外のマニフェストは、最後に保存されてから olderThan 以上経っていれば消す。
//   - 残ったマニフェストのどれからも参照されず、作成から olderThan 以上経ったオブジェクトを消す。
//   - 一時ファイルと古い stat キャッシュも消す。
//
// 取り込み・同期が共有ロックを持っている間は ErrBusy を返す。
func (s *Store) GC(keep map[string]bool, olderThan time.Duration, opts ...GCOption) (removedObjects int, freedBytes int64, err error) {
	cfg := gcConfig{now: time.Now()}
	for _, o := range opts {
		o(&cfg)
	}
	if err := s.ensureDirs(); err != nil {
		return 0, 0, err
	}
	unlock, err := flock(s.lockPath(), false, false)
	if err != nil {
		return 0, 0, err
	}
	defer unlock()
	cutoff := cfg.now.Add(-olderThan)

	// 1. マニフェスト
	referenced := map[string]bool{}
	ents, err := os.ReadDir(s.manifestsDir())
	if err != nil {
		return 0, 0, err
	}
	for _, e := range ents {
		name := e.Name()
		id := strings.TrimSuffix(name, ".json")
		full := filepath.Join(s.manifestsDir(), name)
		fi, err := e.Info()
		if err != nil {
			continue
		}
		old := fi.ModTime().Before(cutoff)
		if !strings.HasSuffix(name, ".json") || !ValidID(id) {
			if strings.HasPrefix(name, TempPrefix) && old && !cfg.dryRun {
				os.Remove(full)
			}
			continue
		}
		if !keep[id] && old {
			if !cfg.dryRun {
				if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return removedObjects, freedBytes, err
				}
			}
			continue
		}
		m, err := s.Load(id)
		if err != nil {
			if keep[id] {
				// 残すべきマニフェストが読めない場合は、参照が分からないのでオブジェクトを消さない。
				return removedObjects, freedBytes, fmt.Errorf("snapshot: gc aborted: %w", err)
			}
			continue
		}
		for _, en := range m.Entries {
			if !en.Mode.IsSymlink() {
				referenced[en.Hash] = true
			}
		}
	}

	// 2. オブジェクト
	err = filepath.WalkDir(s.objectsDir(), func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if errors.Is(werr, fs.ErrNotExist) {
				return nil
			}
			return werr
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(s.objectsDir(), p)
		hash := strings.ReplaceAll(filepath.ToSlash(rel), "/", "")
		if ValidID(hash) && referenced[hash] {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if !fi.ModTime().Before(cutoff) {
			return nil
		}
		if !cfg.dryRun {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		removedObjects++
		freedBytes += fi.Size()
		return nil
	})
	if err != nil {
		return removedObjects, freedBytes, err
	}
	if !cfg.dryRun {
		// 空になった振り分けディレクトリを消す（中身があれば Remove は失敗するだけ）。
		if subs, err := os.ReadDir(s.objectsDir()); err == nil {
			for _, d := range subs {
				if d.IsDir() {
					_ = os.Remove(filepath.Join(s.objectsDir(), d.Name()))
				}
			}
		}
	}

	// 3. 一時ファイル（排他ロック中なので、残っているものは中断の名残り）と古い stat キャッシュ
	if tmps, err := os.ReadDir(s.tmpDir()); err == nil {
		for _, d := range tmps {
			if fi, err := d.Info(); err == nil {
				if !cfg.dryRun {
					os.Remove(filepath.Join(s.tmpDir(), d.Name()))
				}
				freedBytes += fi.Size()
			}
		}
	}
	if scs, err := os.ReadDir(s.statcacheDir()); err == nil {
		for _, d := range scs {
			if fi, err := d.Info(); err == nil && fi.ModTime().Before(cutoff) && !cfg.dryRun {
				os.Remove(filepath.Join(s.statcacheDir(), d.Name()))
			}
		}
	}
	return removedObjects, freedBytes, nil
}

// RelPathOK は sandbox などがマニフェストのパスを実体化してよいか判定するために使う。
func RelPathOK(p string) bool { return validRelPath(p) && path.Clean(p) == p }
