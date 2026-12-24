package yamlite

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// SetNumber は section.key の数値だけを更新する。全体を Marshal し直すと
// コメントや未知のキーが失われるため、該当箇所だけを置き換え、再解析して照合する。
func SetNumber(src []byte, section, key string, value float64) ([]byte, error) {
	return setValue(src, section, key, strconv.FormatFloat(value, 'f', -1, 64))
}

// SetAuto keeps comments and the rest of the document byte-for-byte.
func SetAuto(src []byte, section, key string) ([]byte, error) {
	return setValue(src, section, key, "auto")
}

func setValue(src []byte, section, key, num string) ([]byte, error) {
	v, err := Parse(string(src))
	if err != nil {
		return nil, err
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("設定の最上位にはマップが必要です")
	}
	if root[section] == nil {
		root[section] = map[string]any{}
	}
	group, ok := root[section].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s はマップで指定してください", section)
	}
	group[key] = scalar(num)
	edited, err := editNumber(string(src), section, key, num)
	if err != nil {
		return nil, err
	}
	got, err := Parse(edited)
	if err != nil || !reflect.DeepEqual(got, root) {
		return nil, fmt.Errorf("%s.%s だけを安全に更新できません。設定ファイルの書式を確認してください", section, key)
	}
	return []byte(edited), nil
}

func editNumber(src, section, key, num string) (string, error) {
	nl := "\n"
	if strings.Contains(src, "\r\n") {
		nl = "\r\n"
	}
	root, header, child := -1, -1, -1
	offset := 0
	for line := range strings.SplitAfterSeq(src, "\n") {
		start := offset
		offset += len(line)
		body := strings.TrimRight(line, " \t\r\n")
		indent := len(body) - len(strings.TrimLeft(body, " "))
		code := strings.TrimRight(stripComment(body[indent:]), " \t")
		if code == "" || code == "---" {
			continue
		}
		if root < 0 {
			root = indent
		}
		k, rest, ok := splitKey(code)
		end := start + indent + len(code)
		if header < 0 {
			if !ok || indent != root || k != section {
				continue
			}
			if strings.HasPrefix(rest, "{") {
				m, err := editFlowNumber(rest, key, num)
				if err != nil {
					return "", err
				}
				return src[:end-len(rest)] + m + src[end:], nil
			}
			if rest != "" { // null のセクションを空のブロックにする
				src = src[:end-len(rest)] + src[end:]
				header = offset - len(rest)
				break
			}
			header = offset
			continue
		}
		if indent <= root {
			break
		}
		if child < 0 {
			child = indent
		}
		if ok && indent == child && k == key {
			if rest == "" {
				num = " " + num
			}
			return src[:end-len(rest)] + num + src[end:], nil
		}
	}
	if header < 0 {
		if src != "" && !strings.HasSuffix(src, "\n") {
			src += nl
		}
		root = max(root, 0)
		src += strings.Repeat(" ", root) + quoteKey(section) + ":" + nl
		header = len(src)
	}
	if child < 0 {
		child = root + 2
	}
	add := strings.Repeat(" ", child) + quoteKey(key) + ": " + num + nl
	if !strings.HasSuffix(src[:header], "\n") {
		add = nl + add
	}
	return src[:header] + add + src[header:], nil
}

// フロー形式でも他のキーの順序や引用符はそのままにする。s は Parse 済み。
func editFlowNumber(s, key, num string) (string, error) {
	f := flowParser{s: s, i: 1}
	start, end := -1, -1
	for {
		f.ws()
		if f.i >= len(s) || s[f.i] == '}' {
			break
		}
		k, err := f.atom(":")
		if err != nil {
			return "", err
		}
		f.ws()
		f.i++ // ':'
		f.ws()
		pos := f.i
		if _, err := f.value(); err != nil {
			return "", err
		}
		if k == key {
			if start >= 0 {
				return "", fmt.Errorf("%s が重複しています", key)
			}
			start, end = pos, len(strings.TrimRight(s[:f.i], " "))
		}
		f.ws()
		if f.i < len(s) && s[f.i] == ',' {
			f.i++
		}
	}
	if start >= 0 {
		return s[:start] + num + s[end:], nil
	}
	sep := ", "
	if strings.TrimSpace(s[1:len(s)-1]) == "" {
		sep = ""
	}
	return "{" + quoteKey(key) + ": " + num + sep + s[1:], nil
}
