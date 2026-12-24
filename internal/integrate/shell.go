package integrate

import (
	"errors"
	"strings"
)

// このファイルは Bash ツールのコマンド文字列を、フックの判定に必要な範囲で字句解析する。
// 完全な POSIX シェルの解析器ではない。分からない構文（コマンド置換・サブシェル・ヒアドキュメントなど）は
// complex として印を付け、書き換え（rewrite）の対象から外す。

type shWord struct {
	text       string // 引用を外した値
	start, end int    // 元の文字列での範囲
	quoted     bool   // 一部でも引用されているか
}

type shSegment struct {
	words    []shWord
	redirs   []string // "2>&1"、">/dev/null" など（元のテキスト）
	opAfter  string   // 後続の演算子: "&&" "||" ";" "|" "&" ""（末尾）
	opBefore string
	complex  bool
}

// lexShell はコマンド文字列をセグメント（演算子で区切られた単純コマンド）に分ける。
func lexShell(cmd string) ([]shSegment, bool) {
	var segs []shSegment
	cur := shSegment{}
	complexAll := false
	var w strings.Builder
	inWord := false
	wordStart := 0
	quoted := false
	flushWord := func(end int) {
		if inWord {
			cur.words = append(cur.words, shWord{text: w.String(), start: wordStart, end: end, quoted: quoted})
		}
		w.Reset()
		inWord, quoted = false, false
	}
	startWord := func(i int) {
		if !inWord {
			inWord, wordStart = true, i
		}
	}
	endSeg := func(op string) {
		cur.opAfter = op
		segs = append(segs, cur)
		cur = shSegment{opBefore: op}
	}
	i := 0
	for i < len(cmd) {
		c := cmd[i]
		switch {
		case c == ' ' || c == '\t':
			flushWord(i)
			i++
		case c == '\n':
			flushWord(i)
			endSeg(";")
			i++
		case c == '#' && !inWord:
			for i < len(cmd) && cmd[i] != '\n' {
				i++
			}
		case c == '\\' && i+1 < len(cmd) && cmd[i+1] == '\n':
			// 行の継続: "\" と改行を取り除く。語を区切らず、新しい語も始めない
			// （語の途中なら前後をつなぐ。空の語を作ると '' という引数に化けて意味が変わる）。
			i += 2
		case c == '\\':
			startWord(i)
			if i+1 < len(cmd) {
				w.WriteByte(cmd[i+1])
				quoted = true
				i += 2
			} else {
				i++
			}
		case c == '\'':
			startWord(i)
			quoted = true
			e := strings.IndexByte(cmd[i+1:], '\'')
			if e < 0 {
				return segs, false
			}
			w.WriteString(cmd[i+1 : i+1+e])
			i += e + 2
		case c == '"':
			startWord(i)
			quoted = true
			j := i + 1
			for j < len(cmd) && cmd[j] != '"' {
				switch {
				case cmd[j] == '\\' && j+1 < len(cmd) && strings.IndexByte("\"\\$`\n", cmd[j+1]) >= 0:
					if cmd[j+1] != '\n' {
						w.WriteByte(cmd[j+1])
					}
					j += 2
				case cmd[j] == '`' || (cmd[j] == '$' && j+1 < len(cmd) && cmd[j+1] == '('):
					cur.complex = true
					w.WriteByte(cmd[j])
					j++
				default:
					w.WriteByte(cmd[j])
					j++
				}
			}
			if j >= len(cmd) {
				return segs, false
			}
			i = j + 1
		case c == '$' && i+1 < len(cmd) && cmd[i+1] == '(':
			// コマンド置換・算術展開: 対応する ) まで読み飛ばす。
			startWord(i)
			cur.complex = true
			e, ok := skipParens(cmd, i+1)
			if !ok {
				return segs, false
			}
			w.WriteString(cmd[i:e])
			i = e
		case c == '`':
			startWord(i)
			cur.complex = true
			e := strings.IndexByte(cmd[i+1:], '`')
			if e < 0 {
				return segs, false
			}
			w.WriteString(cmd[i : i+e+2])
			i += e + 2
		case c == '(' || c == ')' || c == '{' && !inWord && (i+1 >= len(cmd) || cmd[i+1] == ' '):
			flushWord(i)
			cur.complex = true
			complexAll = true
			i++
		case c == '&' && i+1 < len(cmd) && cmd[i+1] == '&':
			flushWord(i)
			endSeg("&&")
			i += 2
		case c == '|' && i+1 < len(cmd) && cmd[i+1] == '|':
			flushWord(i)
			endSeg("||")
			i += 2
		case c == '|':
			flushWord(i)
			endSeg("|")
			i++
			if i < len(cmd) && cmd[i] == '&' {
				i++
			}
		case c == ';':
			flushWord(i)
			endSeg(";")
			i++
		case c == '&' && i+1 < len(cmd) && cmd[i+1] == '>':
			// &>file / &>>file
			flushWord(i)
			j := i + 2
			if j < len(cmd) && cmd[j] == '>' {
				j++
			}
			e := redirTargetEnd(cmd, j)
			cur.redirs = append(cur.redirs, strings.ReplaceAll(cmd[i:e], " ", ""))
			i = e
		case c == '&':
			flushWord(i)
			endSeg("&")
			i++
		case c == '<' || c == '>':
			// 直前の語が数字だけならファイル記述子（2>&1 の 2）。
			start := i
			if inWord && isDigits(w.String()) && !quoted {
				start = wordStart
				w.Reset()
				inWord = false
			} else {
				flushWord(i)
			}
			j := i + 1
			if c == '<' && j < len(cmd) && cmd[j] == '<' {
				cur.complex = true // ヒアドキュメント
				complexAll = true
			}
			for j < len(cmd) && (cmd[j] == '>' || cmd[j] == '<' || cmd[j] == '|') {
				j++
			}
			if j < len(cmd) && cmd[j] == '&' {
				j++
				for j < len(cmd) && (cmd[j] >= '0' && cmd[j] <= '9' || cmd[j] == '-') {
					j++
				}
				cur.redirs = append(cur.redirs, cmd[start:j])
				i = j
				continue
			}
			e := redirTargetEnd(cmd, j)
			cur.redirs = append(cur.redirs, strings.ReplaceAll(cmd[start:e], " ", ""))
			i = e
		default:
			startWord(i)
			w.WriteByte(c)
			i++
		}
	}
	flushWord(len(cmd))
	if len(cur.words) > 0 || len(cur.redirs) > 0 || len(segs) == 0 {
		cur.opAfter = ""
		segs = append(segs, cur)
	}
	if complexAll {
		for k := range segs {
			segs[k].complex = true
		}
	}
	return segs, true
}

// redirTargetEnd はリダイレクト先の語の終わり（前の空白は飛ばす）。
func redirTargetEnd(cmd string, j int) int {
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		j++
	}
	for j < len(cmd) && strings.IndexByte(" \t\n;&|<>()", cmd[j]) < 0 {
		j++
	}
	return j
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// skipParens は cmd[i] == '(' から対応する ')' の次の位置を返す（引用を考慮）。
func skipParens(cmd string, i int) (int, bool) {
	depth := 0
	for j := i; j < len(cmd); j++ {
		switch cmd[j] {
		case '\\':
			j++
		case '\'':
			e := strings.IndexByte(cmd[j+1:], '\'')
			if e < 0 {
				return 0, false
			}
			j += e + 1
		case '"':
			for j++; j < len(cmd) && cmd[j] != '"'; j++ {
				if cmd[j] == '\\' {
					j++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return j + 1, true
			}
		}
	}
	return 0, false
}

// ShellWords はコマンド文字列を語に分ける（引用・エスケープを外す）。
// 演算子（&& | ; など）・リダイレクト・コマンド置換を含む場合はエラー。
// フックの classify 関数が受け取った pnpm のコマンドを argv に戻すのに使う。
func ShellWords(cmd string) ([]string, error) {
	segs, ok := lexShell(cmd)
	if !ok {
		return nil, errors.New("引用が閉じていない")
	}
	if len(segs) != 1 || segs[0].complex || len(segs[0].redirs) > 0 {
		return nil, errors.New("単純なコマンドではない")
	}
	out := make([]string, 0, len(segs[0].words))
	for _, w := range segs[0].words {
		out = append(out, w.text)
	}
	return out, nil
}
