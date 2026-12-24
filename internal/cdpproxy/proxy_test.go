package cdpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/wsock"
)

func newTestHub(t *testing.T) (*Hub, *fakeChrome) {
	t.Helper()
	f := newFakeChrome()
	t.Cleanup(f.kill)
	h, err := NewHub(f, HubOptions{CallTimeout: 3 * time.Second, UpstreamWait: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h, f
}

func newTestSession(t *testing.T, h *Hub, opts SessionOptions) *Session {
	t.Helper()
	s, err := h.NewSession(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func createTarget(t *testing.T, c *cdpClient, params map[string]any) string {
	t.Helper()
	if params == nil {
		params = map[string]any{"url": "about:blank"}
	}
	res := c.ok("", "Target.createTarget", params)
	id := paramString(res, "targetId")
	if id == "" {
		t.Fatalf("no targetId in %s", res)
	}
	return id
}

func TestHubInitAndIDRange(t *testing.T) {
	h, f := newTestHub(t)
	_ = h
	recv := f.received()
	if len(recv) < 3 {
		t.Fatalf("init commands = %d", len(recv))
	}
	if recv[0].Method != "Target.setDiscoverTargets" || recv[1].Method != "Target.setAutoAttach" {
		t.Fatalf("init order = %s, %s", recv[0].Method, recv[1].Method)
	}
	if !getBool(recv[1].Params, "waitForDebuggerOnStart") || !getBool(recv[1].Params, "flatten") {
		t.Fatal("upstream auto-attach must be flatten + waitForDebuggerOnStart")
	}
	for _, r := range recv {
		if r.ID < DefaultIDBase {
			t.Fatalf("upstream id %d below DefaultIDBase", r.ID)
		}
	}
	// 起動時からある既定コンテキストの tab は誰の物でもないので、切り離される。
	waitFor(t, 2*time.Second, "detach of unowned tab", func() bool { return f.countMethod("Target.detachFromTarget") >= 1 })
}

func TestIDRemapAndResponseRouting(t *testing.T) {
	h, f := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	sB := newTestSession(t, h, SessionOptions{Name: "b"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	b := dialCDP(t, sB.Endpoint().WSURL)
	// 両クライアントとも id=1 から始めるが、上流では別の id になり、応答は元の id で戻る。
	ra := a.call("", "Browser.getVersion", nil)
	rb := b.call("", "Browser.getVersion", nil)
	if ra.Error != nil || rb.Error != nil || *ra.ID != 1 || *rb.ID != 1 {
		t.Fatalf("responses: %+v %+v", ra, rb)
	}
	if paramString(ra.Result, "product") != "FakeChrome/1.0" {
		t.Fatalf("result = %s", ra.Result)
	}
	ids := map[int64]bool{}
	for _, r := range f.received() {
		if r.Method == "Browser.getVersion" {
			if r.ID < DefaultIDBase || ids[r.ID] {
				t.Fatalf("bad upstream id %d", r.ID)
			}
			ids[r.ID] = true
		}
	}
	if len(ids) != 2 {
		t.Fatalf("upstream getVersion count = %d", len(ids))
	}
	// daemon 自身の id（1<<30 未満）の応答は Hub が無視する。
	f.emitRaw(map[string]any{"id": 1, "result": map[string]any{"leak": true}})
	f.emitRaw(map[string]any{"method": "Browser.downloadWillBegin", "params": map[string]any{"guid": "x"}})
	a.ok("", "Browser.getVersion", nil)
	time.Sleep(50 * time.Millisecond)
	if len(a.eventsMatching(func(r cdpReply) bool { return true })) != 0 {
		t.Fatal("foreign responses or browser-level events must not reach clients")
	}
}

func TestCreateTargetInjectsSessionContext(t *testing.T) {
	h, f := newTestHub(t)
	var admits atomic.Int32
	sA := newTestSession(t, h, SessionOptions{Name: "a", OnContextCreate: func() error { admits.Add(1); return nil }})
	sB := newTestSession(t, h, SessionOptions{Name: "b"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	b := dialCDP(t, sB.Endpoint().WSURL)

	t1 := createTarget(t, a, nil)
	// Chrome 本来の既定コンテキストを明示しても、Session の既定コンテキストに差し替わる。
	t2 := createTarget(t, a, map[string]any{"url": "about:blank", "browserContextId": "CTX-DEFAULT"})
	if admits.Load() != 1 {
		t.Fatalf("OnContextCreate called %d times, want 1", admits.Load())
	}
	ctxs := sA.ContextIDs()
	if len(ctxs) != 1 {
		t.Fatalf("session contexts = %v", ctxs)
	}
	var creates []fakeRecv
	for _, r := range f.received() {
		if r.Method == "Target.createTarget" {
			creates = append(creates, r)
		}
	}
	if len(creates) != 2 {
		t.Fatalf("createTarget forwarded %d times", len(creates))
	}
	for _, r := range creates {
		if getString(r.Params, "browserContextId") != ctxs[0] {
			t.Fatalf("createTarget ctx = %s, want %s", getString(r.Params, "browserContextId"), ctxs[0])
		}
	}
	if getBool(f.received()[len(f.received())-1].Params, "disposeOnDetach") {
		t.Fatal("unexpected disposeOnDetach")
	}
	_ = t1
	_ = t2
	// B の既定コンテキストは別物。A のコンテキストを B が指定するとエラー。
	createTarget(t, b, nil)
	if sB.ContextIDs()[0] == ctxs[0] {
		t.Fatal("sessions share a context")
	}
	msg := b.fails("", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": ctxs[0]})
	if !strings.Contains(msg, "Failed to find browser context") {
		t.Fatalf("msg = %q", msg)
	}
	// getBrowserContexts は自分の既定以外のコンテキストだけ（既定は defaultBrowserContextId）。
	res := a.ok("", "Target.getBrowserContexts", nil)
	var bc struct {
		IDs     []string `json:"browserContextIds"`
		Default string   `json:"defaultBrowserContextId"`
	}
	_ = json.Unmarshal(res, &bc)
	if len(bc.IDs) != 0 || bc.Default != ctxs[0] {
		t.Fatalf("getBrowserContexts = %s", res)
	}
	extra := paramString(a.ok("", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}), "browserContextId")
	_ = json.Unmarshal(a.ok("", "Target.getBrowserContexts", nil), &bc)
	if len(bc.IDs) != 1 || bc.IDs[0] != extra {
		t.Fatalf("getBrowserContexts after create = %+v", bc)
	}
	for _, r := range f.received() {
		if r.Method == "Target.createBrowserContext" && getBool(r.Params, "disposeOnDetach") {
			t.Fatal("disposeOnDetach must be forced to false")
		}
	}
	b.fails("", "Target.disposeBrowserContext", map[string]any{"browserContextId": extra})
	a.ok("", "Target.disposeBrowserContext", map[string]any{"browserContextId": extra})
	if len(sA.ContextIDs()) != 1 {
		t.Fatalf("contexts after dispose = %v", sA.ContextIDs())
	}
}

func TestTwoSessionsTargetFiltering(t *testing.T) {
	h, _ := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	sB := newTestSession(t, h, SessionOptions{Name: "b"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	b := dialCDP(t, sB.Endpoint().WSURL)
	a.ok("", "Target.setDiscoverTargets", map[string]any{"discover": true, "filter": []any{map[string]any{}}})
	b.ok("", "Target.setDiscoverTargets", map[string]any{"discover": true, "filter": []any{map[string]any{}}})
	ta := createTarget(t, a, nil)
	tb := createTarget(t, b, nil)

	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.targetCreated" && paramString(r.Params, "targetInfo", "targetId") == ta
	})
	b.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.targetCreated" && paramString(r.Params, "targetInfo", "targetId") == tb
	})
	for _, e := range b.eventsMatching(isEvent("Target.targetCreated")) {
		id := paramString(e.Params, "targetInfo", "targetId")
		ctx := paramString(e.Params, "targetInfo", "browserContextId")
		if id == ta || ctx == "CTX-DEFAULT" || (ctx != "" && ctx != sB.ContextIDs()[0]) {
			t.Fatalf("B saw foreign target %s (ctx %s)", id, ctx)
		}
	}
	// getTargets は自分のものだけ。
	var gt struct {
		Infos []targetInfo `json:"targetInfos"`
	}
	_ = json.Unmarshal(b.ok("", "Target.getTargets", map[string]any{"filter": []any{map[string]any{}}}), &gt)
	if len(gt.Infos) == 0 {
		t.Fatal("B sees none of its own targets")
	}
	for _, ti := range gt.Infos {
		if ti.TargetID == ta || ti.BrowserContextID != sB.ContextIDs()[0] {
			t.Fatalf("B getTargets includes foreign %+v", ti)
		}
	}
	// 他人のターゲットへのアタッチ・情報取得・クローズは「見つからない」。
	if msg := b.fails("", "Target.attachToTarget", map[string]any{"targetId": ta, "flatten": true}); msg != msgTargetNotFound {
		t.Fatalf("attach foreign = %q", msg)
	}
	b.fails("", "Target.getTargetInfo", map[string]any{"targetId": ta})
	b.fails("", "Target.closeTarget", map[string]any{"targetId": ta})
	b.fails("", "Target.activateTarget", map[string]any{"targetId": ta})
	// A がアタッチしたセッションを B は使えない。
	sid := paramString(a.ok("", "Target.attachToTarget", map[string]any{"targetId": ta, "flatten": true}), "sessionId")
	if sid == "" {
		t.Fatal("no sessionId")
	}
	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.attachedToTarget" && paramString(r.Params, "sessionId") == sid
	})
	if v := paramString(a.ok(sid, "Runtime.evaluate", map[string]any{"expression": "1"}), "result", "value"); v != "eval:"+ta {
		t.Fatalf("evaluate via own session = %q", v)
	}
	r := b.call(sid, "Runtime.evaluate", map[string]any{"expression": "1"})
	if r.Error == nil || r.Error.Code != codeSessionUnknown {
		t.Fatalf("B using A's session: %+v", r)
	}
	b.fails("", "Target.detachFromTarget", map[string]any{"sessionId": sid})
	// non-flatten のアタッチは拒否。
	if msg := a.fails("", "Target.attachToTarget", map[string]any{"targetId": ta}); msg != msgFlattenOnly {
		t.Fatalf("non-flatten = %q", msg)
	}
	// A の新しいターゲットの作成イベントは B には届かない。
	ta2 := createTarget(t, a, nil)
	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.targetCreated" && paramString(r.Params, "targetInfo", "targetId") == ta2
	})
	time.Sleep(50 * time.Millisecond)
	if len(b.eventsMatching(func(r cdpReply) bool { return paramString(r.Params, "targetInfo", "targetId") == ta2 })) != 0 {
		t.Fatal("B received A's targetCreated")
	}
	// A のターゲットを閉じると A にだけ targetDestroyed が届く。
	a.ok("", "Target.closeTarget", map[string]any{"targetId": ta2})
	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.targetDestroyed" && paramString(r.Params, "targetId") == ta2
	})
	time.Sleep(50 * time.Millisecond)
	if len(b.eventsMatching(isEvent("Target.targetDestroyed"))) != 0 {
		t.Fatal("B received A's targetDestroyed")
	}
}

func TestDiscoverSynthesizesExistingTargets(t *testing.T) {
	h, _ := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	a1 := dialCDP(t, sA.Endpoint().WSURL)
	ta := createTarget(t, a1, nil)
	a1.conn.Close()
	// 2 本目の接続で discover を有効にすると、既存の自分のターゲットの targetCreated が応答より前に届く。
	a2 := dialCDP(t, sA.Endpoint().WSURL)
	a2.ok("", "Target.setDiscoverTargets", map[string]any{"discover": true})
	evs := a2.eventsMatching(isEvent("Target.targetCreated"))
	if len(evs) != 1 || paramString(evs[0].Params, "targetInfo", "targetId") != ta {
		// 既定 filter は tab を除くので page だけが届く。
		t.Fatalf("synthesized events = %+v", evs)
	}
}

func TestAutoAttachEmulation(t *testing.T) {
	h, f := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	sB := newTestSession(t, h, SessionOptions{Name: "b"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	b := dialCDP(t, sB.Endpoint().WSURL)
	// Puppeteer と同じ設定。
	a.ok("", "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
		"filter": []any{map[string]any{"type": "page", "exclude": true}, map[string]any{}}})
	createTarget(t, a, nil)
	att := a.waitEvent(2*time.Second, isEvent("Target.attachedToTarget"))
	tabSess := paramString(att.Params, "sessionId")
	if paramString(att.Params, "targetInfo", "type") != "tab" || !strings.Contains(string(att.Params), `"waitingForDebugger":true`) {
		t.Fatalf("attached = %s", att.Params)
	}
	// tab セッション上の自動アタッチで子の page が（親 sessionId 付きで）届く。
	a.ok(tabSess, "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true})
	child := a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.attachedToTarget" && r.SessionID == tabSess
	})
	pageSess := paramString(child.Params, "sessionId")
	a.ok(tabSess, "Runtime.runIfWaitingForDebugger", nil)
	if v := paramString(a.ok(pageSess, "Runtime.evaluate", map[string]any{"expression": "1"}), "result", "value"); !strings.HasPrefix(v, "eval:PAGE-") {
		t.Fatalf("evaluate on nested page session = %q", v)
	}
	// B は自動アタッチを求めていないので、Hub が再開して切り離す。
	before := f.countMethod("Runtime.runIfWaitingForDebugger")
	createTarget(t, b, nil)
	waitFor(t, 2*time.Second, "hub resumes B's target", func() bool {
		return f.countMethod("Runtime.runIfWaitingForDebugger") > before
	})
	time.Sleep(50 * time.Millisecond)
	if len(b.eventsMatching(isEvent("Target.attachedToTarget"))) != 0 {
		t.Fatal("B received attachedToTarget without auto-attach")
	}
	// 新しい接続が自動アタッチを有効にすると、既存の自分の tab に代理でアタッチされ、応答より前に届く。
	b2 := dialCDP(t, sB.Endpoint().WSURL)
	b2.ok("", "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
		"filter": []any{map[string]any{"type": "page", "exclude": true}, map[string]any{}}})
	evs := b2.eventsMatching(isEvent("Target.attachedToTarget"))
	if len(evs) != 1 || paramString(evs[0].Params, "targetInfo", "browserContextId") != sB.ContextIDs()[0] {
		t.Fatalf("existing attach events = %+v", evs)
	}
	// クライアントが切断すると、その CDP セッションは切り離される（ターゲットは残る）。
	detachBefore := f.countMethod("Target.detachFromTarget")
	a.conn.Close()
	waitFor(t, 2*time.Second, "detach after client disconnect", func() bool {
		return f.countMethod("Target.detachFromTarget") > detachBefore
	})
	if st := sA.Stats(); st.Contexts != 1 || st.Pages != 1 {
		t.Fatalf("stats after disconnect = %+v", st)
	}
}

func TestDirectPageAutoAttach(t *testing.T) {
	h, _ := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	// filter 省略（tab を除く既定）なら page に直接アタッチされる。
	a.ok("", "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true})
	tid := createTarget(t, a, nil)
	att := a.waitEvent(2*time.Second, isEvent("Target.attachedToTarget"))
	if paramString(att.Params, "targetInfo", "targetId") != tid || att.SessionID != "" {
		t.Fatalf("attached = %+v", att)
	}
	time.Sleep(50 * time.Millisecond)
	for _, e := range a.eventsMatching(isEvent("Target.attachedToTarget")) {
		if paramString(e.Params, "targetInfo", "type") == "tab" {
			t.Fatal("tab must not be attached for default filter")
		}
	}
}

func TestBrowserCloseDisposesOnlyOwnContexts(t *testing.T) {
	h, f := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	sB := newTestSession(t, h, SessionOptions{Name: "b"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	b := dialCDP(t, sB.Endpoint().WSURL)
	createTarget(t, a, nil)
	tb := createTarget(t, b, nil)
	a.ok("", "Browser.close", nil)
	if f.countMethod("Browser.close") != 0 {
		t.Fatal("Browser.close reached the shared browser")
	}
	if len(sA.ContextIDs()) != 0 || f.countMethod("Target.disposeBrowserContext") != 1 {
		t.Fatalf("A contexts = %v, dispose count = %d", sA.ContextIDs(), f.countMethod("Target.disposeBrowserContext"))
	}
	// B は影響を受けない。
	b.ok("", "Target.activateTarget", map[string]any{"targetId": tb})
	// A は次の createTarget で新しいコンテキストを得る。
	createTarget(t, a, nil)
	if len(sA.ContextIDs()) != 1 {
		t.Fatal("lazy context not recreated")
	}
}

func TestForbiddenBrowserLevelMethods(t *testing.T) {
	h, f := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	for _, m := range []string{"Tracing.start", "SystemInfo.getInfo", "SystemInfo.getProcessInfo", "Target.exposeDevToolsProtocol",
		"Target.setRemoteLocations", "Target.attachToBrowserTarget", "Browser.crash", "Browser.getBrowserCommandLine",
		"Storage.clearDataForOrigin", "Security.setIgnoreCertificateErrors", "Target.autoAttachRelated", "Network.enable"} {
		if msg := a.fails("", m, map[string]any{}); msg != msgNotPermitted {
			t.Fatalf("%s: %q", m, msg)
		}
		if f.countMethod(m) != 0 {
			t.Fatalf("%s reached upstream", m)
		}
	}
	// sessionId 付きでも Browser.close や別コンテキストの指定は通さない。
	tid := createTarget(t, a, nil)
	sid := paramString(a.ok("", "Target.attachToTarget", map[string]any{"targetId": tid, "flatten": true}), "sessionId")
	for _, m := range []string{"Browser.close", "Target.createBrowserContext", "Target.createTarget", "Target.exposeDevToolsProtocol", "Target.setDiscoverTargets"} {
		if msg := a.fails(sid, m, map[string]any{}); msg != msgNotPermitted {
			t.Fatalf("scoped %s: %q", m, msg)
		}
	}
	if msg := a.fails(sid, "Network.clearBrowserCookies", map[string]any{"browserContextId": "CTX-DEFAULT"}); !strings.Contains(msg, "Failed to find browser context") {
		t.Fatalf("scoped foreign ctx: %q", msg)
	}
	// Storage の Cookie 系は Chrome 本来の既定コンテキストを指定しても Session の既定コンテキストの別名として扱い、
	// 上流に既定コンテキストの id は届かない（ブラウザレベルと同じ規則）。
	a.ok(sid, "Storage.getCookies", map[string]any{"browserContextId": "CTX-DEFAULT"})
	for _, r := range f.received() {
		if getString(r.Params, "browserContextId") == "CTX-DEFAULT" {
			t.Fatalf("Chrome default context reached upstream: %+v", r)
		}
	}
	if f.countMethod("Browser.close") != 0 {
		t.Fatal("Browser.close reached upstream")
	}
	// ウィンドウ操作は getWindowForTarget で得た自分のウィンドウだけ。
	a.fails("", "Browser.setWindowBounds", map[string]any{"windowId": 1, "bounds": map[string]any{}})
}

func TestContextCreationLimitsAndAdmission(t *testing.T) {
	h, f := newTestHub(t)
	deny := atomic.Bool{}
	deny.Store(true)
	s := newTestSession(t, h, SessionOptions{Name: "a", MaxContexts: 2, MaxPagesPerContext: 2,
		OnContextCreate: func() error {
			if deny.Load() {
				return errors.New("memory pressure: lease denied")
			}
			return nil
		}})
	a := dialCDP(t, s.Endpoint().WSURL)
	msg := a.fails("", "Target.createTarget", map[string]any{"url": "about:blank"})
	if !strings.Contains(msg, "memory pressure: lease denied") {
		t.Fatalf("admission error = %q", msg)
	}
	if f.countMethod("Target.createBrowserContext") != 0 || f.countMethod("Target.createTarget") != 0 {
		t.Fatal("context or target created despite admission error")
	}
	deny.Store(false)
	createTarget(t, a, nil)
	createTarget(t, a, nil)
	if msg := a.fails("", "Target.createTarget", map[string]any{"url": "about:blank"}); !strings.Contains(msg, "page limit") {
		t.Fatalf("page limit = %q", msg)
	}
	a.ok("", "Target.createBrowserContext", nil)
	if msg := a.fails("", "Target.createBrowserContext", nil); !strings.Contains(msg, "context limit") {
		t.Fatalf("context limit = %q", msg)
	}
	// 上流のコンテキスト生成エラーはそのまま返る。
	f.mu.Lock()
	f.failCreate = true
	f.mu.Unlock()
	a.ok("", "Browser.close", nil)
	if msg := a.fails("", "Target.createTarget", map[string]any{"url": "about:blank"}); !strings.Contains(msg, "Failed to create browser context") {
		t.Fatalf("upstream error = %q", msg)
	}
}

func TestStorageAndPermissionsScoped(t *testing.T) {
	h, f := newTestHub(t)
	s := newTestSession(t, h, SessionOptions{Name: "a"})
	a := dialCDP(t, s.Endpoint().WSURL)
	// 既定コンテキストがまだ無ければ、読み取り系は上流に送らず空を返す。
	if res := a.ok("", "Storage.getCookies", nil); string(res) != `{"cookies":[]}` {
		t.Fatalf("getCookies = %s", res)
	}
	if f.countMethod("Storage.getCookies") != 0 {
		t.Fatal("getCookies forwarded without context")
	}
	// 書き込み系は既定コンテキストを作って差し込む。
	a.ok("", "Storage.setCookies", map[string]any{"cookies": []any{}})
	ctx := s.ContextIDs()
	if len(ctx) != 1 {
		t.Fatalf("contexts = %v", ctx)
	}
	a.ok("", "Storage.getCookies", nil)
	a.ok("", "Browser.grantPermissions", map[string]any{"permissions": []string{"geolocation"}})
	for _, r := range f.received() {
		switch r.Method {
		case "Storage.setCookies", "Storage.getCookies", "Browser.grantPermissions":
			if getString(r.Params, "browserContextId") != ctx[0] {
				t.Fatalf("%s ctx = %q", r.Method, getString(r.Params, "browserContextId"))
			}
		}
	}
	a.fails("", "Storage.getCookies", map[string]any{"browserContextId": "CTX-OTHER"})
}

func TestIdleReclaim(t *testing.T) {
	h, f := newTestHub(t)
	s := newTestSession(t, h, SessionOptions{Name: "a", Idle: 150 * time.Millisecond})
	a := dialCDP(t, s.Endpoint().WSURL)
	a.ok("", "Target.setDiscoverTargets", map[string]any{"discover": true})
	tid := createTarget(t, a, nil)
	waitFor(t, 3*time.Second, "idle dispose", func() bool { return f.countMethod("Target.disposeBrowserContext") == 1 })
	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.targetDestroyed" && paramString(r.Params, "targetId") == tid
	})
	if st := s.Stats(); st.Contexts != 0 || st.Pages != 0 || st.Clients != 1 {
		t.Fatalf("stats after idle = %+v", st)
	}
	// エンドポイントは残り、次の createTarget で新しいコンテキストが作られる。
	createTarget(t, a, nil)
	if f.countMethod("Target.createBrowserContext") != 2 || len(s.ContextIDs()) != 1 {
		t.Fatalf("createBrowserContext = %d", f.countMethod("Target.createBrowserContext"))
	}
	// 破棄済みコンテキストの記録はターゲットが消えたら片付く（アイドル回収を繰り返しても溜まらない）。
	waitFor(t, 3*time.Second, "second idle dispose", func() bool { return f.countMethod("Target.disposeBrowserContext") == 2 })
	waitFor(t, 2*time.Second, "context records collected", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.contexts) == 0
	})
}

func TestRebindAfterUpstreamDone(t *testing.T) {
	f1 := newFakeChrome()
	t.Cleanup(f1.kill)
	h, err := NewHub(f1, HubOptions{CallTimeout: 2 * time.Second, UpstreamWait: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	s := newTestSession(t, h, SessionOptions{Name: "a"})
	a := dialCDP(t, s.Endpoint().WSURL)
	a.ok("", "Target.setDiscoverTargets", map[string]any{"discover": true})
	a.ok("", "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
		"filter": []any{map[string]any{"type": "page", "exclude": true}, map[string]any{}}})
	tid := createTarget(t, a, nil)
	att := a.waitEvent(2*time.Second, isEvent("Target.attachedToTarget"))
	oldSess := paramString(att.Params, "sessionId")

	f1.kill()
	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.detachedFromTarget" && paramString(r.Params, "sessionId") == oldSess
	})
	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.targetDestroyed" && paramString(r.Params, "targetId") == tid
	})
	if len(s.ContextIDs()) != 0 {
		t.Fatal("contexts not forgotten after upstream done")
	}
	// 上流がいない間の通常コマンドはエラー。
	if msg := a.fails("", "Browser.getVersion", nil); msg != msgBrowserGone {
		t.Fatalf("msg = %q", msg)
	}
	// createTarget は新しいブラウザの準備完了を待つ。
	f2 := newFakeChrome()
	t.Cleanup(f2.kill)
	go func() {
		time.Sleep(200 * time.Millisecond)
		if err := h.Rebind(f2); err != nil {
			t.Errorf("rebind: %v", err)
		}
	}()
	tid2 := createTarget(t, a, nil)
	if tid2 == "" || f2.countMethod("Target.createBrowserContext") != 1 {
		t.Fatalf("createBrowserContext on new upstream = %d", f2.countMethod("Target.createBrowserContext"))
	}
	// 同じ WebSocket 接続のまま、新しいブラウザのイベントも届く（自動アタッチの設定も引き継がれる）。
	a.waitEvent(2*time.Second, func(r cdpReply) bool {
		return r.Method == "Target.attachedToTarget" && paramString(r.Params, "sessionId") != oldSess
	})
	if f1.countMethod("Target.createBrowserContext") != 1 {
		t.Fatal("old upstream received commands after rebind")
	}
}

func TestSessionCloseDisposesAndDisconnects(t *testing.T) {
	h, f := newTestHub(t)
	s, err := h.NewSession(SessionOptions{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	a := dialCDP(t, s.Endpoint().WSURL)
	createTarget(t, a, nil)
	a.ok("", "Target.createBrowserContext", nil)
	s.Close()
	if f.countMethod("Target.disposeBrowserContext") != 2 {
		t.Fatalf("dispose count = %d", f.countMethod("Target.disposeBrowserContext"))
	}
	select {
	case <-a.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("client connection not closed")
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Done not closed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := wsock.Dial(ctx, s.Endpoint().WSURL); err == nil {
		t.Fatal("endpoint still accepts connections after Close")
	}
}

func httpGet(t *testing.T, url string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestEndpointSecurity(t *testing.T) {
	h, _ := newTestHub(t)
	s := newTestSession(t, h, SessionOptions{Name: "a"})
	ep := s.Endpoint()
	base := "http://127.0.0.1:" + itoaTest(ep.Port)
	wsBase := "ws://127.0.0.1:" + itoaTest(ep.Port)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	expectStatus := func(err error, code int) {
		t.Helper()
		var he *wsock.HandshakeError
		if !errors.As(err, &he) || he.StatusCode != code {
			t.Fatalf("err = %v, want status %d", err, code)
		}
	}
	// 誤ったトークン・他のパスは 404。
	_, err := wsock.Dial(ctx, wsBase+"/devtools/browser/"+strings.Repeat("0", len(ep.Token)))
	expectStatus(err, 404)
	_, err = wsock.Dial(ctx, wsBase+"/devtools/browser/")
	expectStatus(err, 404)
	_, err = wsock.Dial(ctx, wsBase+"/devtools/page/"+ep.Token)
	expectStatus(err, 404)
	for _, p := range []string{"/json/version", "/json", "/json/list", "/" + ep.Token[:10] + "/json/version", "/devtools/browser/" + ep.Token + "x"} {
		if code, _ := httpGet(t, base+p, nil); code != 404 {
			t.Fatalf("%s: status %d", p, code)
		}
	}
	// 他のオリジンからは 403。ループバックのオリジンは可。
	_, err = wsock.DialOptions{Header: http.Header{"Origin": {"https://evil.example"}}}.Dial(ctx, ep.WSURL)
	expectStatus(err, 403)
	_, err = wsock.DialOptions{Header: http.Header{"Origin": {"null"}}}.Dial(ctx, ep.WSURL)
	expectStatus(err, 403)
	c, err := wsock.DialOptions{Header: http.Header{"Origin": {"http://localhost:3000"}}}.Dial(ctx, ep.WSURL)
	if err != nil {
		t.Fatalf("loopback origin rejected: %v", err)
	}
	c.Close()
	// Host が 127.0.0.1 / localhost と自ポート以外なら 403（DNS リバインディング対策）。
	_, err = wsock.DialOptions{Header: http.Header{"Host": {"evil.example:" + itoaTest(ep.Port)}}}.Dial(ctx, ep.WSURL)
	expectStatus(err, 403)
	if code, _ := httpGet(t, ep.HTTPURL+"/json/version", map[string]string{"Host": "attacker.test"}); code != 403 {
		t.Fatalf("bad host version status %d", code)
	}
	if code, _ := httpGet(t, ep.HTTPURL+"/json/version", map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Fatalf("bad origin version status %d", code)
	}
	// トークン付きの /json/version は webSocketDebuggerUrl（トークン入り）を返す。
	code, body := httpGet(t, ep.HTTPURL+"/json/version", nil)
	if code != 200 {
		t.Fatalf("version status %d", code)
	}
	var v map[string]string
	_ = json.Unmarshal([]byte(body), &v)
	if v["webSocketDebuggerUrl"] != ep.WSURL || v["Browser"] != "FakeChrome/1.0" {
		t.Fatalf("version = %s", body)
	}
	if code, _ := httpGet(t, "http://localhost:"+itoaTest(ep.Port)+"/"+ep.Token+"/json/version/", nil); code != 200 {
		t.Fatalf("localhost version status %d", code)
	}
	// 発見用エンドポイントを無効にした Session ではトークン付きでも 404。
	s2 := newTestSession(t, h, SessionOptions{Name: "b", DisableHTTPDiscovery: true})
	if s2.Endpoint().HTTPURL != "" {
		t.Fatal("HTTPURL should be empty when discovery disabled")
	}
	if code, _ := httpGet(t, "http://127.0.0.1:"+itoaTest(s2.Endpoint().Port)+"/"+s2.Endpoint().Token+"/json/version", nil); code != 404 {
		t.Fatalf("disabled discovery status %d", code)
	}
}

func itoaTest(n int) string { return string(mustJSON(n)) }

func TestRangeAllocatorWraps(t *testing.T) {
	a := NewRangeAllocator(DefaultIDBase)
	if a.NextID() != DefaultIDBase || a.NextID() != DefaultIDBase+1 {
		t.Fatal("unexpected sequence")
	}
	a.next.Store(1<<31 - 1)
	if a.NextID() != 1<<31-1 || a.NextID() != DefaultIDBase {
		t.Fatal("allocator must wrap to base below int32 max")
	}
}

func TestFilterSemantics(t *testing.T) {
	if defaultFilter.matches("tab") || defaultFilter.matches("browser") || !defaultFilter.matches("page") {
		t.Fatal("default filter")
	}
	pf := parseFilter(json.RawMessage(`[{"type":"page","exclude":true},{}]`))
	if pf.matches("page") || !pf.matches("tab") || !pf.matches("service_worker") {
		t.Fatal("puppeteer filter")
	}
	if parseFilter(json.RawMessage(`[]`)).matches("page") {
		t.Fatal("empty filter matches nothing")
	}
}

func TestHubCallInternalAttachNotDetached(t *testing.T) {
	h, f := newTestHub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// daemon が既定コンテキストに作ったターゲットへ Hub.Call でアタッチしても、Hub は切り離さない。
	res, err := h.Call(ctx, "", "Target.createTarget", json.RawMessage(`{"url":"about:blank"}`))
	if err != nil {
		t.Fatal(err)
	}
	tid := paramString(res, "targetId")
	waitFor(t, 2*time.Second, "hub resumes daemon's paused tab", func() bool {
		return f.countMethod("Runtime.runIfWaitingForDebugger") >= 1
	})
	before := f.countMethod("Target.detachFromTarget")
	res, err = h.Call(ctx, "", "Target.attachToTarget", mustJSON(map[string]any{"targetId": tid, "flatten": true}))
	if err != nil {
		t.Fatal(err)
	}
	sid := paramString(res, "sessionId")
	if _, err := h.Call(ctx, sid, "Runtime.evaluate", json.RawMessage(`{"expression":"1"}`)); err != nil {
		t.Fatalf("internal session unusable: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	for _, r := range f.received()[before:] {
		if r.Method == "Target.detachFromTarget" && getString(r.Params, "sessionId") == sid {
			t.Fatal("hub detached the daemon's own session")
		}
	}
	// クライアントからはこの（既定コンテキストの）ターゲットもセッションも見えない。
	s := newTestSession(t, h, SessionOptions{Name: "a"})
	a := dialCDP(t, s.Endpoint().WSURL)
	if r := a.call(sid, "Runtime.evaluate", map[string]any{"expression": "1"}); r.Error == nil || r.Error.Code != codeSessionUnknown {
		t.Fatalf("client could use daemon session: %+v", r)
	}
	a.fails("", "Target.attachToTarget", map[string]any{"targetId": tid, "flatten": true})
}

// rawCall は生の JSON 文字列をそのまま送り、id の応答を待つ（エスケープしたキーなど、map では作れない形の検証用）。
func rawCall(t *testing.T, c *cdpClient, id int64, raw string) cdpReply {
	t.Helper()
	ch := make(chan cdpReply, 1)
	c.mu.Lock()
	c.waiters[id] = ch
	c.mu.Unlock()
	if err := c.conn.WriteMessage([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatalf("no response for raw message id %d", id)
	}
	return cdpReply{}
}

// lastRecv は fake が最後に受け取った method のコマンドを返す。
func lastRecv(f *fakeChrome, method string) (fakeRecv, bool) {
	recv := f.received()
	for i := len(recv) - 1; i >= 0; i-- {
		if recv[i].Method == method {
			return recv[i], true
		}
	}
	return fakeRecv{}, false
}

// 回帰: ページセッション上の Storage.getCookies / setCookies / clearCookies は、browserContextId を省略すると
// Chrome 本来の既定コンテキスト（daemon のもの）を対象にする（実機で確認）。省略のまま素通ししていたので、
// どの Session からでも既定コンテキストの Cookie を読み書きできた。Session の既定コンテキストを差し込むこと、
// 他人のコンテキストの指定は（JSON のエスケープでキーを書いても）拒否することを確かめる。
func TestScopedStorageCookiesScoped(t *testing.T) {
	h, f := newTestHub(t)
	sA := newTestSession(t, h, SessionOptions{Name: "a"})
	sB := newTestSession(t, h, SessionOptions{Name: "b"})
	a := dialCDP(t, sA.Endpoint().WSURL)
	b := dialCDP(t, sB.Endpoint().WSURL)

	ta := createTarget(t, a, nil)
	ctxA := sA.ContextIDs()[0]
	sidA := paramString(a.ok("", "Target.attachToTarget", map[string]any{"targetId": ta, "flatten": true}), "sessionId")
	for _, method := range []string{"Storage.getCookies", "Storage.setCookies", "Storage.clearCookies"} {
		var params any = map[string]any{}
		if method == "Storage.setCookies" {
			params = map[string]any{"cookies": []any{}}
		}
		// 応答は元の sessionId で返る（cdpClient.call が確かめる）。上流にはブラウザレベルで、
		// Session の既定コンテキストを指定して届く（Chrome はページセッションでの browserContextId を拒否するため）。
		a.ok(sidA, method, params)
		r, ok := lastRecv(f, method)
		if !ok || r.SessionID != "" || getString(r.Params, "browserContextId") != ctxA {
			t.Fatalf("%s: upstream got %+v, want browser-level call with browserContextId %s", method, r, ctxA)
		}
	}
	// Chrome 本来の既定コンテキストを明示しても、Session の既定コンテキストに差し替わる。
	a.ok(sidA, "Storage.getCookies", map[string]any{"browserContextId": "CTX-DEFAULT"})
	if r, _ := lastRecv(f, "Storage.getCookies"); getString(r.Params, "browserContextId") != ctxA {
		t.Fatalf("default alias not replaced: %+v", r)
	}

	tb := createTarget(t, b, nil)
	sidB := paramString(b.ok("", "Target.attachToTarget", map[string]any{"targetId": tb, "flatten": true}), "sessionId")
	before := len(f.received())
	if msg := b.fails(sidB, "Storage.getCookies", map[string]any{"browserContextId": ctxA}); !strings.Contains(msg, ctxA) {
		t.Fatalf("plain foreign context: %q", msg)
	}
	// キーの "I" を Unicode エスケープ（バックスラッシュ u0049）で書いても同じく拒否する
	// （文字列検索だけの事前判定をすり抜けていた）。
	escKey := "browserContext" + string(rune(92)) + "u0049d"
	if strings.Contains(escKey, "browserContextId") {
		t.Fatal("escKey must keep the escape sequence")
	}
	for i, method := range []string{"Storage.getCookies", "Network.clearBrowserCookies"} {
		raw := `{"id":` + itoaTest(9000+i) + `,"sessionId":"` + sidB + `","method":"` + method +
			`","params":{"` + escKey + `":"` + ctxA + `"}}`
		if r := rawCall(t, b, int64(9000+i), raw); r.Error == nil {
			t.Fatalf("%s with escaped key and foreign context was accepted: %s", method, r.Result)
		}
	}
	for _, r := range f.received()[before:] {
		if getString(r.Params, "browserContextId") == ctxA {
			t.Fatalf("foreign context reached upstream: %+v", r)
		}
	}

	// 既定コンテキストがまだ無い Session の読み取りは、上流に送らず空を返す（コンテキストを作らない）。
	sC := newTestSession(t, h, SessionOptions{Name: "c"})
	cc := dialCDP(t, sC.Endpoint().WSURL)
	ctxC := paramString(cc.ok("", "Target.createBrowserContext", nil), "browserContextId")
	tc := createTarget(t, cc, map[string]any{"url": "about:blank", "browserContextId": ctxC})
	sidC := paramString(cc.ok("", "Target.attachToTarget", map[string]any{"targetId": tc, "flatten": true}), "sessionId")
	n := f.countMethod("Storage.getCookies")
	if res := cc.ok(sidC, "Storage.getCookies", nil); paramString(res, "cookies") != "" || !strings.Contains(string(res), `"cookies":[]`) {
		t.Fatalf("empty result = %s", res)
	}
	if f.countMethod("Storage.getCookies") != n || len(sC.ContextIDs()) != 1 {
		t.Fatalf("read-only call must not reach upstream or create a context (contexts=%v)", sC.ContextIDs())
	}
}

// 回帰: Idle がごく短いと、checkIdle が s.idleTimer の代入より先に走りうる（-race でデータ競合、
// 最悪は nil の Timer への Reset で panic）。
func TestTinyIdleTimerNoRace(t *testing.T) {
	h, _ := newTestHub(t)
	for i := 0; i < 5; i++ {
		s, err := h.NewSession(SessionOptions{Name: "tiny", Idle: time.Microsecond})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		s.Close()
	}
}
