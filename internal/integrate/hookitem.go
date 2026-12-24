package integrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
)

// claude-hook: ~/.claude/settings.json の hooks.PreToolUse に devpool のフックを 1 つ追加する。
// 既存の要素（Orca などのフック）には触れず、配列の末尾に追加するだけ。

type claudeHookItem struct{}

func (claudeHookItem) path(env Env) string {
	return filepath.Join(env.Home, ".claude", "settings.json")
}

// HookTimeoutSeconds は追加するフックのタイムアウト。
const HookTimeoutSeconds = 10

type hookCommandEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

type hookMatcherEntry struct {
	Matcher string             `json:"matcher"`
	Hooks   []hookCommandEntry `json:"hooks"`
}

// HookCommand は settings.json に書くフックのコマンド。
func HookCommand(devpoolBin string) string {
	return shellQuote(devpoolBin) + " hook claude-pretooluse"
}

func hookEntryFor(cmd string) hookMatcherEntry {
	return hookMatcherEntry{Matcher: "Bash", Hooks: []hookCommandEntry{{Type: "command", Command: cmd, Timeout: HookTimeoutSeconds}}}
}

// entryHasCommand は PreToolUse の 1 要素が cmd を含むか。
func entryHasCommand(v any, cmd string) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	hs, ok := m["hooks"].([]any)
	if !ok {
		return false
	}
	for _, h := range hs {
		if hm, ok := h.(map[string]any); ok && hm["command"] == cmd {
			return true
		}
	}
	return false
}

func preToolUse(root map[string]any) []any {
	hooks, ok := root["hooks"].(map[string]any)
	if !ok {
		return nil
	}
	arr, _ := hooks["PreToolUse"].([]any)
	return arr
}

func hashOrAbsent(data []byte, exists bool) string {
	if !exists {
		return "absent"
	}
	return sha256Hex(data)
}

func (claudeHookItem) compute(env Env, data []byte, exists bool) (computed, error) {
	cmd := HookCommand(env.DevpoolBin)
	entry := hookEntryFor(cmd)
	c := computed{scope: "file", scopeHash: hashOrAbsent(data, exists), hookCommand: cmd}
	c.notes = []string{
		"hooks.PreToolUse の配列の末尾に 1 要素を追加するだけで、既存のフック（Orca など）には触れない",
		"フックの既定は advise（助言のみ）。コマンドを実際に devpool に回すのは PATH のシム、または rewrite モード（updatedInput）",
		"複数のフックが PreToolUse に応答したときの合成規則は未検証",
	}
	if !exists || len(bytes.TrimSpace(data)) == 0 {
		doc := struct {
			Hooks struct {
				PreToolUse []hookMatcherEntry `json:"PreToolUse"`
			} `json:"hooks"`
		}{}
		doc.Hooks.PreToolUse = []hookMatcherEntry{entry}
		b, err := encodeJSON(doc, "", "  ")
		if err != nil {
			return c, err
		}
		c.newData = append(b, '\n')
		c.createdKeys = []string{"hooks", "hooks.PreToolUse"}
		return c, nil
	}
	if !json.Valid(data) {
		return c, errors.New("~/.claude/settings.json が JSON として不正")
	}
	rootAny, err := decodeAny(data)
	if err != nil {
		return c, err
	}
	root, ok := rootAny.(map[string]any)
	if !ok {
		return c, errors.New("~/.claude/settings.json のトップレベルがオブジェクトではない")
	}
	for _, e := range preToolUse(root) {
		if entryHasCommand(e, cmd) {
			c.already = true
			return c, nil
		}
	}
	unit := detectIndentUnit(data)
	top, err := parseContainer(data, 0)
	if err != nil {
		return c, err
	}
	var e edit
	hooksIt, _, ok := top.member("hooks")
	switch {
	case !ok:
		e, err = appendItemEdit(data, top, "hooks", func(prefix string) ([]byte, error) {
			return encodeJSON(struct {
				PreToolUse []hookMatcherEntry `json:"PreToolUse"`
			}{[]hookMatcherEntry{entry}}, prefix, unit)
		}, unit)
		c.createdKeys = []string{"hooks", "hooks.PreToolUse"}
	default:
		hc, perr := parseContainer(data, hooksIt.valStart)
		if perr != nil {
			return c, perr
		}
		if !hc.object {
			return c, errors.New("hooks がオブジェクトではない")
		}
		ptu, _, has := hc.member("PreToolUse")
		if !has {
			e, err = appendItemEdit(data, hc, "PreToolUse", func(prefix string) ([]byte, error) {
				return encodeJSON([]hookMatcherEntry{entry}, prefix, unit)
			}, unit)
			c.createdKeys = []string{"hooks.PreToolUse"}
		} else {
			arr, perr := parseContainer(data, ptu.valStart)
			if perr != nil {
				return c, perr
			}
			if arr.object {
				return c, errors.New("hooks.PreToolUse が配列ではない")
			}
			e, err = appendItemEdit(data, arr, "", func(prefix string) ([]byte, error) {
				return encodeJSON(entry, prefix, unit)
			}, unit)
		}
	}
	if err != nil {
		return c, err
	}
	out := applyEdits(data, []edit{e})
	entryJSON, _ := json.Marshal(entry)
	entryAny, _ := decodeAny(entryJSON)
	if err := verifyJSONEdit(data, out, func(r map[string]any) error {
		hooks, ok := r["hooks"].(map[string]any)
		if !ok {
			hooks = map[string]any{}
			r["hooks"] = hooks
		}
		arr, _ := hooks["PreToolUse"].([]any)
		hooks["PreToolUse"] = append(arr, entryAny)
		return nil
	}); err != nil {
		return c, err
	}
	c.newData = out
	return c, nil
}

func (claudeHookItem) inverse(env Env, data []byte, rec *Record) ([]byte, string, bool, error) {
	cmd := HookCommand(env.DevpoolBin)
	var created []string
	if rec != nil {
		if rec.HookCommand != "" {
			cmd = rec.HookCommand
		}
		created = rec.CreatedKeys
	}
	if !json.Valid(data) {
		return nil, "", false, errors.New("~/.claude/settings.json が JSON として不正")
	}
	out := data
	removed := false
	for {
		top, err := parseContainer(out, 0)
		if err != nil {
			return nil, "", false, err
		}
		hooksIt, _, ok := top.member("hooks")
		if !ok {
			break
		}
		hc, err := parseContainer(out, hooksIt.valStart)
		if err != nil || !hc.object {
			break
		}
		ptu, _, ok := hc.member("PreToolUse")
		if !ok {
			break
		}
		arr, err := parseContainer(out, ptu.valStart)
		if err != nil || arr.object {
			break
		}
		idx := -1
		for i, it := range arr.items {
			v, err := decodeAny(out[it.valStart:it.valEnd])
			if err == nil && entryHasCommand(v, cmd) {
				idx = i
				break
			}
		}
		if idx < 0 {
			break
		}
		// 同じ要素（matcher）の hooks に利用者が別のフックを足していれば、devpool のフックだけを外す
		// （Claude Code の /hooks は同じ matcher の要素にフックを追加することがあるため、要素ごと消すと利用者のフックも消える）。
		if e, ok := removeOwnHookEdit(out, arr.items[idx], cmd); ok {
			out = applyEdits(out, []edit{e})
		} else {
			out = applyEdits(out, []edit{removeItemEdit(arr, idx)})
		}
		removed = true
	}
	if !removed {
		return data, "hooks.PreToolUse に devpool のフックが無い（既に戻っている）", false, nil
	}
	// devpool が新設したキーが空になったら取り除く。
	if contains(created, "hooks.PreToolUse") {
		if top, err := parseContainer(out, 0); err == nil {
			if hooksIt, _, ok := top.member("hooks"); ok {
				if hc, err := parseContainer(out, hooksIt.valStart); err == nil && hc.object {
					if ptu, i, ok := hc.member("PreToolUse"); ok {
						if arr, err := parseContainer(out, ptu.valStart); err == nil && !arr.object && len(arr.items) == 0 {
							out = applyEdits(out, []edit{removeItemEdit(hc, i)})
						}
					}
				}
			}
		}
	}
	if contains(created, "hooks") {
		if top, err := parseContainer(out, 0); err == nil {
			if hooksIt, i, ok := top.member("hooks"); ok {
				if hc, err := parseContainer(out, hooksIt.valStart); err == nil && hc.object && len(hc.items) == 0 {
					out = applyEdits(out, []edit{removeItemEdit(top, i)})
				}
			}
		}
	}
	if !json.Valid(out) {
		return nil, "", false, errors.New("逆編集の結果が JSON として不正")
	}
	return out, "hooks.PreToolUse から devpool のフックを外した", true, nil
}

// removeOwnHookEdit は PreToolUse の 1 要素 entry の hooks 配列に cmd 以外のフックもあるとき、
// cmd のフック 1 つだけを取り除く編集を返す。cmd のフックしか無い（要素ごと消してよい）ときは ok=false。
func removeOwnHookEdit(src []byte, entry jsonItem, cmd string) (edit, bool) {
	obj, err := parseContainer(src, entry.valStart)
	if err != nil || !obj.object {
		return edit{}, false
	}
	hooksIt, _, ok := obj.member("hooks")
	if !ok {
		return edit{}, false
	}
	arr, err := parseContainer(src, hooksIt.valStart)
	if err != nil || arr.object || len(arr.items) < 2 {
		return edit{}, false
	}
	own, others := -1, 0
	for i, it := range arr.items {
		v, err := decodeAny(src[it.valStart:it.valEnd])
		if m, isObj := v.(map[string]any); err == nil && isObj && m["command"] == cmd {
			if own < 0 {
				own = i
			}
			continue
		}
		others++
	}
	if own < 0 || others == 0 {
		return edit{}, false
	}
	return removeItemEdit(arr, own), true
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
