package levels

import (
	"path"
	"strings"
)

// Match はパス（"/" 区切り、リポジトリルートからの相対）が glob に一致するかを返す。
//
// 対応する記法:
//   - "*" "?" "[...]": 1 つのパス要素の中（path.Match と同じ）
//   - "**": 0 個以上のパス要素
//   - "{a,b}": どれか（入れ子なし）
//   - "/" を含まないパターン（例: "*.md"）: どの階層のファイル名にも一致する（.gitignore と同じ）
//   - 先頭の "/" は無視する（ルート固定の意味はパターンに "/" を含めれば同じになる）
func Match(pattern, name string) bool {
	name = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(name, "\\", "/")), "/")
	for _, p := range expandBraces(pattern) {
		p = strings.TrimPrefix(p, "/")
		if !strings.Contains(p, "/") {
			p = "**/" + p
		}
		if matchSegs(strings.Split(p, "/"), strings.Split(name, "/")) {
			return true
		}
	}
	return false
}

func matchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// 連続する ** をまとめる。
			for len(pat) > 0 && pat[0] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 0 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegs(pat, segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], segs[0])
		if err != nil || !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// expandBraces は {a,b} を展開する（複数の {} は直積、入れ子は非対応）。
func expandBraces(p string) []string {
	i := strings.IndexByte(p, '{')
	if i < 0 {
		return []string{p}
	}
	j := strings.IndexByte(p[i:], '}')
	if j < 0 {
		return []string{p}
	}
	j += i
	var out []string
	for _, alt := range strings.Split(p[i+1:j], ",") {
		out = append(out, expandBraces(p[:i]+alt+p[j+1:])...)
	}
	return out
}
