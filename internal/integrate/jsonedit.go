package integrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// このファイルは JSON を「テキストのまま」最小限に編集するための走査器を持つ。
//
// encoding/json で読み直して書き出すと、キーの順序（map は辞書順になる）・数値の表記・エスケープの形が
// 変わり、~/.claude.json のような他のプログラムが管理する大きなファイルに無関係な差分が出る。
// そこで、対象の値のバイト範囲だけを特定して置き換え、それ以外のバイトは 1 バイトも変えない。
// 編集後は encoding/json で前後を読み、意図した変更以外に意味の違いが無いことを確かめる（verifyJSONEdit）。

// jsonItem はオブジェクトのメンバー、または配列の要素。
type jsonItem struct {
	key      string // メンバーのキー（復号済み）。配列の要素では空
	start    int    // メンバー: キーの開始位置（"）。要素: 値の開始位置
	valStart int
	valEnd   int // 値の終端（排他的）
}

// jsonContainer はオブジェクトまたは配列。
type jsonContainer struct {
	start, end int // '{' / '[' の位置と、'}' / ']' の次の位置
	object     bool
	items      []jsonItem
}

var errJSONSyntax = errors.New("json: syntax error")

func skipWS(src []byte, i int) int {
	for i < len(src) {
		switch src[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// skipString は src[i] == '"' から文字列の次の位置を返す。
func skipString(src []byte, i int) (int, error) {
	if i >= len(src) || src[i] != '"' {
		return 0, fmt.Errorf("%w: string expected at %d", errJSONSyntax, i)
	}
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case '"':
			return j + 1, nil
		}
	}
	return 0, fmt.Errorf("%w: unterminated string at %d", errJSONSyntax, i)
}

// skipValue は src[i] から始まる値の次の位置を返す。
func skipValue(src []byte, i int) (int, error) {
	if i >= len(src) {
		return 0, fmt.Errorf("%w: value expected at end", errJSONSyntax)
	}
	switch src[i] {
	case '"':
		return skipString(src, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(src); j++ {
			switch src[j] {
			case '"':
				e, err := skipString(src, j)
				if err != nil {
					return 0, err
				}
				j = e - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1, nil
				}
			}
		}
		return 0, fmt.Errorf("%w: unterminated container at %d", errJSONSyntax, i)
	}
	j := i
	for j < len(src) {
		switch src[j] {
		case ',', '}', ']', ' ', '\t', '\r', '\n':
			if j == i {
				return 0, fmt.Errorf("%w: value expected at %d", errJSONSyntax, i)
			}
			return j, nil
		}
		j++
	}
	return j, nil
}

// parseContainer は src[i] の '{' または '[' を 1 階層だけ読む（子の値は範囲だけ記録する）。
func parseContainer(src []byte, i int) (jsonContainer, error) {
	i = skipWS(src, i)
	if i >= len(src) || (src[i] != '{' && src[i] != '[') {
		return jsonContainer{}, fmt.Errorf("%w: container expected at %d", errJSONSyntax, i)
	}
	c := jsonContainer{start: i, object: src[i] == '{'}
	closer := byte(']')
	if c.object {
		closer = '}'
	}
	j := skipWS(src, i+1)
	if j < len(src) && src[j] == closer {
		c.end = j + 1
		return c, nil
	}
	for {
		var it jsonItem
		j = skipWS(src, j)
		if c.object {
			ke, err := skipString(src, j)
			if err != nil {
				return c, err
			}
			if err := json.Unmarshal(src[j:ke], &it.key); err != nil {
				return c, fmt.Errorf("%w: bad key at %d", errJSONSyntax, j)
			}
			it.start = j
			j = skipWS(src, ke)
			if j >= len(src) || src[j] != ':' {
				return c, fmt.Errorf("%w: ':' expected at %d", errJSONSyntax, j)
			}
			j = skipWS(src, j+1)
		} else {
			it.start = j
		}
		ve, err := skipValue(src, j)
		if err != nil {
			return c, err
		}
		it.valStart, it.valEnd = j, ve
		c.items = append(c.items, it)
		j = skipWS(src, ve)
		if j >= len(src) {
			return c, fmt.Errorf("%w: unterminated container", errJSONSyntax)
		}
		if src[j] == ',' {
			j++
			continue
		}
		if src[j] == closer {
			c.end = j + 1
			return c, nil
		}
		return c, fmt.Errorf("%w: ',' or '%c' expected at %d", errJSONSyntax, closer, j)
	}
}

// member はオブジェクトのキーを引く（重複キーは最後のものを採る。encoding/json と同じ）。
func (c jsonContainer) member(key string) (jsonItem, int, bool) {
	idx := -1
	for i, it := range c.items {
		if it.key == key {
			idx = i
		}
	}
	if idx < 0 {
		return jsonItem{}, -1, false
	}
	return c.items[idx], idx, true
}

// lookupObject はトップレベルからキーをたどってオブジェクトを得る。
func lookupObject(src []byte, path ...string) (jsonContainer, error) {
	c, err := parseContainer(src, 0)
	if err != nil {
		return c, err
	}
	for _, k := range path {
		if !c.object {
			return c, fmt.Errorf("json: %q の親がオブジェクトではない", k)
		}
		it, _, ok := c.member(k)
		if !ok {
			return c, fmt.Errorf("json: キー %q が無い: %w", k, errNotFound)
		}
		c, err = parseContainer(src, it.valStart)
		if err != nil {
			return c, fmt.Errorf("json: %q: %w", k, err)
		}
	}
	return c, nil
}

var errNotFound = errors.New("not found")

// edit はバイト範囲の置き換え。
type edit struct {
	start, end int
	text       []byte
}

// applyEdits は重ならない複数の置き換えを適用する。
func applyEdits(src []byte, edits []edit) []byte {
	es := append([]edit(nil), edits...)
	sort.Slice(es, func(i, j int) bool { return es[i].start > es[j].start })
	out := append([]byte(nil), src...)
	for _, e := range es {
		var b []byte
		b = append(b, out[:e.start]...)
		b = append(b, e.text...)
		b = append(b, out[e.end:]...)
		out = b
	}
	return out
}

// lineIndent は pos を含む行の先頭の空白。
func lineIndent(src []byte, pos int) string {
	ls := bytes.LastIndexByte(src[:pos], '\n') + 1
	e := ls
	for e < len(src) && (src[e] == ' ' || src[e] == '\t') {
		e++
	}
	return string(src[ls:e])
}

// detectIndentUnit はファイルのインデントの単位（最初のインデントされた行の空白）を推定する。既定は 2 スペース。
func detectIndentUnit(src []byte) string {
	for _, line := range bytes.Split(src, []byte("\n"))[1:] {
		n := 0
		for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
			n++
		}
		if n > 0 && n < len(line) {
			return string(line[:n])
		}
	}
	return "  "
}

// encodeJSON は HTML エスケープをせずに JSON を書く（JavaScript の JSON.stringify に近い形）。
// indent が空なら 1 行。
func encodeJSON(v any, prefix, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent != "" {
		enc.SetIndent(prefix, indent)
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// isMultiline は範囲に改行を含むか。
func isMultiline(src []byte, start, end int) bool {
	return bytes.IndexByte(src[start:end], '\n') >= 0
}

// appendItemEdit は container の末尾に要素（object なら "key": value）を追加する編集を返す。
// value はインデント済みの JSON テキストを返す関数（prefix はその要素の行のインデント）。
func appendItemEdit(src []byte, c jsonContainer, key string, value func(prefix string) ([]byte, error), unit string) (edit, error) {
	keyText := []byte{}
	if c.object {
		k, err := encodeJSON(key, "", "")
		if err != nil {
			return edit{}, err
		}
		keyText = append(k, []byte(": ")...)
	}
	if len(c.items) == 0 {
		indent := lineIndent(src, c.start)
		inner := indent + unit
		v, err := value(inner)
		if err != nil {
			return edit{}, err
		}
		text := []byte("\n" + inner)
		text = append(text, keyText...)
		text = append(text, v...)
		text = append(text, []byte("\n"+indent)...)
		return edit{start: c.start + 1, end: c.end - 1, text: text}, nil
	}
	last := c.items[len(c.items)-1]
	if !isMultiline(src, c.start, last.start+1) {
		// 1 行の container: ", " で続ける。
		v, err := value("")
		if err != nil {
			return edit{}, err
		}
		v, _ = compactJSON(v)
		text := append([]byte(", "), keyText...)
		text = append(text, v...)
		return edit{start: last.valEnd, end: last.valEnd, text: text}, nil
	}
	indent := lineIndent(src, last.start)
	v, err := value(indent)
	if err != nil {
		return edit{}, err
	}
	text := []byte(",\n" + indent)
	text = append(text, keyText...)
	text = append(text, v...)
	return edit{start: last.valEnd, end: last.valEnd, text: text}, nil
}

// removeItemEdit は container の idx 番目の要素（メンバー）を区切りの "," ごと取り除く編集を返す。
func removeItemEdit(c jsonContainer, idx int) edit {
	switch {
	case len(c.items) == 1:
		return edit{start: c.start + 1, end: c.end - 1}
	case idx > 0:
		return edit{start: c.items[idx-1].valEnd, end: c.items[idx].valEnd}
	default:
		return edit{start: c.items[0].start, end: c.items[1].start}
	}
}

func compactJSON(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		return b, err
	}
	return buf.Bytes(), nil
}
