package integrate

import (
	"encoding/json"
	"path/filepath"
	"strings"
)

// HookMode は Claude Code の PreToolUse フックの動作。
//
// どちらが実際にコマンドを「制御」するか:
//   - PATH のシム（devpool agent が PATH に足す、またはグローバル連携 の pnpm-shim）: エージェントのシェルで実行される pnpm を
//     確実に devpool に回す。主たる制御手段。
//   - rewrite（updatedInput）: Claude Code がフックの書き換えを適用すれば、そのコマンドは devpool run 経由で実行される（制御）。
//     ただし PreToolUse に他のフック（Orca など）も応答したときの合成規則は未検証。
//   - advise（既定）: additionalContext でエージェントに助言するだけ。コマンドはそのまま実行される（プロンプトによる誘導のみ）。
type HookMode string

const (
	HookAdvise  HookMode = "advise"
	HookRewrite HookMode = "rewrite"
)

// HookOptions は ClaudePreToolUseWith の設定。
type HookOptions struct {
	Mode HookMode
	// ShimActive は PATH のシムが有効か（助言の文面を変える）。
	ShimActive bool
	// DevpoolCommand は書き換え・助言に使う devpool のコマンド（既定 "devpool"）。
	DevpoolCommand string
	// Home は cd ~ の解決に使う（空なら ~ を含む cd の後は作業ディレクトリを不明として扱う）。
	Home string
}

// ClassifyFunc は pnpm のコマンド（"pnpm ..." の文字列）と作業ディレクトリから、devpool に回すべきかを判定する。
// 文字列を argv に戻すには ShellWords を使う。
type ClassifyFunc func(cmd, cwd string) (route bool, kind string)

type hookInput struct {
	SessionID     string         `json:"session_id"`
	Cwd           string         `json:"cwd"`
	HookEventName string         `json:"hook_event_name"`
	ToolName      string         `json:"tool_name"`
	ToolInput     map[string]any `json:"tool_input"`
}

type hookSpecific struct {
	HookEventName            string         `json:"hookEventName"`
	PermissionDecision       string         `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string         `json:"permissionDecisionReason,omitempty"`
	UpdatedInput             map[string]any `json:"updatedInput,omitempty"`
	AdditionalContext        string         `json:"additionalContext,omitempty"`
}

type hookOutput struct {
	HookSpecificOutput *hookSpecific `json:"hookSpecificOutput,omitempty"`
}

// ClaudePreToolUse は advise モードの ClaudePreToolUseWith。
func ClaudePreToolUse(input []byte, classify func(cmd, cwd string) (route bool, kind string)) (output []byte, exitCode int) {
	return ClaudePreToolUseWith(input, HookOptions{Mode: HookAdvise}, classify)
}

// ClaudePreToolUseWith は Claude Code の PreToolUse フックの入力 JSON を受け取り、出力 JSON と終了コードを返す。
//
// Bash ツールのコマンドを字句解析し、先頭の語が pnpm のセグメント（先頭の環境変数代入・env / command / time、
// 直前の "cd x &&" を考慮）を classify に渡す。devpool に回すべきものがあれば:
//   - advise: {"hookSpecificOutput":{"hookEventName":"PreToolUse","additionalContext":"..."}} を返す（コマンドは変えない）
//   - rewrite: pnpm の語の直前に "devpool run --from-hook -- " を挿入したコマンドを updatedInput で返し、permissionDecision は allow。
//     allow は利用者の権限確認を省くため、書き換えるのは次をすべて満たすときに限る（満たさなければ advise にする）:
//     devpool に回す pnpm がちょうど 1 つ、コマンド置換・サブシェル・ヒアドキュメント・バックグラウンド実行が無い、
//     他のセグメントは cd / tail / head / grep などの読み取り専用の決まったコマンドだけ、リダイレクトは 2>&1 と /dev/null だけ。
//
// どの場合も終了コードは 0（拒否はしない）。入力が読めない・対象外なら "{}" を返す。
func ClaudePreToolUseWith(input []byte, opt HookOptions, classify func(cmd, cwd string) (route bool, kind string)) (output []byte, exitCode int) {
	empty := []byte("{}\n")
	var in hookInput
	if err := json.Unmarshal(input, &in); err != nil || in.ToolName != "Bash" || classify == nil {
		return empty, 0
	}
	command, _ := in.ToolInput["command"].(string)
	if strings.TrimSpace(command) == "" {
		return empty, 0
	}
	dp := opt.DevpoolCommand
	if dp == "" {
		dp = "devpool"
	}
	segs, ok := lexShell(command)
	if !ok {
		return empty, 0
	}
	type match struct {
		seg, word int
		kind      string
		text      string // classify に渡した正規化済みのコマンド（引用し直したもの）
		src       string // 元のコマンド文字列のうち pnpm の語から最後の語まで（変数展開や引用をそのまま保つ）
	}
	var routed []match
	cwd, cwdKnown := in.Cwd, in.Cwd != ""
	for si, seg := range segs {
		j := commandWordIndex(seg.words)
		if j < 0 {
			continue
		}
		w0 := seg.words[j].text
		if w0 == "cd" && !seg.words[j].quoted {
			// cd はシェルの状態を変える。&& / ; でつながる後続にだけ効く（パイプの中では効かない）。
			if seg.opAfter == "|" || seg.opBefore == "|" {
				continue
			}
			cwd, cwdKnown = applyCd(cwd, cwdKnown, seg.words[j+1:], opt.Home)
			continue
		}
		if w0 == dp || filepath.Base(w0) == "devpool" {
			return empty, 0 // 既に devpool 経由
		}
		if w0 != "pnpm" && !strings.HasSuffix(w0, "/pnpm") {
			continue
		}
		parts := make([]string, 0, len(seg.words)-j)
		parts = append(parts, "pnpm")
		for _, w := range seg.words[j+1:] {
			parts = append(parts, shellQuote(w.text))
		}
		text := strings.Join(parts, " ")
		useCwd := cwd
		if !cwdKnown {
			useCwd = in.Cwd
		}
		if route, kind := classify(text, useCwd); route {
			last := seg.words[len(seg.words)-1]
			routed = append(routed, match{seg: si, word: j, kind: kind, text: text, src: command[seg.words[j].start:last.end]})
		}
	}
	if len(routed) == 0 {
		return empty, 0
	}
	// コマンドに埋め込む devpool は引用する（絶対パスに空白などが含まれても壊れない・別のコマンドにならないように）。
	dpq := shellQuote(dp)

	if opt.Mode == HookRewrite && len(routed) == 1 && rewriteSafe(segs, routed[0].seg) {
		m := routed[0]
		pos := segs[m.seg].words[m.word].start
		rewritten := command[:pos] + dpq + " run --from-hook -- " + command[pos:]
		upd := map[string]any{}
		for k, v := range in.ToolInput {
			upd[k] = v
		}
		upd["command"] = rewritten
		out := hookOutput{HookSpecificOutput: &hookSpecific{
			HookEventName:            "PreToolUse",
			PermissionDecision:       "allow",
			PermissionDecisionReason: "devpool: 重い処理（" + m.kind + "）を資源管理付きで実行するため devpool run 経由に書き換えた",
			UpdatedInput:             upd,
		}}
		return marshalHook(out), 0
	}

	var kinds []string
	for _, m := range routed {
		kinds = append(kinds, m.kind)
	}
	var msg string
	if opt.ShimActive {
		msg = "devpool: このコマンドの pnpm（" + strings.Join(kinds, ", ") + "）は devpool のシムが資源管理付きで実行します。" +
			"ジョブ ID が表示されたら `" + dpq + " result <id> --wait` で結果を待ち、同じコマンドを重ねて起動しないでください。"
	} else {
		// 提案するコマンドは元のテキストを使う（引用し直すと $VAR などの展開が変わり、別の意味のコマンドになる）。
		msg = "devpool: `" + routed[0].src + "` は重い処理（" + strings.Join(kinds, ", ") + "）です。" +
			"並行して動く他のエージェントとメモリを取り合わないよう `" + dpq + " run -- " + routed[0].src + "` で実行し、" +
			"`" + dpq + " result <id> --wait` で結果を待ってください。"
	}
	out := hookOutput{HookSpecificOutput: &hookSpecific{HookEventName: "PreToolUse", AdditionalContext: msg}}
	return marshalHook(out), 0
}

func marshalHook(o hookOutput) []byte {
	b, err := encodeJSON(o, "", "")
	if err != nil {
		return []byte("{}\n")
	}
	return append(b, '\n')
}

// commandWordIndex は先頭の環境変数代入と env / command / exec / time を飛ばしたコマンドの語の位置。
func commandWordIndex(words []shWord) int {
	j := 0
	for j < len(words) {
		w := words[j]
		if !w.quoted && isAssignmentWord(w.text) {
			j++
			continue
		}
		switch w.text {
		case "env", "command", "exec", "time", "nohup":
			if w.quoted {
				return j
			}
			j++
			// env / command のオプション（-i など）は解釈しない。
			if j < len(words) && strings.HasPrefix(words[j].text, "-") {
				return -1
			}
			continue
		}
		return j
	}
	return -1
}

func isAssignmentWord(s string) bool {
	i := strings.IndexByte(s, '=')
	if i <= 0 {
		return false
	}
	for k, r := range s[:i] {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || k > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// applyCd は cd の後の作業ディレクトリ。分からなければ known=false。
func applyCd(cwd string, known bool, args []shWord, home string) (string, bool) {
	var target string
	for _, a := range args {
		if a.text == "-P" || a.text == "-L" || a.text == "--" {
			continue
		}
		target = a.text
		break
	}
	switch {
	case target == "" || target == "~":
		if home == "" {
			return cwd, false
		}
		return home, true
	case target == "-" || strings.ContainsAny(target, "$`*?"):
		return cwd, false
	case strings.HasPrefix(target, "~/"):
		if home == "" {
			return cwd, false
		}
		return filepath.Join(home, target[2:]), true
	case filepath.IsAbs(target):
		return filepath.Clean(target), true
	}
	if !known || cwd == "" {
		return cwd, false
	}
	return filepath.Join(cwd, target), true
}

// rewriteSafeCommands は書き換え（allow）を許す、pnpm 以外のセグメントのコマンド。
// allow は利用者の権限確認を省くため、引数によってファイルを書く・他のプログラムを起動するコマンドは入れない
// （uniq IN OUT は OUT を上書きし、sort は -o / --output で書き込み、--compress-program で任意のプログラムを起動する）。
var rewriteSafeCommands = map[string]bool{
	"cd": true, "tail": true, "head": true, "grep": true, "wc": true,
	"echo": true, "printf": true, "true": true, "tr": true, "cut": true,
}

var rewriteSafeRedirs = map[string]bool{
	"2>&1": true, "1>&2": true, ">&2": true, ">/dev/null": true, "1>/dev/null": true, "2>/dev/null": true, "&>/dev/null": true,
}

func rewriteSafe(segs []shSegment, target int) bool {
	for i, s := range segs {
		if s.complex || s.opAfter == "&" {
			return false
		}
		for _, r := range s.redirs {
			if !rewriteSafeRedirs[r] {
				return false
			}
		}
		if i == target {
			switch s.opBefore {
			case "", "&&", ";":
			default:
				return false
			}
			continue
		}
		j := commandWordIndex(s.words)
		if j < 0 {
			if len(s.words) == 0 && len(s.redirs) == 0 {
				continue
			}
			return false
		}
		if j > 0 || !rewriteSafeCommands[s.words[j].text] || s.words[j].quoted {
			return false
		}
	}
	return true
}
