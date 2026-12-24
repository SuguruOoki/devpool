package shim

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrNoReal は本物の実行ファイルが PATH に見つからない（シム自身しか無い）ことを示す。
var ErrNoReal = errors.New("real executable not found on PATH (devpool shims excluded)")

// ResolveReal は PATH から name という実行ファイルを探し、devpool のシム自身を除いた最初のものを返す。
//
// 除外するもの:
//   - skipDirs に含まれるディレクトリ（devpool のシムのディレクトリ。シンボリックリンク越しでも同一判定する）
//   - self（実行中のシムの実体。通常は os.Executable()）と同じファイル（os.SameFile）。
//     ~/.local/bin/pnpm がシムへのシンボリックリンクに置き換えられていても、同じ実体なので除外される
//   - シンボリックリンクの解決先が skipDirs の中にあるもの
//   - 存在しない・循環したシンボリックリンク・ディレクトリ・実行権の無いもの
//
// PATH の探索だけで決めるため、次のような構成でも同じ規則で動く:
//   - ~/.local/bin/pnpm が 既存のラッパー（POSIX sh）へのシンボリックリンク → それを返す（ラッパーに連結する）
//   - mise のシム（~/.local/share/mise/shims/pnpm）、corepack、volta、asdf のシム → PATH 上の順序で最初のものを返す
//
// 注意: devpool のグローバル連携（pnpm-shim）で ~/.local/bin/pnpm 自体をシムに置き換えた場合、PATH の探索ではラッパーを
// 飛ばして mise のシムに行き着いてしまう。その場合は呼び出し側がマニフェストに記録した元のリンク先
// （integrate.RealPnpm）を優先して使うこと。
//
// 空の PATH 要素（カレントディレクトリを意味する）は安全のため探索しない。
func ResolveReal(name string, pathEnv string, skipDirs []string, self string) (string, error) {
	if name == "" || strings.ContainsRune(name, '/') {
		return "", fmt.Errorf("resolve %q: name must be a bare command name", name)
	}
	var selfInfo os.FileInfo
	if self != "" {
		if fi, err := os.Stat(self); err == nil {
			selfInfo = fi
		}
	}
	skips := newDirSet(skipDirs)
	var skipped []string
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		if skips.contains(dir) {
			skipped = append(skipped, dir+" (shim dir)")
			continue
		}
		cand := filepath.Join(dir, name)
		fi, err := os.Stat(cand) // シンボリックリンクをたどる（循環なら ELOOP で失敗する）
		if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}
		if selfInfo != nil && os.SameFile(fi, selfInfo) {
			skipped = append(skipped, cand+" (same file as shim)")
			continue
		}
		if linksInto(cand, skips) {
			skipped = append(skipped, cand+" (links into shim dir)")
			continue
		}
		return cand, nil
	}
	if len(skipped) > 0 {
		return "", fmt.Errorf("%s: %w; skipped: %s", name, ErrNoReal, strings.Join(skipped, ", "))
	}
	return "", fmt.Errorf("%s: %w: %w", name, ErrNoReal, exec.ErrNotFound)
}

// linksInto はシンボリックリンクの連鎖のどこかが skips のディレクトリを通るかを調べる。
// 最終的な実体だけでなく途中のリンク（例: ~/.local/bin/pnpm → shims/pnpm → devpool）も見る。
func linksInto(path string, skips dirSet) bool {
	cur := path
	for range 40 {
		target, err := os.Readlink(cur)
		if err != nil {
			return false // シンボリックリンクではない（連鎖の終わり）
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		if skips.contains(filepath.Dir(target)) {
			return true
		}
		cur = target
	}
	return false
}

// StripPath は PATH からシムのディレクトリを取り除く。
//
// 素通しで本物の pnpm（既存のラッパー）を起動するときは、子プロセスの PATH をこれで作り直すこと。
// ラッパーは PATH から ~/.local/bin だけを除いて `command -v pnpm` で本物を探すため、シムのディレクトリが
// PATH に残っているとシムを再び見つけ、シム → ラッパー → シムの循環になる。
func StripPath(pathEnv string, skipDirs []string) string {
	skips := newDirSet(skipDirs)
	var out []string
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir != "" && skips.contains(dir) {
			continue
		}
		out = append(out, dir)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// dirSet はディレクトリの同一判定（文字列の一致とファイルの同一性）を行う集合。
type dirSet struct {
	names map[string]bool
	infos []os.FileInfo
}

func newDirSet(dirs []string) dirSet {
	s := dirSet{names: map[string]bool{}}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		s.names[filepath.Clean(d)] = true
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			s.infos = append(s.infos, fi)
		}
	}
	return s
}

func (s dirSet) contains(dir string) bool {
	if s.names[filepath.Clean(dir)] {
		return true
	}
	if len(s.infos) == 0 {
		return false
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for _, x := range s.infos {
		if os.SameFile(fi, x) {
			return true
		}
	}
	return false
}
