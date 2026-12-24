package cdpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/wsock"
)

// fakeChrome は Chrome の Target ドメインの振る舞いを最小限まねる上流（単体テスト用）。
// tab とその子の page を組で作り、flatten の自動アタッチ・discover を再現する。
type fakeChrome struct {
	mu       sync.Mutex
	subs     map[int]func([]byte)
	nextSub  int
	inbox    chan []byte
	done     chan struct{}
	doneOnce sync.Once

	defaultCtx  string
	contexts    map[string]bool
	targets     map[string]*fakeTarget
	order       []string
	sessions    map[string]*fakeSession
	discover    bool
	autoAttach  bool
	waitOnStart bool
	autoFilter  targetFilter
	seq         int
	cookies     map[string][]string // ctx → cookie 名
	recv        []fakeRecv
	failCreate  bool
}

type fakeTarget struct {
	id, typ, ctx, url, parent string
}

type fakeSession struct {
	id, targetID, parent string
}

type fakeRecv struct {
	ID        int64
	Method    string
	SessionID string
	Params    map[string]json.RawMessage
}

// fakeInstances は fake ごとに id の番号帯を分けるための通し番号。
var fakeInstances atomic.Int32

func newFakeChrome() *fakeChrome {
	f := &fakeChrome{
		seq:        int(fakeInstances.Add(1)) * 1000,
		subs:       map[int]func([]byte){},
		inbox:      make(chan []byte, 1024),
		done:       make(chan struct{}),
		defaultCtx: "CTX-DEFAULT",
		contexts:   map[string]bool{},
		targets:    map[string]*fakeTarget{},
		sessions:   map[string]*fakeSession{},
		cookies:    map[string][]string{},
	}
	// 起動直後の about:blank（既定コンテキスト、誰の所有でもない）。
	f.newTabLocked(f.defaultCtx, "about:blank")
	go f.loop()
	return f
}

func (f *fakeChrome) Send(msg []byte) error {
	b := append([]byte(nil), msg...)
	select {
	case <-f.done:
		return errors.New("fake: closed")
	case f.inbox <- b:
		return nil
	}
}

func (f *fakeChrome) Subscribe(fn func([]byte)) func() {
	f.mu.Lock()
	id := f.nextSub
	f.nextSub++
	f.subs[id] = fn
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		delete(f.subs, id)
		f.mu.Unlock()
	}
}

func (f *fakeChrome) Done() <-chan struct{} { return f.done }

// kill はブラウザのクラッシュを模す。
func (f *fakeChrome) kill() { f.doneOnce.Do(func() { close(f.done) }) }

// emitRaw は任意のメッセージを上流から流す（daemon 自身の応答やブラウザレベルのイベントの模擬）。
func (f *fakeChrome) emitRaw(v any) {
	f.inbox <- append([]byte("\x00EMIT"), mustJSON(v)...)
}

func (f *fakeChrome) loop() {
	for {
		select {
		case <-f.done:
			return
		case msg := <-f.inbox:
			if len(msg) > 5 && string(msg[:5]) == "\x00EMIT" {
				f.mu.Lock()
				out := [][]byte{msg[5:]}
				f.mu.Unlock()
				f.deliver(out)
				continue
			}
			f.mu.Lock()
			out := f.handleLocked(msg)
			f.mu.Unlock()
			f.deliver(out)
		}
	}
}

func (f *fakeChrome) deliver(out [][]byte) {
	f.mu.Lock()
	var subs []func([]byte)
	keys := make([]int, 0, len(f.subs))
	for k := range f.subs {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		subs = append(subs, f.subs[k])
	}
	f.mu.Unlock()
	for _, m := range out {
		for _, s := range subs {
			s(m)
		}
	}
}

func (f *fakeChrome) received() []fakeRecv {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRecv(nil), f.recv...)
}

func (f *fakeChrome) countMethod(method string) int {
	n := 0
	for _, r := range f.received() {
		if r.Method == method {
			n++
		}
	}
	return n
}

func (f *fakeChrome) infoLocked(t *fakeTarget) map[string]any {
	return map[string]any{"targetId": t.id, "type": t.typ, "title": t.url, "url": t.url,
		"attached": false, "canAccessOpener": false, "browserContextId": t.ctx}
}

func ev(method, sessionID string, params any) []byte {
	return buildEvent(method, sessionID, params)
}

func (f *fakeChrome) newTabLocked(ctx, url string) (*fakeTarget, *fakeTarget) {
	f.seq++
	tab := &fakeTarget{id: fmt.Sprintf("TAB-%d", f.seq), typ: "tab", ctx: ctx, url: url}
	page := &fakeTarget{id: fmt.Sprintf("PAGE-%d", f.seq), typ: "page", ctx: ctx, url: url, parent: tab.id}
	f.targets[tab.id] = tab
	f.targets[page.id] = page
	f.order = append(f.order, tab.id, page.id)
	return tab, page
}

func (f *fakeChrome) newSessionLocked(targetID, parent string) *fakeSession {
	f.seq++
	s := &fakeSession{id: fmt.Sprintf("SESS-%d", f.seq), targetID: targetID, parent: parent}
	f.sessions[s.id] = s
	return s
}

// destroyLocked はターゲット（tab なら子の page も）を壊し、関連セッションを切り離す。
func (f *fakeChrome) destroyLocked(id string, out *[][]byte) {
	t := f.targets[id]
	if t == nil {
		return
	}
	for _, cid := range append([]string(nil), f.order...) {
		if c := f.targets[cid]; c != nil && c.parent == id {
			f.destroyLocked(cid, out)
		}
	}
	for sid, s := range f.sessions {
		if s.targetID == id {
			*out = append(*out, ev("Target.detachedFromTarget", s.parent, map[string]string{"sessionId": sid, "targetId": id}))
			delete(f.sessions, sid)
		}
	}
	delete(f.targets, id)
	if f.discover {
		*out = append(*out, ev("Target.targetDestroyed", "", map[string]string{"targetId": id}))
	}
}

func (f *fakeChrome) handleLocked(raw []byte) [][]byte {
	var m struct {
		ID        int64           `json:"id"`
		Method    string          `json:"method"`
		Params    json.RawMessage `json:"params"`
		SessionID string          `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	p, _ := paramsObject(m.Params)
	f.recv = append(f.recv, fakeRecv{ID: m.ID, Method: m.Method, SessionID: m.SessionID, Params: p})
	var out [][]byte
	reply := func(result any) {
		out = append(out, buildResponse(mustJSON(m.ID), m.SessionID, mustJSON(result)))
	}
	fail := func(code int, msg string) {
		out = append(out, buildErrorRaw(mustJSON(m.ID), m.SessionID, errObject(code, msg)))
	}
	if m.SessionID != "" {
		s := f.sessions[m.SessionID]
		if s == nil {
			fail(-32001, "Session with given id not found.")
			return out
		}
		t := f.targets[s.targetID]
		switch m.Method {
		case "Target.setAutoAttach":
			if t != nil && t.typ == "tab" && getBool(p, "autoAttach") {
				for _, cid := range f.order {
					c := f.targets[cid]
					if c == nil || c.parent != t.id {
						continue
					}
					cs := f.newSessionLocked(c.id, s.id)
					out = append(out, ev("Target.attachedToTarget", s.id, map[string]any{
						"sessionId": cs.id, "targetInfo": f.infoLocked(c), "waitingForDebugger": false}))
				}
			}
			reply(map[string]any{})
		case "Runtime.evaluate":
			reply(map[string]any{"result": map[string]any{"type": "string", "value": "eval:" + s.targetID}})
		case "Network.getCookies":
			ctx := ""
			if t != nil {
				ctx = t.ctx
			}
			reply(map[string]any{"cookies": f.cookies[ctx]})
		case "Target.detachFromTarget":
			sid := getString(p, "sessionId")
			cs := f.sessions[sid]
			if cs == nil {
				fail(-32602, "No session with given id")
				return out
			}
			delete(f.sessions, sid)
			out = append(out, ev("Target.detachedFromTarget", s.id, map[string]string{"sessionId": sid, "targetId": cs.targetID}))
			reply(map[string]any{})
		default:
			reply(map[string]any{})
		}
		return out
	}
	switch m.Method {
	case "Target.setDiscoverTargets":
		f.discover = getBool(p, "discover")
		if f.discover {
			for _, id := range f.order {
				if t := f.targets[id]; t != nil {
					out = append(out, ev("Target.targetCreated", "", map[string]any{"targetInfo": f.infoLocked(t)}))
				}
			}
		}
		reply(map[string]any{})
	case "Target.setAutoAttach":
		f.autoAttach = getBool(p, "autoAttach")
		f.waitOnStart = getBool(p, "waitForDebuggerOnStart")
		f.autoFilter = parseFilter(p["filter"])
		if f.autoAttach {
			for _, id := range f.order {
				t := f.targets[id]
				if t == nil || t.parent != "" || !f.autoFilter.matches(t.typ) {
					continue
				}
				s := f.newSessionLocked(t.id, "")
				out = append(out, ev("Target.attachedToTarget", "", map[string]any{
					"sessionId": s.id, "targetInfo": f.infoLocked(t), "waitingForDebugger": false}))
			}
		}
		reply(map[string]any{})
	case "Target.getBrowserContexts":
		ids := []string{}
		for id := range f.contexts {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		reply(map[string]any{"browserContextIds": ids, "defaultBrowserContextId": f.defaultCtx})
	case "Target.createBrowserContext":
		if f.failCreate {
			fail(-32000, "Failed to create browser context")
			return out
		}
		f.seq++
		id := fmt.Sprintf("CTX-%d", f.seq)
		f.contexts[id] = true
		reply(map[string]any{"browserContextId": id})
	case "Target.disposeBrowserContext":
		id := getString(p, "browserContextId")
		if !f.contexts[id] {
			fail(-32602, "Failed to find context with id "+id)
			return out
		}
		for _, tid := range append([]string(nil), f.order...) {
			if t := f.targets[tid]; t != nil && t.ctx == id && t.parent == "" {
				f.destroyLocked(tid, &out)
			}
		}
		delete(f.contexts, id)
		reply(map[string]any{})
	case "Target.createTarget":
		ctx := getString(p, "browserContextId")
		if ctx == "" {
			ctx = f.defaultCtx
		}
		if ctx != f.defaultCtx && !f.contexts[ctx] {
			fail(-32602, "Failed to find browser context with id "+ctx)
			return out
		}
		tab, page := f.newTabLocked(ctx, getString(p, "url"))
		if f.discover {
			out = append(out, ev("Target.targetCreated", "", map[string]any{"targetInfo": f.infoLocked(tab)}))
			out = append(out, ev("Target.targetCreated", "", map[string]any{"targetInfo": f.infoLocked(page)}))
		}
		if f.autoAttach && f.autoFilter.matches("tab") {
			s := f.newSessionLocked(tab.id, "")
			out = append(out, ev("Target.attachedToTarget", "", map[string]any{
				"sessionId": s.id, "targetInfo": f.infoLocked(tab), "waitingForDebugger": f.waitOnStart}))
		}
		reply(map[string]any{"targetId": page.id})
	case "Target.attachToTarget":
		t := f.targets[getString(p, "targetId")]
		if t == nil {
			fail(-32602, "No target with given id found")
			return out
		}
		s := f.newSessionLocked(t.id, "")
		out = append(out, ev("Target.attachedToTarget", "", map[string]any{
			"sessionId": s.id, "targetInfo": f.infoLocked(t), "waitingForDebugger": false}))
		reply(map[string]any{"sessionId": s.id})
	case "Target.detachFromTarget":
		sid := getString(p, "sessionId")
		s := f.sessions[sid]
		if s == nil {
			fail(-32602, "No session with given id")
			return out
		}
		for cid, cs := range f.sessions {
			if cs.parent == sid {
				delete(f.sessions, cid)
			}
		}
		delete(f.sessions, sid)
		out = append(out, ev("Target.detachedFromTarget", "", map[string]string{"sessionId": sid, "targetId": s.targetID}))
		reply(map[string]any{})
	case "Target.closeTarget":
		id := getString(p, "targetId")
		t := f.targets[id]
		if t == nil {
			fail(-32602, "No target with given id found")
			return out
		}
		if t.parent != "" {
			id = t.parent
		}
		f.destroyLocked(id, &out)
		reply(map[string]any{"success": true})
	case "Target.getTargets":
		filter := parseFilter(p["filter"])
		infos := []any{}
		for _, id := range f.order {
			if t := f.targets[id]; t != nil && filter.matches(t.typ) {
				infos = append(infos, f.infoLocked(t))
			}
		}
		reply(map[string]any{"targetInfos": infos})
	case "Target.getTargetInfo":
		t := f.targets[getString(p, "targetId")]
		if t == nil {
			reply(map[string]any{"targetInfo": map[string]any{"targetId": "BROWSER", "type": "browser"}})
			return out
		}
		reply(map[string]any{"targetInfo": f.infoLocked(t)})
	case "Browser.getVersion":
		reply(map[string]any{"protocolVersion": "1.3", "product": "FakeChrome/1.0", "revision": "@1",
			"userAgent": "FakeChrome", "jsVersion": "1.0"})
	case "Storage.getCookies":
		reply(map[string]any{"cookies": f.cookies[getString(p, "browserContextId")]})
	case "Storage.setCookies":
		ctx := getString(p, "browserContextId")
		f.cookies[ctx] = append(f.cookies[ctx], "set")
		reply(map[string]any{})
	default:
		reply(map[string]any{})
	}
	return out
}

// --- テスト用の CDP クライアント（単体テストと実ブラウザのテストで共用） ---

type cdpReply struct {
	ID        *int64          `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId"`
	Result    json.RawMessage `json:"result"`
	Error     *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type cdpClient struct {
	t       *testing.T
	conn    *wsock.Conn
	mu      sync.Mutex
	nextID  int64
	waiters map[int64]chan cdpReply
	events  []cdpReply
	notify  chan struct{}
	closed  chan struct{}
}

func dialCDP(t *testing.T, wsURL string) *cdpClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := wsock.Dial(ctx, wsURL)
	if err != nil {
		t.Fatalf("dial %s: %v", wsURL, err)
	}
	c := &cdpClient{t: t, conn: conn, waiters: map[int64]chan cdpReply{}, notify: make(chan struct{}, 1), closed: make(chan struct{})}
	go c.readLoop()
	t.Cleanup(func() { c.conn.Close() })
	return c
}

func (c *cdpClient) readLoop() {
	defer close(c.closed)
	for {
		raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var r cdpReply
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		c.mu.Lock()
		if r.ID != nil {
			if w := c.waiters[*r.ID]; w != nil {
				delete(c.waiters, *r.ID)
				w <- r
			}
		} else {
			c.events = append(c.events, r)
		}
		c.mu.Unlock()
		select {
		case c.notify <- struct{}{}:
		default:
		}
	}
}

// call はコマンドを送って応答を待つ。
func (c *cdpClient) call(sessionID, method string, params any) cdpReply {
	c.t.Helper()
	return c.callTimeout(sessionID, method, params, 10*time.Second)
}

func (c *cdpClient) callTimeout(sessionID, method string, params any, d time.Duration) cdpReply {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan cdpReply, 1)
	c.waiters[id] = ch
	c.mu.Unlock()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	if err := c.conn.WriteMessage(mustJSON(msg)); err != nil {
		c.t.Fatalf("write %s: %v", method, err)
	}
	select {
	case r := <-ch:
		if r.SessionID != sessionID {
			c.t.Fatalf("%s: response sessionId = %q, want %q", method, r.SessionID, sessionID)
		}
		return r
	case <-time.After(d):
		c.t.Fatalf("%s: no response within %v", method, d)
	}
	return cdpReply{}
}

// ok はエラーでないことを確かめて result を返す。
func (c *cdpClient) ok(sessionID, method string, params any) json.RawMessage {
	c.t.Helper()
	r := c.call(sessionID, method, params)
	if r.Error != nil {
		c.t.Fatalf("%s: unexpected error %d %s", method, r.Error.Code, r.Error.Message)
	}
	return r.Result
}

// fails はエラーになることを確かめてメッセージを返す。
func (c *cdpClient) fails(sessionID, method string, params any) string {
	c.t.Helper()
	r := c.call(sessionID, method, params)
	if r.Error == nil {
		c.t.Fatalf("%s: expected error, got result %s", method, r.Result)
	}
	return r.Error.Message
}

func (c *cdpClient) eventsMatching(pred func(cdpReply) bool) []cdpReply {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []cdpReply
	for _, e := range c.events {
		if pred(e) {
			out = append(out, e)
		}
	}
	return out
}

// waitEvent は条件に合うイベントを待つ。
func (c *cdpClient) waitEvent(d time.Duration, pred func(cdpReply) bool) cdpReply {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		if evs := c.eventsMatching(pred); len(evs) > 0 {
			return evs[0]
		}
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("event not received within %v", d)
		}
		select {
		case <-c.notify:
		case <-time.After(minDur(left, 100*time.Millisecond)):
		}
	}
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func isEvent(method string) func(cdpReply) bool {
	return func(r cdpReply) bool { return r.Method == method }
}

func paramString(raw json.RawMessage, path ...string) string {
	var cur any
	if json.Unmarshal(raw, &cur) != nil {
		return ""
	}
	for _, k := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[k]
	}
	s, _ := cur.(string)
	return s
}

// waitFor は条件が真になるまで待つ。
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
