package snapshot

import (
	"path"
	"strings"
)

// Match は Worktree ルートからの相対パス rel（区切りは '/'）がパターンに一致するか。
//
// 規則（.gitignore に近い）:
//   - '/' を含まないパターン（例: "node_modules", "*.pem", ".env.*"）は、パスのどの要素
//     （ディレクトリ名・ファイル名）に一致してもよい。ディレクトリ名に一致すれば配下すべてが一致する。
//   - '/' を含むパターン（例: "packages/*/dist", "patches/**", "**/prisma/**/*.prisma"）は
//     ルートからのパスとして要素ごとに照合する。"**" は 0 個以上の要素に一致する。
//     パターンがパスの祖先ディレクトリに一致する場合も一致とみなす（配下すべて）。
//   - 先頭の "/" と "./"、末尾の "/" は取り除いてから照合する。
//
// 不正なパターン（path.Match がエラーを返すもの）は何にも一致しない。
func Match(pattern, rel string) bool {
	pattern = normalizePattern(pattern)
	if pattern == "" || rel == "" {
		return false
	}
	segs := strings.Split(rel, "/")
	if !strings.Contains(pattern, "/") {
		if pattern == "**" {
			return true
		}
		for _, s := range segs {
			if ok, err := path.Match(pattern, s); err == nil && ok {
				return true
			}
		}
		return false
	}
	psegs := strings.Split(pattern, "/")
	// パス自身または祖先ディレクトリのどれかに一致すればよい。
	for n := len(segs); n >= 1; n-- {
		if matchSegs(psegs, segs[:n]) {
			return true
		}
	}
	return false
}

// MatchAny はいずれかのパターンに一致するか。
func MatchAny(patterns []string, rel string) bool {
	for _, p := range patterns {
		if Match(p, rel) {
			return true
		}
	}
	return false
}

// normalizePattern は照合前にパターンを整える。
func normalizePattern(p string) string {
	p = strings.TrimSpace(p)
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimRight(p, "/")
	return p
}

// matchSegs は "**" を含むパターン要素列とパス要素列を照合する。
func matchSegs(ps, ss []string) bool {
	for len(ps) > 0 {
		if ps[0] == "**" {
			// 連続する ** は 1 つとみなす。
			for len(ps) > 0 && ps[0] == "**" {
				ps = ps[1:]
			}
			if len(ps) == 0 {
				return true
			}
			for i := 0; i <= len(ss); i++ {
				if matchSegs(ps, ss[i:]) {
					return true
				}
			}
			return false
		}
		if len(ss) == 0 {
			return false
		}
		ok, err := path.Match(ps[0], ss[0])
		if err != nil || !ok {
			return false
		}
		ps, ss = ps[1:], ss[1:]
	}
	return len(ss) == 0
}

// LiteralPrefix はパターンのうち glob の特殊文字を含まない先頭の要素列を返す
// （パターン全体に特殊文字が無ければパターンそのもの）。
// '/' を含まないパターンは任意の深さに一致するので "" を返す。
func LiteralPrefix(pattern string) string {
	pattern = normalizePattern(pattern)
	if !strings.Contains(pattern, "/") {
		return ""
	}
	segs := strings.Split(pattern, "/")
	var out []string
	for _, s := range segs {
		if s == "**" || strings.ContainsAny(s, "*?[\\") {
			break
		}
		out = append(out, s)
	}
	return strings.Join(out, "/")
}
