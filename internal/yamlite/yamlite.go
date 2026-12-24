// Package yamlite は devpool の設定ファイル用の YAML サブセットを読み書きする。
// 対応: ブロックのマップ・シーケンス、フロー形式の [a, b] と {k: v}、
// 引用符付き文字列、数値、真偽値、null、コメント、| と > のブロック文字列。
// アンカー・エイリアス・タグ・複数ドキュメントには対応しない（検出したらエラー）。
package yamlite

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type line struct {
	no     int
	indent int
	text   string // インデントとコメントを除いた本文
}

// Parse は YAML テキストを map[string]any / []any / スカラーに変換する。
func Parse(src string) (any, error) {
	var lines []line
	for i, raw := range strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n") {
		if strings.Contains(raw, "\t") && strings.TrimLeft(raw, " ") != strings.TrimLeft(raw, " \t") {
			return nil, fmt.Errorf("line %d: tab indentation is not allowed", i+1)
		}
		trimmed := strings.TrimRight(raw, " \t")
		body := strings.TrimLeft(trimmed, " ")
		if body == "---" && len(lines) == 0 {
			continue
		}
		if body == "" || strings.HasPrefix(body, "#") {
			lines = append(lines, line{no: i + 1, indent: -1, text: trimmed})
			continue
		}
		lines = append(lines, line{no: i + 1, indent: len(trimmed) - len(body), text: body})
	}
	p := &parser{lines: lines}
	p.skipBlank()
	if p.pos >= len(p.lines) {
		return map[string]any{}, nil
	}
	v, err := p.parseBlock(p.lines[p.pos].indent)
	if err != nil {
		return nil, err
	}
	p.skipBlank()
	if p.pos < len(p.lines) {
		l := p.lines[p.pos]
		return nil, fmt.Errorf("line %d: unexpected content %q", l.no, l.text)
	}
	return v, nil
}

type parser struct {
	lines []line
	pos   int
}

func (p *parser) skipBlank() {
	for p.pos < len(p.lines) && p.lines[p.pos].indent < 0 {
		p.pos++
	}
}

func (p *parser) parseBlock(indent int) (any, error) {
	p.skipBlank()
	if p.pos >= len(p.lines) {
		return nil, nil
	}
	l := p.lines[p.pos]
	if strings.HasPrefix(l.text, "- ") || l.text == "-" {
		return p.parseSeq(indent)
	}
	return p.parseMap(indent)
}

func (p *parser) parseSeq(indent int) (any, error) {
	out := []any{}
	for {
		p.skipBlank()
		if p.pos >= len(p.lines) {
			return out, nil
		}
		l := p.lines[p.pos]
		if l.indent < indent {
			return out, nil
		}
		if l.indent > indent {
			return nil, fmt.Errorf("line %d: bad indentation", l.no)
		}
		if !(strings.HasPrefix(l.text, "- ") || l.text == "-") {
			return out, nil
		}
		rest := strings.TrimSpace(strings.TrimPrefix(l.text, "-"))
		if rest == "" {
			p.pos++
			p.skipBlank()
			if p.pos < len(p.lines) && p.lines[p.pos].indent > indent {
				v, err := p.parseBlock(p.lines[p.pos].indent)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			} else {
				out = append(out, nil)
			}
			continue
		}
		// "- key: value" はシーケンス要素としてのマップ。要素のインデントは "- " の後ろ。
		if k, _, ok := splitKey(stripComment(rest)); ok && k != "" && !strings.HasPrefix(rest, "[") && !strings.HasPrefix(rest, "{") && !isQuotedScalar(rest) {
			childIndent := indent + (len(l.text) - len(rest))
			p.lines[p.pos] = line{no: l.no, indent: childIndent, text: rest}
			v, err := p.parseMap(childIndent)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			continue
		}
		p.pos++
		v, err := p.scalarOrBlockString(stripComment(rest), indent)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", l.no, err)
		}
		out = append(out, v)
	}
}

func isQuotedScalar(s string) bool {
	if len(s) < 2 {
		return false
	}
	q := s[0]
	if q != '"' && q != '\'' {
		return false
	}
	// 文字列全体が引用符で閉じているか（"a: b" のような値）
	end := closingQuote(s)
	return end == len(s)-1
}

func closingQuote(s string) int {
	q := s[0]
	for i := 1; i < len(s); i++ {
		if q == '"' && s[i] == '\\' {
			i++
			continue
		}
		if s[i] == q {
			if q == '\'' && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			return i
		}
	}
	return -1
}

func (p *parser) parseMap(indent int) (any, error) {
	out := map[string]any{}
	for {
		p.skipBlank()
		if p.pos >= len(p.lines) {
			return out, nil
		}
		l := p.lines[p.pos]
		if l.indent < indent {
			return out, nil
		}
		if l.indent > indent {
			return nil, fmt.Errorf("line %d: bad indentation", l.no)
		}
		if strings.HasPrefix(l.text, "- ") {
			return out, nil
		}
		text := stripComment(l.text)
		if strings.HasPrefix(text, "&") || strings.HasPrefix(text, "*") || strings.HasPrefix(text, "!") {
			return nil, fmt.Errorf("line %d: anchors/aliases/tags are not supported", l.no)
		}
		k, rest, ok := splitKey(text)
		if !ok {
			return nil, fmt.Errorf("line %d: expected 'key: value', got %q", l.no, l.text)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", l.no, k)
		}
		p.pos++
		if rest == "" {
			p.skipBlank()
			if p.pos < len(p.lines) && (p.lines[p.pos].indent > indent ||
				(p.lines[p.pos].indent == indent && strings.HasPrefix(p.lines[p.pos].text, "- "))) {
				v, err := p.parseBlock(p.lines[p.pos].indent)
				if err != nil {
					return nil, err
				}
				out[k] = v
			} else {
				out[k] = nil
			}
			continue
		}
		v, err := p.scalarOrBlockString(rest, indent)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", l.no, err)
		}
		out[k] = v
	}
}

func (p *parser) scalarOrBlockString(s string, indent int) (any, error) {
	if s == "|" || s == "|-" || s == ">" || s == ">-" {
		var parts []string
		blockIndent := -1
		for p.pos < len(p.lines) {
			l := p.lines[p.pos]
			raw := l.text
			if l.indent < 0 {
				// 空行やコメント行は本文として扱う（ブロック内の # は本文）
				if blockIndent >= 0 && len(raw) > blockIndent {
					parts = append(parts, raw[blockIndent:])
				} else {
					parts = append(parts, "")
				}
				p.pos++
				continue
			}
			if l.indent <= indent {
				break
			}
			if blockIndent < 0 {
				blockIndent = l.indent
			}
			parts = append(parts, strings.Repeat(" ", l.indent-blockIndent)+raw)
			p.pos++
		}
		for len(parts) > 0 && parts[len(parts)-1] == "" {
			parts = parts[:len(parts)-1]
		}
		var text string
		if strings.HasPrefix(s, ">") {
			text = strings.Join(parts, " ")
		} else {
			text = strings.Join(parts, "\n")
		}
		if !strings.HasSuffix(s, "-") {
			text += "\n"
		}
		return text, nil
	}
	return parseFlow(s)
}

// splitKey は "key: value" を分割する。key は引用符付きでもよい。
func splitKey(s string) (string, string, bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '"' || s[0] == '\'' {
		end := closingQuote(s)
		if end < 0 || end+1 >= len(s) || s[end+1] != ':' {
			return "", "", false
		}
		k, err := unquote(s[:end+1])
		if err != nil {
			return "", "", false
		}
		rest := s[end+2:]
		if rest != "" && rest[0] != ' ' {
			return "", "", false
		}
		return k, strings.TrimSpace(rest), true
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ':' && (i+1 == len(s) || s[i+1] == ' ') {
			k := strings.TrimSpace(s[:i])
			if k == "" || strings.ContainsAny(k[:1], "[{") {
				return "", "", false
			}
			return k, strings.TrimSpace(s[i+1:]), true
		}
	}
	return "", "", false
}

// stripComment は引用符の外にある " #" 以降を取り除く。
func stripComment(s string) string {
	inS, inD := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && inD:
			i++
		case c == '\'' && !inD:
			inS = !inS
		case c == '"' && !inS:
			inD = !inD
		case c == '#' && !inS && !inD && (i == 0 || s[i-1] == ' '):
			return strings.TrimRight(s[:i], " ")
		}
	}
	return s
}

func parseFlow(s string) (any, error) {
	s = strings.TrimSpace(s)
	fp := &flowParser{s: s}
	v, err := fp.value()
	if err != nil {
		return nil, err
	}
	fp.ws()
	if fp.i != len(fp.s) {
		// フロー記法でない素のスカラーにカンマ等が含まれる場合は全体を文字列として扱う
		if !strings.HasPrefix(s, "[") && !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "\"") && !strings.HasPrefix(s, "'") {
			return scalar(s), nil
		}
		return nil, fmt.Errorf("unexpected trailing content in %q", s)
	}
	return v, nil
}

type flowParser struct {
	s string
	i int
}

func (f *flowParser) ws() {
	for f.i < len(f.s) && f.s[f.i] == ' ' {
		f.i++
	}
}

func (f *flowParser) value() (any, error) {
	f.ws()
	if f.i >= len(f.s) {
		return nil, nil
	}
	switch f.s[f.i] {
	case '[':
		f.i++
		out := []any{}
		for {
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == ']' {
				f.i++
				return out, nil
			}
			v, err := f.value()
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == ',' {
				f.i++
				continue
			}
			if f.i < len(f.s) && f.s[f.i] == ']' {
				f.i++
				return out, nil
			}
			return nil, fmt.Errorf("unterminated flow sequence in %q", f.s)
		}
	case '{':
		f.i++
		out := map[string]any{}
		for {
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == '}' {
				f.i++
				return out, nil
			}
			kv, err := f.atom(":")
			if err != nil {
				return nil, err
			}
			k := fmt.Sprint(kv)
			f.ws()
			if f.i >= len(f.s) || f.s[f.i] != ':' {
				return nil, fmt.Errorf("expected ':' in flow map %q", f.s)
			}
			f.i++
			v, err := f.value()
			if err != nil {
				return nil, err
			}
			out[k] = v
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == ',' {
				f.i++
				continue
			}
			if f.i < len(f.s) && f.s[f.i] == '}' {
				f.i++
				return out, nil
			}
			return nil, fmt.Errorf("unterminated flow map in %q", f.s)
		}
	}
	return f.atom(",]}")
}

func (f *flowParser) atom(stops string) (any, error) {
	f.ws()
	if f.i < len(f.s) && (f.s[f.i] == '"' || f.s[f.i] == '\'') {
		end := closingQuote(f.s[f.i:])
		if end < 0 {
			return nil, fmt.Errorf("unterminated string in %q", f.s)
		}
		raw := f.s[f.i : f.i+end+1]
		f.i += end + 1
		return unquote(raw)
	}
	start := f.i
	for f.i < len(f.s) && !strings.ContainsRune(stops, rune(f.s[f.i])) {
		if stops == ":" && f.s[f.i] == ':' {
			break
		}
		f.i++
	}
	return scalar(strings.TrimSpace(f.s[start:f.i])), nil
}

func unquote(s string) (string, error) {
	if s[0] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	}
	return strconv.Unquote(s)
}

func scalar(s string) any {
	switch s {
	case "", "~", "null", "Null", "NULL":
		return nil
	case "true", "True", "TRUE", "yes", "on":
		return true
	case "false", "False", "FALSE", "no", "off":
		return false
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !strings.ContainsAny(s, "xX") {
		return f
	}
	return s
}

// Unmarshal は YAML を JSON タグ付きの構造体に読み込む。
func Unmarshal(src []byte, out any) error {
	v, err := Parse(string(src))
	if err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// Marshal は値を YAML テキストにする（JSON 経由で正規化し、キーはソートする）。
func Marshal(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(b, &generic); err != nil {
		return nil, err
	}
	var sb strings.Builder
	emit(&sb, generic, 0, false)
	return []byte(sb.String()), nil
}

func emit(sb *strings.Builder, v any, indent int, inSeq bool) {
	pad := strings.Repeat("  ", indent)
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			sb.WriteString(" {}\n")
			return
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !inSeq {
			sb.WriteString("\n")
		}
		for i, k := range keys {
			if !(inSeq && i == 0) {
				sb.WriteString(pad)
			}
			sb.WriteString(quoteKey(k) + ":")
			emitValue(sb, x[k], indent+1)
		}
	default:
		emitValue(sb, v, indent)
	}
}

func emitValue(sb *strings.Builder, v any, indent int) {
	pad := strings.Repeat("  ", indent)
	switch x := v.(type) {
	case map[string]any:
		emit(sb, x, indent, false)
	case []any:
		if len(x) == 0 {
			sb.WriteString(" []\n")
			return
		}
		allScalar := true
		for _, e := range x {
			switch e.(type) {
			case map[string]any, []any:
				allScalar = false
			}
		}
		if allScalar {
			parts := make([]string, len(x))
			for i, e := range x {
				parts[i] = scalarString(e)
			}
			sb.WriteString(" [" + strings.Join(parts, ", ") + "]\n")
			return
		}
		sb.WriteString("\n")
		for _, e := range x {
			sb.WriteString(pad + "- ")
			switch ee := e.(type) {
			case map[string]any:
				emit(sb, ee, indent+1, true)
			case []any:
				// 入れ子のリストはフロー形式で書く（要素がスカラーの場合）。それ以外は 1 段深くする
				var tmp strings.Builder
				emitValue(&tmp, ee, indent+1)
				sb.WriteString(strings.TrimPrefix(tmp.String(), " "))
			default:
				sb.WriteString(strings.TrimPrefix(scalarString(ee), " ") + "\n")
			}
		}
	default:
		sb.WriteString(" " + scalarString(x) + "\n")
	}
}

func quoteKey(k string) string {
	if k == "" || strings.ContainsAny(k, ":#{}[],'\"&*!|>%@` ") {
		return strconv.Quote(k)
	}
	return k
}

func scalarString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		if x == "" || strings.ContainsAny(x, ":#{}[],'\"&*!|>%@`\n") || scalar(x) != any(x) || strings.TrimSpace(x) != x {
			return strconv.Quote(x)
		}
		return x
	}
	return strconv.Quote(fmt.Sprint(v))
}
