package cdpproxy

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// CDP のエラーコード（Chrome の実装に合わせる）。
const (
	codeServerError    = -32000
	codeSessionUnknown = -32001
	codeInvalidRequest = -32600
	codeInvalidParams  = -32602
)

// 利用者に返すエラーメッセージ。
const (
	msgNotPermitted   = "not permitted through devpool proxy"
	msgTargetNotFound = "No target with given id found"
	msgSessionUnknown = "Session with given id not found."
	msgBrowserGone    = "browser is not available (devpool browser recycled or disconnected)"
	msgFlattenOnly    = "devpool proxy supports only flatten mode"
)

// clientMsg はクライアント（MCP サーバーなど）から届いたコマンド。
type clientMsg struct {
	ID        json.RawMessage `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId"`
}

// upMsg はブラウザから届いたメッセージ（応答またはイベント）。
type upMsg struct {
	ID        *int64          `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId"`
	Result    json.RawMessage `json:"result"`
	Error     json.RawMessage `json:"error"`
}

// targetInfo は Target.TargetInfo のうちプロキシが参照する項目。
type targetInfo struct {
	TargetID         string `json:"targetId"`
	Type             string `json:"type"`
	URL              string `json:"url"`
	BrowserContextID string `json:"browserContextId"`
}

// filterEntry は Target.TargetFilter の要素。
type filterEntry struct {
	Type    string `json:"type,omitempty"`
	Exclude bool   `json:"exclude,omitempty"`
}

// targetFilter は Chrome の TargetFilter と同じ規則で判定する：先頭から順に照合し、最初に一致した要素の
// exclude で決まる。どれにも一致しなければ対象外。
type targetFilter []filterEntry

// defaultFilter は filter 省略時に Chrome が仮定する値（browser と tab 以外すべて）。
var defaultFilter = targetFilter{{Type: "browser", Exclude: true}, {Type: "tab", Exclude: true}, {}}

func (f targetFilter) matches(typ string) bool {
	for _, e := range f {
		if e.Type == "" || e.Type == typ {
			return !e.Exclude
		}
	}
	return false
}

// parseFilter は params の filter を読む（省略時は既定値）。
func parseFilter(raw json.RawMessage) targetFilter {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return defaultFilter
	}
	var f targetFilter
	if err := json.Unmarshal(raw, &f); err != nil {
		return defaultFilter
	}
	if f == nil {
		f = targetFilter{}
	}
	return f
}

// paramsObject は params を項目ごとの生 JSON に分解する（省略時は空）。
func paramsObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return m, nil
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

func getString(m map[string]json.RawMessage, key string) string {
	raw, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func getBool(m map[string]json.RawMessage, key string) bool {
	raw, ok := m[key]
	if !ok {
		return false
	}
	var b bool
	_ = json.Unmarshal(raw, &b)
	return b
}

func getInt(m map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, false
	}
	return n, true
}

func setString(m map[string]json.RawMessage, key, val string) {
	b, _ := json.Marshal(val)
	m[key] = b
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

func writeJSONString(buf *bytes.Buffer, s string) {
	b, _ := json.Marshal(s)
	buf.Write(b)
}

// buildRequest は上流向けのコマンドを組み立てる。
func buildRequest(id int64, method, sessionID string, params json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.Grow(len(params) + len(method) + 64)
	buf.WriteString(`{"id":`)
	buf.WriteString(strconv.FormatInt(id, 10))
	buf.WriteString(`,"method":`)
	writeJSONString(&buf, method)
	if len(params) > 0 {
		buf.WriteString(`,"params":`)
		buf.Write(params)
	}
	if sessionID != "" {
		buf.WriteString(`,"sessionId":`)
		writeJSONString(&buf, sessionID)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// buildResponse はクライアント向けの成功応答を組み立てる（id はクライアントの元の値）。
func buildResponse(id json.RawMessage, sessionID string, result json.RawMessage) []byte {
	if len(result) == 0 {
		result = json.RawMessage("{}")
	}
	var buf bytes.Buffer
	buf.Grow(len(result) + 64)
	buf.WriteString(`{"id":`)
	buf.Write(id)
	buf.WriteString(`,"result":`)
	buf.Write(result)
	if sessionID != "" {
		buf.WriteString(`,"sessionId":`)
		writeJSONString(&buf, sessionID)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// buildErrorRaw はクライアント向けのエラー応答を組み立てる（errObj は {"code":..,"message":..}）。
func buildErrorRaw(id json.RawMessage, sessionID string, errObj json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"id":`)
	if len(id) == 0 {
		buf.WriteString("null")
	} else {
		buf.Write(id)
	}
	buf.WriteString(`,"error":`)
	buf.Write(errObj)
	if sessionID != "" {
		buf.WriteString(`,"sessionId":`)
		writeJSONString(&buf, sessionID)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func errObject(code int, message string) json.RawMessage {
	return mustJSON(struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{code, message})
}

// buildEvent はクライアント向けのイベントを組み立てる。
func buildEvent(method, sessionID string, params any) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"method":`)
	writeJSONString(&buf, method)
	buf.WriteString(`,"params":`)
	buf.Write(mustJSON(params))
	if sessionID != "" {
		buf.WriteString(`,"sessionId":`)
		writeJSONString(&buf, sessionID)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// upstreamError は上流が返した CDP エラー（生の error オブジェクトを保持する）。
type upstreamError struct {
	raw json.RawMessage
}

func (e *upstreamError) Error() string {
	var o struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(e.raw, &o)
	return "cdp error " + strconv.Itoa(o.Code) + ": " + o.Message
}

// proxyError はプロキシ自身が返す CDP エラー。
type proxyError struct {
	code    int
	message string
}

func (e *proxyError) Error() string { return e.message }

func errNotPermitted() *proxyError { return &proxyError{codeServerError, msgNotPermitted} }
func errTargetNotFound() *proxyError {
	return &proxyError{codeInvalidParams, msgTargetNotFound}
}
func errContextNotFound(id string) *proxyError {
	return &proxyError{codeInvalidParams, "Failed to find browser context with id " + id}
}
func errBrowserGone() *proxyError { return &proxyError{codeServerError, msgBrowserGone} }

// errorObjectFor は Go のエラーを CDP の error オブジェクトに変換する。
func errorObjectFor(err error) json.RawMessage {
	switch e := err.(type) {
	case *upstreamError:
		return e.raw
	case *proxyError:
		return errObject(e.code, e.message)
	default:
		return errObject(codeServerError, err.Error())
	}
}
