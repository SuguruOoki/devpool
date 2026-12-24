package integrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
)

// MCPServerName は devpool が包む MCP サーバーの名前。
const MCPServerName = "chrome-devtools"

// wrapArgs は devpool 経由で元の MCP サーバーを起動する引数を作る:
// devpool mcp chrome-devtools -- <元の command> <元の args...>
func wrapArgs(command string, args []string) []string {
	out := []string{"mcp", MCPServerName, "--", command}
	return append(out, args...)
}

// グローバル設定から起動するときだけ、登録外のリポジトリでは元の MCP に委譲する。
func globalMCPArgs(command string, args []string) []string {
	return append([]string{"mcp", MCPServerName, "--registered-only", "--", command}, args...)
}

// 旧版の統合と明示的な agent 起動の両方を認識し、二重に包まない。
func isWrapped(command string, args []string) bool {
	if len(args) < 4 || args[0] != "mcp" || args[1] != MCPServerName || !strings.HasPrefix(filepath.Base(command), "devpool") {
		return false
	}
	return args[2] == "--" || (len(args) >= 5 && args[2] == "--registered-only" && args[3] == "--")
}

func unwrapArgs(args []string) (string, []string) {
	i := 3
	if args[2] == "--registered-only" {
		i++
	}
	return args[i], append([]string(nil), args[i+1:]...)
}

func toAnySlice(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// decodeAny は数値を json.Number のまま読む（比較で値が丸められないように）。
func decodeAny(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// verifyJSONEdit は編集の前後を読み、before に mutate を適用したものと after が意味的に一致することを確かめる。
// テキスト編集が意図しない場所を壊していないことの保証に使う。
func verifyJSONEdit(before, after []byte, mutate func(root map[string]any) error) error {
	if !json.Valid(after) {
		return errors.New("編集後の JSON が不正（適用しない）")
	}
	b, err := decodeAny(before)
	if err != nil {
		return err
	}
	a, err := decodeAny(after)
	if err != nil {
		return err
	}
	root, ok := b.(map[string]any)
	if !ok {
		return errors.New("トップレベルがオブジェクトではない")
	}
	if err := mutate(root); err != nil {
		return err
	}
	if !reflect.DeepEqual(root, a) {
		return errors.New("編集が意図しない変更を含む（適用しない）")
	}
	return nil
}

func setMCPServer(root map[string]any, command string, args []string) error {
	ms, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return errors.New("mcpServers が無い")
	}
	srv, ok := ms[MCPServerName].(map[string]any)
	if !ok {
		return errors.New(MCPServerName + " が無い")
	}
	srv["command"] = command
	srv["args"] = toAnySlice(args)
	return nil
}

// ---- mcp-claude ----

type claudeMCPItem struct{}

func (claudeMCPItem) path(env Env) string { return filepath.Join(env.Home, ".claude.json") }

// claudeServerSpans は ~/.claude.json の mcpServers.chrome-devtools の command / args の範囲と値。
type claudeServerSpans struct {
	obj              jsonContainer
	cmdIt, argsIt    jsonItem
	hasArgs          bool
	command          string
	args             []string
	rawCmd, rawArgs  string
	argsMulti        bool
	argsPrefix, unit string
}

func locateClaudeServer(data []byte) (claudeServerSpans, error) {
	var s claudeServerSpans
	if !json.Valid(data) {
		return s, errors.New("~/.claude.json が JSON として不正")
	}
	obj, err := lookupObject(data, "mcpServers", MCPServerName)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return s, fmt.Errorf("~/.claude.json の mcpServers に %s が無い: %w", MCPServerName, errNotFound)
		}
		return s, err
	}
	if !obj.object {
		return s, fmt.Errorf("mcpServers.%s がオブジェクトではない", MCPServerName)
	}
	s.obj = obj
	var ok bool
	s.cmdIt, _, ok = obj.member("command")
	if !ok {
		return s, fmt.Errorf("mcpServers.%s に command が無い（stdio 以外の MCP サーバーは包めない）", MCPServerName)
	}
	s.rawCmd = string(data[s.cmdIt.valStart:s.cmdIt.valEnd])
	if err := json.Unmarshal([]byte(s.rawCmd), &s.command); err != nil {
		return s, fmt.Errorf("mcpServers.%s.command が文字列ではない", MCPServerName)
	}
	s.argsIt, _, s.hasArgs = obj.member("args")
	if s.hasArgs {
		s.rawArgs = string(data[s.argsIt.valStart:s.argsIt.valEnd])
		if err := json.Unmarshal([]byte(s.rawArgs), &s.args); err != nil {
			return s, fmt.Errorf("mcpServers.%s.args が文字列の配列ではない", MCPServerName)
		}
		s.argsPrefix = lineIndent(data, s.argsIt.start)
		s.argsMulti = isMultiline(data, s.argsIt.valStart, s.argsIt.valEnd) || (len(s.args) == 0 && isMultiline(data, obj.start, obj.end))
	} else {
		s.argsMulti = isMultiline(data, obj.start, obj.end)
	}
	s.unit = detectIndentUnit(data)
	return s, nil
}

// replaceClaudeServer は command / args を新しい値に置き換えたテキストと、置き換えたテキストを返す。
func replaceClaudeServer(data []byte, s claudeServerSpans, command string, args []string) ([]byte, string, string, error) {
	newCmd, err := encodeJSON(command, "", "")
	if err != nil {
		return nil, "", "", err
	}
	edits := []edit{{start: s.cmdIt.valStart, end: s.cmdIt.valEnd, text: newCmd}}
	var newArgs []byte
	if s.hasArgs {
		if s.argsMulti {
			newArgs, err = encodeJSON(args, s.argsPrefix, s.unit)
		} else {
			newArgs, err = encodeJSON(args, "", "")
		}
		if err != nil {
			return nil, "", "", err
		}
		edits = append(edits, edit{start: s.argsIt.valStart, end: s.argsIt.valEnd, text: newArgs})
	} else {
		e, err := appendItemEdit(data, s.obj, "args", func(prefix string) ([]byte, error) {
			if s.argsMulti {
				return encodeJSON(args, prefix, s.unit)
			}
			return encodeJSON(args, "", "")
		}, s.unit)
		if err != nil {
			return nil, "", "", err
		}
		edits = append(edits, e)
		newArgs = e.text
	}
	out := applyEdits(data, edits)
	if err := verifyJSONEdit(data, out, func(root map[string]any) error { return setMCPServer(root, command, args) }); err != nil {
		return nil, "", "", err
	}
	return out, string(newCmd), string(newArgs), nil
}

func (claudeMCPItem) compute(env Env, data []byte, exists bool) (computed, error) {
	if !exists {
		return computed{}, errors.New("~/.claude.json が無い")
	}
	s, err := locateClaudeServer(data)
	if err != nil {
		return computed{}, err
	}
	c := computed{scope: "fragment", scopeHash: sha256Hex(data[s.obj.start:s.obj.end])}
	if isWrapped(s.command, s.args) {
		c.already = true
		return c, nil
	}
	wrapped := globalMCPArgs(s.command, s.args)
	out, newCmd, newArgs, err := replaceClaudeServer(data, s, env.DevpoolBin, wrapped)
	if err != nil {
		return computed{}, err
	}
	c.newData = out
	c.fragments = map[string]Fragment{
		"command": {Original: s.rawCmd, Applied: newCmd},
		"args":    {Original: s.rawArgs, Applied: newArgs},
	}
	cmds, masked := claudeMCPCommands(data[s.obj.start:s.obj.end], env.DevpoolBin, wrapped)
	c.commands = cmds
	c.notes = []string{
		"ファイル全体ではなく mcpServers.chrome-devtools の command と args の値のテキストだけを置き換える（他のキーの順序・書式は 1 バイトも変えない）",
		"計画との照合は chrome-devtools エントリだけで行う（Claude Code は ~/.claude.json の他の部分を頻繁に書き換えるため）",
		"実行中の Claude Code がメモリ上の設定でファイルを書き戻すと、この変更が消える可能性がある。適用後に status で確認する。既に起動しているセッションには反映されない",
		"戻す場合: claude mcp remove -s user chrome-devtools のあと、元の内容で claude mcp add-json -s user chrome-devtools '<元の JSON>'（または devpool の revert）",
	}
	if masked {
		c.notes = append(c.notes, "同等の手作業のコマンドでは秘密情報らしい値を *** に置き換えて表示している。手作業で実行する場合は元の値に戻すこと")
	}
	return c, nil
}

// claudeMCPCommands は同じ変更を claude mcp で行うコマンド（テストでは実行しない）。
// 表示用なので、エントリの env / headers などの秘密情報らしい値は *** にする（2 つ目の値はマスクしたか）。
func claudeMCPCommands(rawEntry []byte, devpoolBin string, wrapped []string) ([]string, bool) {
	var entry map[string]any
	if err := json.Unmarshal(rawEntry, &entry); err != nil {
		return nil, false
	}
	entry["command"] = devpoolBin
	entry["args"] = wrapped
	shown, masked := maskSecretValues(entry)
	b, err := encodeJSON(shown, "", "")
	if err != nil {
		return nil, false
	}
	return []string{
		"claude mcp remove -s user " + MCPServerName,
		"claude mcp add-json -s user " + MCPServerName + " " + shellQuote(string(b)),
	}, masked
}

func (claudeMCPItem) inverse(env Env, data []byte, rec *Record) ([]byte, string, bool, error) {
	s, err := locateClaudeServer(data)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return data, MCPServerName + " が無いため何もしない", false, nil
		}
		return nil, "", false, err
	}
	if rec != nil && rec.Fragments != nil {
		fc, fa := rec.Fragments["command"], rec.Fragments["args"]
		if s.rawCmd == fc.Applied && s.hasArgs && s.rawArgs == fa.Applied && fa.Original != "" {
			out := applyEdits(data, []edit{
				{start: s.cmdIt.valStart, end: s.cmdIt.valEnd, text: []byte(fc.Original)},
				{start: s.argsIt.valStart, end: s.argsIt.valEnd, text: []byte(fa.Original)},
			})
			if !json.Valid(out) {
				return nil, "", false, errors.New("逆編集の結果が JSON として不正")
			}
			return out, "chrome-devtools の command / args を適用前のテキストに戻した", true, nil
		}
	}
	if !isWrapped(s.command, s.args) {
		return data, "chrome-devtools は devpool で包まれていない（既に戻っている）", false, nil
	}
	cmd, args := unwrapArgs(s.args)
	out, _, _, err := replaceClaudeServer(data, s, cmd, args)
	if err != nil {
		return nil, "", false, err
	}
	return out, "chrome-devtools の command / args が適用後に変わっていたため、devpool のラッパーだけを外した", true, nil
}

// ---- mcp-codex ----

type codexMCPItem struct{}

func (codexMCPItem) path(env Env) string { return filepath.Join(env.Home, ".codex", "config.toml") }

const codexSection = "mcp_servers." + MCPServerName

type codexServerSpans struct {
	cmdKV, argsKV tomlKV
	hasArgs       bool
	command       string
	args          []string
}

func locateCodexServer(src string) (codexServerSpans, error) {
	var s codexServerSpans
	sec, ok, err := findTOMLSection(src, codexSection)
	if err != nil {
		return s, err
	}
	if !ok {
		return s, fmt.Errorf("[%s] が無い（インラインテーブルやドット付きキーでの定義は未対応）: %w", codexSection, errNotFound)
	}
	s.cmdKV, ok = sec.get("command")
	if !ok {
		return s, fmt.Errorf("[%s] に command が無い", codexSection)
	}
	s.command, err = decodeTOMLString(src[s.cmdKV.valStart:s.cmdKV.valEnd])
	if err != nil {
		return s, fmt.Errorf("[%s].command: %w", codexSection, err)
	}
	s.argsKV, s.hasArgs = sec.get("args")
	if s.hasArgs {
		s.args, err = decodeTOMLStringArray(src[s.argsKV.valStart:s.argsKV.valEnd])
		if err != nil {
			return s, fmt.Errorf("[%s].args: %w", codexSection, err)
		}
	}
	return s, nil
}

func replaceCodexServer(src string, s codexServerSpans, command string, args []string) (string, string, string, error) {
	newCmd := tomlQuote(command)
	newArgs := tomlStringArray(args)
	edits := []edit{{start: s.cmdKV.valStart, end: s.cmdKV.valEnd, text: []byte(newCmd)}}
	argsText := newArgs
	if s.hasArgs {
		edits = append(edits, edit{start: s.argsKV.valStart, end: s.argsKV.valEnd, text: []byte(newArgs)})
	} else {
		ins := "args = " + newArgs + "\n"
		if s.cmdKV.lineEnd == len(src) && !strings.HasSuffix(src, "\n") {
			ins = "\n" + ins
		}
		edits = append(edits, edit{start: s.cmdKV.lineEnd, end: s.cmdKV.lineEnd, text: []byte(ins)})
		argsText = ins
	}
	out := string(applyEdits([]byte(src), edits))
	// 検証: 読み直して意図した値になっていること。
	chk, err := locateCodexServer(out)
	if err != nil {
		return "", "", "", fmt.Errorf("編集後の検証に失敗: %w", err)
	}
	if chk.command != command || !reflect.DeepEqual(chk.args, args) && !(len(chk.args) == 0 && len(args) == 0) {
		return "", "", "", errors.New("編集後の検証に失敗: command / args が意図した値ではない")
	}
	return out, newCmd, argsText, nil
}

func (codexMCPItem) compute(env Env, data []byte, exists bool) (computed, error) {
	if !exists {
		return computed{}, errors.New("~/.codex/config.toml が無い")
	}
	src := string(data)
	s, err := locateCodexServer(src)
	if err != nil {
		return computed{}, err
	}
	c := computed{scope: "file", scopeHash: sha256Hex(data)}
	if isWrapped(s.command, s.args) {
		c.already = true
		return c, nil
	}
	wrapped := globalMCPArgs(s.command, s.args)
	out, newCmd, newArgs, err := replaceCodexServer(src, s, env.DevpoolBin, wrapped)
	if err != nil {
		return computed{}, err
	}
	c.newData = []byte(out)
	orig := ""
	if s.hasArgs {
		orig = src[s.argsKV.valStart:s.argsKV.valEnd]
	}
	c.fragments = map[string]Fragment{
		"command": {Original: src[s.cmdKV.valStart:s.cmdKV.valEnd], Applied: newCmd},
		"args":    {Original: orig, Applied: newArgs},
	}
	c.notes = []string{
		"[mcp_servers.chrome-devtools] の command と args の値だけを置き換える（他の行・ツールごとの承認設定はバイト単位で変えない）",
		"実行中の Codex のセッションには反映されない。設定ファイルを変えたくない場合は devpool agent codex（-c で上書き）を使う",
	}
	return c, nil
}

func (codexMCPItem) inverse(env Env, data []byte, rec *Record) ([]byte, string, bool, error) {
	src := string(data)
	s, err := locateCodexServer(src)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return data, "[" + codexSection + "] が無いため何もしない", false, nil
		}
		return nil, "", false, err
	}
	if rec != nil && rec.Fragments != nil && s.hasArgs {
		fc, fa := rec.Fragments["command"], rec.Fragments["args"]
		if src[s.cmdKV.valStart:s.cmdKV.valEnd] == fc.Applied && src[s.argsKV.valStart:s.argsKV.valEnd] == fa.Applied && fa.Original != "" {
			out := applyEdits(data, []edit{
				{start: s.cmdKV.valStart, end: s.cmdKV.valEnd, text: []byte(fc.Original)},
				{start: s.argsKV.valStart, end: s.argsKV.valEnd, text: []byte(fa.Original)},
			})
			return out, "[" + codexSection + "] の command / args を適用前のテキストに戻した", true, nil
		}
	}
	if !isWrapped(s.command, s.args) {
		return data, "[" + codexSection + "] は devpool で包まれていない（既に戻っている）", false, nil
	}
	cmd, args := unwrapArgs(s.args)
	out, _, _, err := replaceCodexServer(src, s, cmd, args)
	if err != nil {
		return nil, "", false, err
	}
	return []byte(out), "[" + codexSection + "] の command / args が適用後に変わっていたため、devpool のラッパーだけを外した", true, nil
}
