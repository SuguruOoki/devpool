package integrate

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// このファイルは ~/.codex/config.toml を「行のまま」最小限に編集するための走査器を持つ。
// TOML 全体の解析器ではない。テーブル見出しの検出と、キーの値（文字列・文字列の配列）の範囲の特定と復号だけを行う。
// 値の範囲を特定するため、複数行の配列・インラインテーブル・複数行文字列は読み飛ばせる。

var errTOMLSyntax = errors.New("toml: syntax error")

// tomlKV はテーブル内の 1 つのキーと値。
type tomlKV struct {
	key        string // 復号したキー（ドット区切りはそのまま連結した文字列）
	lineStart  int
	valStart   int
	valEnd     int
	lineEnd    int // 改行の次の位置
	rawKeyText string
}

// tomlSection はテーブル（[a.b]）の範囲。
type tomlSection struct {
	headerStart int
	bodyStart   int // 見出し行の次の行の先頭
	end         int // 次の見出し行の先頭（無ければ EOF）
	kvs         []tomlKV
}

var headerRe = regexp.MustCompile(`^\s*\[\s*([^\[\]]+?)\s*\]\s*(#.*)?$`)

// tableName は見出しの中身（a."b-c".d）を正規化した名前（a.b-c.d）にする。
func tableName(raw string) (string, bool) {
	var parts []string
	s := strings.TrimSpace(raw)
	for s != "" {
		var part string
		switch s[0] {
		case '"':
			e, err := skipTOMLBasic(s, 0)
			if err != nil {
				return "", false
			}
			v, err := decodeTOMLString(s[:e])
			if err != nil {
				return "", false
			}
			part, s = v, s[e:]
		case '\'':
			e := strings.IndexByte(s[1:], '\'')
			if e < 0 {
				return "", false
			}
			part, s = s[1:e+1], s[e+2:]
		default:
			e := strings.IndexAny(s, ". \t")
			if e < 0 {
				e = len(s)
			}
			part, s = s[:e], s[e:]
		}
		parts = append(parts, part)
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			break
		}
		if s[0] != '.' {
			return "", false
		}
		s = strings.TrimLeft(s[1:], " \t")
	}
	return strings.Join(parts, "."), true
}

// findTOMLSection は名前が name のテーブルを探す（[[配列テーブル]] は対象外）。
// 見出しの検出と値の読み飛ばしを交互に行うため、複数行の値の中の "[" を見出しと誤認しない。
func findTOMLSection(src string, name string) (tomlSection, bool, error) {
	pos := 0
	var cur *tomlSection
	var found tomlSection
	ok := false
	for pos < len(src) {
		lineEnd := strings.IndexByte(src[pos:], '\n')
		if lineEnd < 0 {
			lineEnd = len(src)
		} else {
			lineEnd += pos + 1
		}
		line := strings.TrimRight(src[pos:lineEnd], "\r\n")
		trim := strings.TrimSpace(line)
		switch {
		case trim == "" || strings.HasPrefix(trim, "#"):
			pos = lineEnd
			continue
		case strings.HasPrefix(trim, "["):
			if cur != nil {
				cur.end = pos
				found, ok = *cur, true
				cur = nil
			}
			if m := headerRe.FindStringSubmatch(line); m != nil && !strings.HasPrefix(trim, "[[") {
				if n, good := tableName(m[1]); good && n == name {
					if ok {
						return found, true, fmt.Errorf("toml: テーブル [%s] が複数ある", name)
					}
					cur = &tomlSection{headerStart: pos, bodyStart: lineEnd}
				}
			}
			pos = lineEnd
			continue
		}
		// key = value
		eq := indexOutsideQuotes(line, '=')
		if eq < 0 {
			return found, ok, fmt.Errorf("%w: '=' が無い行: %q", errTOMLSyntax, trim)
		}
		rawKey := strings.TrimSpace(line[:eq])
		vs := pos + eq + 1
		for vs < len(src) && (src[vs] == ' ' || src[vs] == '\t') {
			vs++
		}
		ve, err := skipTOMLValue(src, vs)
		if err != nil {
			return found, ok, err
		}
		// 値の後ろ（コメント・改行）まで進める。
		le := strings.IndexByte(src[ve:], '\n')
		if le < 0 {
			le = len(src)
		} else {
			le += ve + 1
		}
		if rest := strings.TrimSpace(src[ve:le]); rest != "" && !strings.HasPrefix(rest, "#") {
			return found, ok, fmt.Errorf("%w: 値の後ろに余計な文字: %q", errTOMLSyntax, rest)
		}
		if cur != nil {
			k, good := tableName(rawKey)
			if !good {
				k = rawKey
			}
			cur.kvs = append(cur.kvs, tomlKV{key: k, lineStart: pos, valStart: vs, valEnd: ve, lineEnd: le, rawKeyText: rawKey})
		}
		pos = le
	}
	if cur != nil {
		cur.end = len(src)
		if ok {
			return found, true, fmt.Errorf("toml: テーブル [%s] が複数ある", name)
		}
		return *cur, true, nil
	}
	return found, ok, nil
}

// topLevelKV はテーブル見出しより前（ルートテーブル）のキーを探す。
func topLevelKV(src, key string) (tomlKV, bool, error) {
	// 見出しの無い名前で findTOMLSection を流用できないため、ここで同じ走査をする。
	pos := 0
	for pos < len(src) {
		lineEnd := strings.IndexByte(src[pos:], '\n')
		if lineEnd < 0 {
			lineEnd = len(src)
		} else {
			lineEnd += pos + 1
		}
		line := strings.TrimRight(src[pos:lineEnd], "\r\n")
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			pos = lineEnd
			continue
		}
		if strings.HasPrefix(trim, "[") {
			return tomlKV{}, false, nil
		}
		eq := indexOutsideQuotes(line, '=')
		if eq < 0 {
			return tomlKV{}, false, fmt.Errorf("%w: '=' が無い行", errTOMLSyntax)
		}
		rawKey := strings.TrimSpace(line[:eq])
		vs := pos + eq + 1
		for vs < len(src) && (src[vs] == ' ' || src[vs] == '\t') {
			vs++
		}
		ve, err := skipTOMLValue(src, vs)
		if err != nil {
			return tomlKV{}, false, err
		}
		le := strings.IndexByte(src[ve:], '\n')
		if le < 0 {
			le = len(src)
		} else {
			le += ve + 1
		}
		if k, _ := tableName(rawKey); k == key {
			return tomlKV{key: k, lineStart: pos, valStart: vs, valEnd: ve, lineEnd: le, rawKeyText: rawKey}, true, nil
		}
		pos = le
	}
	return tomlKV{}, false, nil
}

func (s tomlSection) get(key string) (tomlKV, bool) {
	for _, kv := range s.kvs {
		if kv.key == key {
			return kv, true
		}
	}
	return tomlKV{}, false
}

func indexOutsideQuotes(line string, ch byte) int {
	inBasic, inLiteral := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inBasic:
			if c == '\\' {
				i++
			} else if c == '"' {
				inBasic = false
			}
		case inLiteral:
			if c == '\'' {
				inLiteral = false
			}
		case c == '"':
			inBasic = true
		case c == '\'':
			inLiteral = true
		case c == '#':
			return -1
		case c == ch:
			return i
		}
	}
	return -1
}

// skipTOMLBasic は s[i] == '"' の基本文字列（1 行）の次の位置を返す。
func skipTOMLBasic(s string, i int) (int, error) {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1, nil
		case '\n':
			return 0, fmt.Errorf("%w: 文字列の途中で改行", errTOMLSyntax)
		}
	}
	return 0, fmt.Errorf("%w: 文字列が閉じていない", errTOMLSyntax)
}

// skipTOMLValue は src[i] から始まる値の次の位置を返す（コメント・改行は含めない）。
func skipTOMLValue(src string, i int) (int, error) {
	if i >= len(src) {
		return 0, fmt.Errorf("%w: 値が無い", errTOMLSyntax)
	}
	switch {
	case strings.HasPrefix(src[i:], `"""`):
		e := strings.Index(src[i+3:], `"""`)
		for e >= 0 && isEscapedQuote(src, i+3+e) {
			n := strings.Index(src[i+3+e+1:], `"""`)
			if n < 0 {
				e = -1
				break
			}
			e += n + 1
		}
		if e < 0 {
			return 0, fmt.Errorf("%w: 複数行文字列が閉じていない", errTOMLSyntax)
		}
		end := i + 3 + e + 3
		for end < len(src) && src[end] == '"' { // """" のような終端（引用符を含む）
			end++
		}
		return end, nil
	case strings.HasPrefix(src[i:], `'''`):
		e := strings.Index(src[i+3:], `'''`)
		if e < 0 {
			return 0, fmt.Errorf("%w: 複数行リテラル文字列が閉じていない", errTOMLSyntax)
		}
		end := i + 3 + e + 3
		for end < len(src) && src[end] == '\'' {
			end++
		}
		return end, nil
	case src[i] == '"':
		return skipTOMLBasic(src, i)
	case src[i] == '\'':
		e := strings.IndexAny(src[i+1:], "'\n")
		if e < 0 || src[i+1+e] != '\'' {
			return 0, fmt.Errorf("%w: リテラル文字列が閉じていない", errTOMLSyntax)
		}
		return i + 1 + e + 1, nil
	case src[i] == '[' || src[i] == '{':
		closer := byte(']')
		if src[i] == '{' {
			closer = '}'
		}
		j := i + 1
		for j < len(src) {
			c := src[j]
			switch {
			case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',':
				j++
			case c == '#':
				for j < len(src) && src[j] != '\n' {
					j++
				}
			case c == closer:
				return j + 1, nil
			default:
				if closer == '}' {
					// インラインテーブル: key = value
					eq := strings.IndexByte(src[j:], '=')
					if eq < 0 {
						return 0, fmt.Errorf("%w: インラインテーブルの '=' が無い", errTOMLSyntax)
					}
					j += eq + 1
					for j < len(src) && (src[j] == ' ' || src[j] == '\t') {
						j++
					}
				}
				e, err := skipTOMLValue(src, j)
				if err != nil {
					return 0, err
				}
				j = e
			}
		}
		return 0, fmt.Errorf("%w: '%c' が閉じていない", errTOMLSyntax, closer)
	}
	// 数値・真偽値・日時: 区切りまで。
	j := i
	for j < len(src) {
		c := src[j]
		if c == ',' || c == ']' || c == '}' || c == '\n' || c == '\r' || c == '#' {
			break
		}
		j++
	}
	for j > i && (src[j-1] == ' ' || src[j-1] == '\t') {
		j--
	}
	if j == i {
		return 0, fmt.Errorf("%w: 値が無い", errTOMLSyntax)
	}
	return j, nil
}

func isEscapedQuote(s string, i int) bool {
	n := 0
	for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
		n++
	}
	return n%2 == 1
}

// decodeTOMLString は 1 行の基本文字列・リテラル文字列を復号する。
func decodeTOMLString(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, `"""`) || strings.HasPrefix(raw, `'''`) {
		return "", fmt.Errorf("toml: 複数行文字列は未対応")
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1], nil
	}
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", fmt.Errorf("toml: 文字列ではない: %s", raw)
	}
	var b strings.Builder
	s := raw[1 : len(raw)-1]
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(s) {
			return "", fmt.Errorf("toml: 末尾の \\")
		}
		switch s[i] {
		case 'b':
			b.WriteByte('\b')
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case 'e':
			b.WriteByte(0x1b)
		case '"':
			b.WriteByte('"')
		case '\\':
			b.WriteByte('\\')
		case 'x', 'u', 'U':
			n := map[byte]int{'x': 2, 'u': 4, 'U': 8}[s[i]]
			if i+1+n > len(s) {
				return "", fmt.Errorf("toml: 不正なエスケープ")
			}
			v, err := strconv.ParseUint(s[i+1:i+1+n], 16, 32)
			if err != nil {
				return "", fmt.Errorf("toml: 不正なエスケープ: %w", err)
			}
			b.WriteRune(rune(v))
			i += n
		default:
			return "", fmt.Errorf("toml: 不正なエスケープ \\%c", s[i])
		}
	}
	return b.String(), nil
}

// decodeTOMLStringArray は文字列の配列（複数行・コメント・末尾のカンマ可）を復号する。
func decodeTOMLStringArray(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return nil, fmt.Errorf("toml: 配列ではない")
	}
	inner := raw[1 : len(raw)-1]
	var out []string
	j := 0
	for j < len(inner) {
		c := inner[j]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',':
			j++
		case c == '#':
			for j < len(inner) && inner[j] != '\n' {
				j++
			}
		case c == '"' || c == '\'':
			e, err := skipTOMLValue(inner, j)
			if err != nil {
				return nil, err
			}
			v, err := decodeTOMLString(inner[j:e])
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			j = e
		default:
			return nil, fmt.Errorf("toml: 文字列以外の要素は未対応")
		}
	}
	return out, nil
}

// tomlQuote は TOML の基本文字列を作る。
func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f || r == utf8.RuneError {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlStringArray は 1 行の文字列の配列を作る（Codex が書く形 ["a", "b"] に合わせる）。
func tomlStringArray(xs []string) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = tomlQuote(x)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
