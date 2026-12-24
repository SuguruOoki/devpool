package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"time"
)

// Mode はエントリの種別（git の mode と同じ表記）。
type Mode string

const (
	ModeRegular    Mode = "100644" // 通常ファイル
	ModeExecutable Mode = "100755" // 実行可能ファイル（所有者の実行ビットが立っている）
	ModeSymlink    Mode = "120000" // シンボリックリンク
)

// Perm は実体化するときのパーミッション。
func (m Mode) Perm() uint32 {
	if m == ModeExecutable {
		return 0o755
	}
	return 0o644
}

// IsSymlink はシンボリックリンクか。
func (m Mode) IsSymlink() bool { return m == ModeSymlink }

// Entry はスナップショット内の 1 ファイル。ディレクトリは暗黙（ファイルのパスから決まる）。
type Entry struct {
	// Hash は内容の sha256。シンボリックリンクでは参照先の文字列の sha256。
	Hash string `json:"hash"`
	Mode Mode   `json:"mode"`
	Size int64  `json:"size"`
	// LinkTarget はシンボリックリンクの参照先（os.Readlink の値そのまま）。
	LinkTarget string `json:"link_target,omitempty"`
}

// Manifest はある時点の Worktree の内容（HEAD + staged + unstaged + 未追跡で無視されていないもの）。
// ID は Entries だけから決まる（Worktree のパスや時刻には依存しない）。
type Manifest struct {
	ID        string           `json:"id"`
	Root      string           `json:"root"`
	Head      string           `json:"head"`
	Branch    string           `json:"branch"`
	CreatedAt time.Time        `json:"created_at"`
	Entries   map[string]Entry `json:"entries"`
	// Skipped は対応していないため取り込まなかったパス（サブモジュール、特殊ファイルなど）。
	Skipped []string `json:"skipped,omitempty"`
	// Excluded は除外パターンに一致したため取り込まなかったパス。
	Excluded []string `json:"excluded,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// 以下は観測値（ID には含めない）。
	Attempts    int   `json:"attempts"`
	HashedFiles int   `json:"hashed_files"` // 今回複製してハッシュしたファイル数
	ReusedFiles int   `json:"reused_files"` // stat キャッシュで再利用したファイル数
	TotalBytes  int64 `json:"total_bytes"`
}

// idVersion は ID の符号化の版。
const idVersion = "devpool-snapshot-v1"

// ComputeID は Entries から ID（ツリーのハッシュ）を計算する。
// パスをソートし、各要素を長さ前置で符号化するので曖昧さが無い。
func ComputeID(entries map[string]Entry) string {
	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	io.WriteString(h, idVersion)
	io.WriteString(h, "\n")
	for _, p := range paths {
		e := entries[p]
		fmt.Fprintf(h, "%d:%s %s %s %d %d:%s\n", len(p), p, e.Mode, e.Hash, e.Size, len(e.LinkTarget), e.LinkTarget)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Paths はエントリのパスをソートして返す。
func (m *Manifest) Paths() []string {
	out := make([]string, 0, len(m.Entries))
	for p := range m.Entries {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Rename は削除と追加の組で、内容が同じもの（情報表示用）。
type Rename struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Changes は 2 つのスナップショットの差分。各一覧はソート済み。
type Changes struct {
	Added       []string `json:"added"`
	Modified    []string `json:"modified"` // 内容または種別（通常ファイル ↔ シンボリックリンク）が変わった
	Deleted     []string `json:"deleted"`
	ModeChanged []string `json:"mode_changed"` // 内容は同じで実行ビットだけ変わった
	// Renamed は Deleted と Added のうち同じ Hash を持つ組（情報表示用。同期は削除 + 追加として扱う）。
	Renamed []Rename `json:"renamed"`
}

// Empty は差分が無いか。
func (c Changes) Empty() bool {
	return len(c.Added) == 0 && len(c.Modified) == 0 && len(c.Deleted) == 0 && len(c.ModeChanged) == 0
}

// All は追加・変更・削除・モード変更されたパスをすべて返す（ソート済み、重複なし）。
func (c Changes) All() []string {
	var out []string
	out = append(out, c.Added...)
	out = append(out, c.Modified...)
	out = append(out, c.Deleted...)
	out = append(out, c.ModeChanged...)
	sort.Strings(out)
	return out
}

// Diff は old から new への差分を返す。old・new が nil なら空のスナップショットとみなす。
func Diff(old, new *Manifest) Changes {
	var oe, ne map[string]Entry
	if old != nil {
		oe = old.Entries
	}
	if new != nil {
		ne = new.Entries
	}
	var c Changes
	for p, n := range ne {
		o, ok := oe[p]
		switch {
		case !ok:
			c.Added = append(c.Added, p)
		case o.Hash != n.Hash || o.Mode.IsSymlink() != n.Mode.IsSymlink() || o.LinkTarget != n.LinkTarget:
			c.Modified = append(c.Modified, p)
		case o.Mode != n.Mode:
			c.ModeChanged = append(c.ModeChanged, p)
		}
	}
	for p := range oe {
		if _, ok := ne[p]; !ok {
			c.Deleted = append(c.Deleted, p)
		}
	}
	sort.Strings(c.Added)
	sort.Strings(c.Modified)
	sort.Strings(c.Deleted)
	sort.Strings(c.ModeChanged)

	// 名前の変更: 削除されたパスと同じ内容（Hash・種別）の追加パスを 1 対 1 で対応付ける。
	byHash := map[string][]string{}
	for _, p := range c.Added {
		e := ne[p]
		k := string(e.Mode) + ":" + e.Hash
		byHash[k] = append(byHash[k], p)
	}
	for _, p := range c.Deleted {
		e := oe[p]
		k := string(e.Mode) + ":" + e.Hash
		if cands := byHash[k]; len(cands) > 0 {
			c.Renamed = append(c.Renamed, Rename{From: p, To: cands[0]})
			byHash[k] = cands[1:]
		}
	}
	return c
}
