package sandbox

import (
	"bytes"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// RewritePaths は line に含まれる Sandbox の src のパスを Worktree のルートに置き換える。
// エラーメッセージがエージェントの手元のファイルを指すようにするためのもの。
// パスの要素の途中（"/sb/src2" の "/sb/src" や "/private/var" の "/var"）では置き換えない。
// sandboxSrc が絶対パスでなければ line をそのまま返す。
func RewritePaths(line []byte, sandboxSrc, worktreeRoot string) []byte {
	r := newReplacer([][2]string{{sandboxSrc, worktreeRoot}})
	if r == nil {
		return line
	}
	out, _ := r.rewrite(line, 0, len(line), true)
	return out
}

// pair は置き換え前後の組。
type pair struct {
	old, new []byte
}

type replacer struct {
	pairs  []pair // old の長い順
	maxOld int
}

func newReplacer(pairs [][2]string) *replacer {
	r := &replacer{}
	seen := map[string]bool{}
	for _, p := range pairs {
		old := strings.TrimRight(p[0], "/")
		new := strings.TrimRight(p[1], "/")
		if !strings.HasPrefix(old, "/") || old == new || seen[old] {
			continue
		}
		seen[old] = true
		r.pairs = append(r.pairs, pair{old: []byte(old), new: []byte(new)})
		if len(old) > r.maxOld {
			r.maxOld = len(old)
		}
	}
	if len(r.pairs) == 0 {
		return nil
	}
	sort.SliceStable(r.pairs, func(i, j int) bool { return len(r.pairs[i].old) > len(r.pairs[j].old) })
	return r
}

// isPathChar はディレクトリ名の一部として続きうる文字か。
func isPathChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '.' || c == '_' || c == '-' || c == '~' || c == '+' || c == '@' || c >= 0x80:
		return true
	}
	return false
}

// rewrite は s[:limit] を置き換えて返す。一致の判定には s 全体（limit 以降も）を使う。
// prev は s の直前の文字（無ければ 0）。atEOF なら s の末尾を区切りとみなす。
// 戻り値の used は実際に処理し終えた s の長さ（limit をまたぐ一致があれば、その手前まで）。
func (r *replacer) rewrite(s []byte, prev byte, limit int, atEOF bool) ([]byte, int) {
	var out []byte
	last := 0
	i := 0
	for i < limit {
		j := bytes.IndexByte(s[i:limit], '/')
		if j < 0 {
			break
		}
		i += j
		before := prev
		if i > 0 {
			before = s[i-1]
		}
		matched := false
		if !isPathChar(before) {
			for _, p := range r.pairs {
				if !bytes.HasPrefix(s[i:], p.old) {
					continue
				}
				end := i + len(p.old)
				if end == len(s) {
					if !atEOF {
						continue
					}
				} else if isPathChar(s[end]) {
					continue
				}
				if end > limit {
					// limit をまたぐ一致は次回に回す。
					if out == nil {
						out = make([]byte, 0, i)
					}
					out = append(out, s[last:i]...)
					return out, i
				}
				if out == nil {
					out = make([]byte, 0, len(s[:limit])+16)
				}
				out = append(out, s[last:i]...)
				out = append(out, p.new...)
				i = end
				last = end
				matched = true
				break
			}
		}
		if !matched {
			i++
		}
	}
	if out == nil {
		return s[:limit], limit
	}
	out = append(out, s[last:limit]...)
	return out, limit
}

// maxPartialLine は改行を待たずに書き出す部分行の長さ。
const maxPartialLine = 64 << 10

// RewriteWriter は行単位でパスを置き換えて w に書く io.Writer。
// 改行で終わらない部分行は改行が来るまで（または Flush まで）保持する。
// 複数の goroutine から同時に Write してよい。
type RewriteWriter struct {
	mu   sync.Mutex
	w    io.Writer
	r    *replacer
	buf  []byte
	prev byte
}

// NewRewriteWriter は sandboxSrc を worktreeRoot に置き換える Writer を返す。
// sandboxSrc がシンボリックリンクを含む場合（/var → /private/var など）、解決後のパスも置き換える。
func NewRewriteWriter(w io.Writer, sandboxSrc, worktreeRoot string) *RewriteWriter {
	pairs := [][2]string{{sandboxSrc, worktreeRoot}}
	if real, err := filepath.EvalSymlinks(sandboxSrc); err == nil && real != sandboxSrc {
		pairs = append(pairs, [2]string{real, worktreeRoot})
	}
	return &RewriteWriter{w: w, r: newReplacer(pairs)}
}

// Write は p を書く。戻り値の n は常に len(p)（下位の Writer のエラーは err で返す）。
func (rw *RewriteWriter) Write(p []byte) (int, error) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.r == nil {
		return rw.w.Write(p)
	}
	rw.buf = append(rw.buf, p...)
	if k := bytes.LastIndexByte(rw.buf, '\n'); k >= 0 {
		if err := rw.emit(k + 1); err != nil {
			return len(p), err
		}
	}
	if len(rw.buf) > maxPartialLine {
		// 末尾に途中までの一致が残りうるので、最長のパス + 1 文字分は持ち越す。
		cut := len(rw.buf) - (rw.r.maxOld + 1)
		if cut > 0 {
			if err := rw.emit(cut); err != nil {
				return len(p), err
			}
		}
	}
	return len(p), nil
}

// emit は buf の先頭 n バイトを置き換えて書き出す。
func (rw *RewriteWriter) emit(n int) error {
	out, used := rw.r.rewrite(rw.buf, rw.prev, n, false)
	if used == 0 {
		return nil
	}
	_, err := rw.w.Write(out)
	rw.prev = rw.buf[used-1]
	rest := copy(rw.buf, rw.buf[used:])
	rw.buf = rw.buf[:rest]
	return err
}

// Flush は保持している部分行を書き出す。
func (rw *RewriteWriter) Flush() error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if len(rw.buf) == 0 || rw.r == nil {
		return nil
	}
	out, _ := rw.r.rewrite(rw.buf, rw.prev, len(rw.buf), true)
	_, err := rw.w.Write(out)
	rw.prev = rw.buf[len(rw.buf)-1]
	rw.buf = rw.buf[:0]
	return err
}

// Close は Flush する（下位の Writer は閉じない）。
func (rw *RewriteWriter) Close() error { return rw.Flush() }
