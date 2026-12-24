package integrate

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/SuguruOoki/devpool/internal/redact"
)

// unifiedDiff は a → b の統一差分形式（diff -u に近い）を返す。差分が無ければ空文字列。
//
// 共通の先頭行・末尾行を除いた残りに LCS を適用する。devpool の編集は局所的なので、
// 大きなファイル（~/.claude.json は数千行）でも計算量は小さい。中央部分が大きすぎる場合は
// 削除・追加をまとめて表示する（差分としては正しいが最小ではない）。
// 表示用なので、各行は秘密情報らしき値をマスクする（maskLine）。文脈行には対象以外の設定
// （隣の MCP サーバーの env や headers など）が出るため、変更行だけでなく全行に適用する。
func unifiedDiff(name string, a, b []byte, context int) string {
	al, aEOL := splitLines(string(a))
	bl, bEOL := splitLines(string(b))
	ops := diffOps(al, bl)
	changed := false
	for _, o := range ops {
		if o.kind != ' ' {
			changed = true
			break
		}
	}
	if !changed && aEOL == bEOL {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s (devpool)\n", name, name)
	i := 0
	for i < len(ops) {
		for i < len(ops) && ops[i].kind == ' ' {
			i++
		}
		if i >= len(ops) {
			break
		}
		start := max(0, i-context)
		last := i
		j := i
		for j < len(ops) {
			if ops[j].kind != ' ' {
				last = j
			} else if j-last > 2*context {
				break
			}
			j++
		}
		end := min(len(ops), last+context+1)
		aStart, bStart := ops[start].a, ops[start].b
		aLen, bLen := 0, 0
		for _, o := range ops[start:end] {
			if o.kind != '+' {
				aLen++
			}
			if o.kind != '-' {
				bLen++
			}
		}
		fmt.Fprintf(&sb, "@@ -%s +%s @@\n", hunkRange(aStart, aLen), hunkRange(bStart, bLen))
		for _, o := range ops[start:end] {
			var line string
			var noEOL bool
			switch o.kind {
			case '+':
				line, noEOL = bl[o.b], o.b == len(bl)-1 && !bEOL
			default:
				line, noEOL = al[o.a], o.a == len(al)-1 && !aEOL
			}
			sb.WriteByte(o.kind)
			sb.WriteString(maskLine(line))
			sb.WriteByte('\n')
			if noEOL {
				sb.WriteString("\\ No newline at end of file\n")
			}
		}
		i = end
	}
	if !changed {
		sb.WriteString("（改行の有無のみ変更）\n")
	}
	return sb.String()
}

func hunkRange(start, n int) string {
	if n == 0 {
		return fmt.Sprintf("%d,0", start)
	}
	if n == 1 {
		return fmt.Sprintf("%d", start+1)
	}
	return fmt.Sprintf("%d,%d", start+1, n)
}

// splitLines は行に分ける（改行は含めない）。2 つ目の値は最後が改行で終わるか。
func splitLines(s string) ([]string, bool) {
	if s == "" {
		return nil, true
	}
	eol := strings.HasSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n"), eol
}

type diffOp struct {
	kind byte // ' ' / '-' / '+'
	a, b int  // その時点の a, b の行番号（0 始まり）
}

func diffOps(a, b []string) []diffOp {
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	var ops []diffOp
	for i := 0; i < p; i++ {
		ops = append(ops, diffOp{' ', i, i})
	}
	am, bm := a[p:len(a)-s], b[p:len(b)-s]
	ops = append(ops, lcsOps(am, bm, p, p)...)
	for i := 0; i < s; i++ {
		ops = append(ops, diffOp{' ', len(a) - s + i, len(b) - s + i})
	}
	return ops
}

// lcsOps は中央部分の LCS による編集列。大きすぎる場合は削除・追加をまとめる。
func lcsOps(a, b []string, ao, bo int) []diffOp {
	var ops []diffOp
	if len(a)*len(b) > 1_000_000 {
		for i := range a {
			ops = append(ops, diffOp{'-', ao + i, bo})
		}
		for j := range b {
			ops = append(ops, diffOp{'+', ao + len(a), bo + j})
		}
		return ops
	}
	n, m := len(a), len(b)
	dp := make([][]int32, n+1)
	for i := range dp {
		dp[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			ops = append(ops, diffOp{' ', ao + i, bo + j})
			i++
			j++
		case i < n && (j == m || dp[i+1][j] >= dp[i][j+1]):
			ops = append(ops, diffOp{'-', ao + i, bo + j})
			i++
		default:
			ops = append(ops, diffOp{'+', ao + i, bo + j})
			j++
		}
	}
	return ops
}

// secretKVPattern は 1 行の中の "KEY": "value"（JSON）と KEY = "value" / 'value'（TOML）の形。
var secretKVPattern = regexp.MustCompile(`("?)([A-Za-z0-9_.\-]+)("?)(\s*[:=]\s*)("(?:[^"\\]|\\.)*"|'[^']*')`)

// maskLine は表示用に 1 行の秘密情報らしき値をマスクする。
// キーの名前が秘密情報らしい（TOKEN / SECRET / API_KEY / AUTH など）文字列の値と、よく知られたトークン形式（redact.String）を *** にする。
func maskLine(line string) string {
	line = secretKVPattern.ReplaceAllStringFunc(line, func(m string) string {
		sm := secretKVPattern.FindStringSubmatch(m)
		if sm == nil || !isSecretKey(sm[2]) {
			return m
		}
		q := sm[5][:1]
		return sm[1] + sm[2] + sm[3] + sm[4] + q + "***" + q
	})
	return redact.String(line)
}

// isSecretKey は設定のキー名が秘密情報らしいか（"X-Api-Key" のような区切りも扱う）。
func isSecretKey(k string) bool {
	return redact.IsSecretEnvName(strings.NewReplacer("-", "_", ".", "_").Replace(k))
}

// maskSecretValues は JSON の値（decode 済み）のうち、秘密情報らしいキーの文字列とトークン形式の文字列を *** にした複製を返す。
// 2 つ目の値は 1 つでもマスクしたか。
func maskSecretValues(v any) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		masked := false
		for k, e := range x {
			if s, ok := e.(string); ok && s != "" && isSecretKey(k) {
				out[k] = "***"
				masked = true
				continue
			}
			ne, m := maskSecretValues(e)
			out[k] = ne
			masked = masked || m
		}
		return out, masked
	case []any:
		out := make([]any, len(x))
		masked := false
		for i, e := range x {
			ne, m := maskSecretValues(e)
			out[i] = ne
			masked = masked || m
		}
		return out, masked
	case []string:
		out := make([]any, len(x))
		masked := false
		for i, e := range x {
			r := redact.Arg(e)
			out[i] = r
			masked = masked || r != e
		}
		return out, masked
	case string:
		r := redact.String(x)
		return r, r != x
	}
	return v, false
}
