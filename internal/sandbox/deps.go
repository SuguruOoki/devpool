package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/cachekey"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/snapshot"
)

// Runner はプロセスを実際に起動するもの。daemon が実装し、所有権の記録やメモリの計上を行う。
type Runner interface {
	Run(ctx context.Context, dir string, argv []string, env []string) (exitCode int, err error)
}

// RunnerFunc は関数を Runner として使うための型。
type RunnerFunc func(ctx context.Context, dir string, argv []string, env []string) (int, error)

// Run は f を呼ぶ。
func (f RunnerFunc) Run(ctx context.Context, dir string, argv []string, env []string) (int, error) {
	return f(ctx, dir, argv, env)
}

// DepsFingerprint は srcDir の中で patterns に一致するファイルの内容と extra（node・pnpm の
// バージョンなど）から依存関係の指紋を作る。node_modules と .git の中は見ない。
// 一致したファイルの相対パス（ソート済み）も返す。
// 同じ内容なら FingerprintManifest と同じ値になる。
func DepsFingerprint(srcDir string, patterns []string, extra map[string]string) (string, []string, error) {
	var parts []cachekey.Part
	var files []string
	err := filepath.WalkDir(srcDir, func(full string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if full == srcDir {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == "node_modules" || name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, snapshot.TempPrefix) {
			return nil
		}
		rel, err := filepath.Rel(srcDir, full)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !snapshot.MatchAny(patterns, rel) {
			return nil
		}
		var h string
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return err
			}
			h = snapshot.HashString(target)
		case d.Type().IsRegular():
			h, _, err = snapshot.HashFile(full)
			if err != nil {
				return err
			}
		default:
			return nil
		}
		parts = append(parts, cachekey.Part{Name: "file:" + rel, Value: h})
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	for k, v := range extra {
		parts = append(parts, cachekey.Part{Name: "extra:" + k, Value: v})
	}
	sort.Strings(files)
	return cachekey.Key(parts...), files, nil
}

// FingerprintManifest は DepsFingerprint と同じ指紋をマニフェストから計算する（ディスクを読まない）。
func FingerprintManifest(m *snapshot.Manifest, patterns []string, extra map[string]string) (string, []string) {
	var parts []cachekey.Part
	var files []string
	for p, e := range m.Entries {
		if hasSegment(path.Dir(p), "node_modules") || hasSegment(path.Dir(p), ".git") {
			continue
		}
		if !snapshot.MatchAny(patterns, p) {
			continue
		}
		parts = append(parts, cachekey.Part{Name: "file:" + p, Value: e.Hash})
		files = append(files, p)
	}
	for k, v := range extra {
		parts = append(parts, cachekey.Part{Name: "extra:" + k, Value: v})
	}
	sort.Strings(files)
	return cachekey.Key(parts...), files
}

// NeedsPrepare は依存関係の準備（When=deps のステップ）が必要か。
// 一度も準備に成功していないか、最後に成功したときの指紋と fp が異なれば true。
func (sb *Sandbox) NeedsPrepare(fp string) bool {
	return sb.state.PreparedAt.IsZero() || sb.state.DepsFingerprint != fp
}

// SetDepsFingerprint は次の Prepare で使う指紋を設定する
// （SyncOptions.DepsFiles を使わず、DepsFingerprint で計算した場合に呼ぶ）。
func (sb *Sandbox) SetDepsFingerprint(fp string) error {
	unlock, err := sb.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := sb.loadState(); err != nil {
		return err
	}
	sb.state.PendingFingerprint = fp
	return sb.saveState()
}

// PlanPrepare は Prepare で実行されるステップを返す（実行はしない）。
//   - When="deps"（空も同じ）: 依存関係の指紋が変わったとき、または一度も準備に成功していないとき
//   - When="always": 毎回
//   - When="schema": 前回の準備成功以降の変更に Inputs に一致するパスがあるとき。
//     依存関係を入れ直したとき（生成物が消えうる）と、変更が不明なとき（初回・全件検証）も実行する。
//     Inputs が空なら、何らかの変更があれば実行する。
func (sb *Sandbox) PlanPrepare(steps []config.PrepareStep) ([]config.PrepareStep, error) {
	st := sb.state
	depsChanged := sb.NeedsPrepare(st.PendingFingerprint)
	var out []config.PrepareStep
	for _, step := range steps {
		if len(step.Command) == 0 {
			return nil, fmt.Errorf("sandbox: prepare step %q has no command", step.Name)
		}
		switch step.When {
		case "", "deps":
			if depsChanged {
				out = append(out, step)
			}
		case "always":
			out = append(out, step)
		case "schema":
			run := depsChanged || st.PendingAll
			if !run {
				if len(step.Inputs) == 0 {
					run = len(st.PendingChanged) > 0
				} else {
					for _, p := range st.PendingChanged {
						if snapshot.MatchAny(step.Inputs, p) {
							run = true
							break
						}
					}
				}
			}
			if run {
				out = append(out, step)
			}
		default:
			return nil, fmt.Errorf("sandbox: prepare step %q: unknown when %q (deps/always/schema)", step.Name, step.When)
		}
	}
	return out, nil
}

// Prepare は必要な準備ステップを順に Runner で実行する。
// すべて成功したときだけ指紋と準備時刻を記録し、変更パスの記録を消す。
// 失敗した場合は何も記録しないので、次の Prepare で再び実行される。
func (sb *Sandbox) Prepare(ctx context.Context, steps []config.PrepareStep, env []string, runner Runner) error {
	if runner == nil {
		return errors.New("sandbox: nil runner")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := sb.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := sb.loadState(); err != nil {
		return err
	}
	if sb.state.Syncing {
		return errors.New("sandbox: previous sync did not complete; sync again before prepare")
	}
	plan, err := sb.PlanPrepare(steps)
	if err != nil {
		return err
	}
	src := sb.SrcDir()
	for _, step := range plan {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := src
		if step.Dir != "" && step.Dir != "." {
			rel := path.Clean(filepath.ToSlash(step.Dir))
			if !snapshot.RelPathOK(rel) {
				return fmt.Errorf("sandbox: prepare step %q: dir %q must be relative and inside the sandbox", step.Name, step.Dir)
			}
			dir = filepath.Join(src, filepath.FromSlash(rel))
			// 先行ステップが作ったリンクも含め、実行直前に実パスを確認する。
			if !snapshot.PathWithin(dir, src) {
				return fmt.Errorf("sandbox: prepare step %q: dir %q resolves outside sandbox", step.Name, step.Dir)
			}
		}
		code, err := runner.Run(ctx, dir, step.Command, env)
		if err != nil {
			return fmt.Errorf("sandbox: prepare step %q: %w", stepName(step), err)
		}
		if code != 0 {
			return fmt.Errorf("sandbox: prepare step %q failed with exit code %d", stepName(step), code)
		}
	}
	sb.state.DepsFingerprint = sb.state.PendingFingerprint
	sb.state.PreparedAt = time.Now().UTC()
	sb.state.PendingChanged = nil
	sb.state.PendingAll = false
	return sb.saveState()
}

func stepName(s config.PrepareStep) string {
	if s.Name != "" {
		return s.Name
	}
	return strings.Join(s.Command, " ")
}
