// Package cachekey は検証結果のキャッシュキーを作る。
//
// キーは名前付きの部品（Part）の集合に対する sha256 で、部品の順序に依存せず、
// 名前と値の境界が曖昧にならない正規形（名前でソートし、長さを前置する）で符号化する。
//
// 注意: キャッシュに一致した（ヒットした）ことは「最終的な検証の成功」を意味しない。
// 増分型チェックは、依存先の変更を見落として誤りを報告しないことがある。
// キャッシュは「同じ入力ならやり直さない」ための最適化に限り、最終確認には
// cold モード（増分の状態を捨てて最初から検証する）を使うこと。
package cachekey

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

// version は符号化の版。符号化を変えたら上げ、古いキーと衝突しないようにする。
const version = "devpool-cachekey-v1"

// Part はキーを構成する 1 つの部品。
type Part struct {
	Name  string
	Value string
}

// Key は部品の集合から 16 進の sha256 キーを返す。
// 部品は (Name, Value) の順でソートしてから符号化するため、渡す順序には依存しない。
// 各文字列は「10 進の長さ + ':' + 内容」で書くので、("ab","c") と ("a","bc") は区別される。
func Key(parts ...Part) string {
	sum := sha256.Sum256(Encode(parts...))
	return hex.EncodeToString(sum[:])
}

// Encode は Key がハッシュする前の正規形のバイト列を返す（テスト・デバッグ用）。
// 値に秘密が含まれうるので、ログには出さないこと。
func Encode(parts ...Part) []byte {
	ps := make([]Part, len(parts))
	copy(ps, parts)
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].Name != ps[j].Name {
			return ps[i].Name < ps[j].Name
		}
		return ps[i].Value < ps[j].Value
	})
	var b strings.Builder
	writeString(&b, version)
	b.WriteString(strconv.Itoa(len(ps)))
	b.WriteString("\n")
	for _, p := range ps {
		writeString(&b, p.Name)
		writeString(&b, p.Value)
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// writeString は長さを前置して文字列を書く。
func writeString(w io.Writer, s string) {
	io.WriteString(w, strconv.Itoa(len(s)))
	io.WriteString(w, ":")
	io.WriteString(w, s)
}

// FileHash はファイル内容の 16 進 sha256 を返す。シンボリックリンクは辿る。
func FileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// BytesHash はバイト列の 16 進 sha256 を返す。
func BytesHash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// EnvFingerprint は env（"NAME=VALUE" の並び）のうち names に挙げた変数だけの指紋を返す。
// 値そのものは返さない（認証トークンなどを含みうるため）。
// 同じ名前が複数あるときは os/exec と同じく最後の値を使う。
// 「未設定」と「空文字列」は区別する。
func EnvFingerprint(env []string, names []string) string {
	vals := map[string]string{}
	set := map[string]bool{}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, kv := range env {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		k := kv[:i]
		if want[k] {
			vals[k] = kv[i+1:]
			set[k] = true
		}
	}
	parts := make([]Part, 0, len(want))
	for n := range want {
		if set[n] {
			parts = append(parts, Part{Name: "env:" + n, Value: "set:" + vals[n]})
		} else {
			parts = append(parts, Part{Name: "env:" + n, Value: "unset"})
		}
	}
	return Key(parts...)
}

// ToolVersions はツール名 → バージョン文字列（例: "node" → "v22.11.0"）を
// 1 つの部品にまとめる。呼び出し側がバージョンを調べて渡す（ここではプロセスを起動しない）。
func ToolVersions(versions map[string]string) Part {
	parts := make([]Part, 0, len(versions))
	for k, v := range versions {
		parts = append(parts, Part{Name: "tool:" + k, Value: v})
	}
	return Part{Name: "tool-versions", Value: Key(parts...)}
}
