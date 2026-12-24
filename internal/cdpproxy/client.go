package cdpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/wsock"
)

const (
	// clientQueueSize はクライアントへの送信キューの長さ。溢れたら（遅すぎるクライアントとして）切断する。
	clientQueueSize = 4096
	// slowOpsPerClient は上流の応答を待つ処理（コンテキスト生成など）を同時にいくつまで走らせるか。
	slowOpsPerClient = 16
	// clientWriteTimeout は 1 メッセージの書き込み期限。
	clientWriteTimeout = 30 * time.Second
)

// client は Session への 1 本の WebSocket 接続。Session は時間をおいて複数の接続を受けうる。
type client struct {
	s         *Session
	h         *Hub
	conn      *wsock.Conn
	out       chan []byte
	done      chan struct{}
	closeOnce sync.Once
	slow      chan struct{}

	// 以下は hub.mu で保護する。
	closed          bool
	discover        bool
	discoverFilter  targetFilter
	autoAttach      bool
	waitForDebugger bool
	autoFilter      targetFilter
}

func newClient(s *Session, conn *wsock.Conn) *client {
	return &client{
		s:    s,
		h:    s.hub,
		conn: conn,
		out:  make(chan []byte, clientQueueSize),
		done: make(chan struct{}),
		slow: make(chan struct{}, slowOpsPerClient),
	}
}

// wantsDirectPages は、tab を除外して page を直接自動アタッチしたいクライアントか（hub.mu を保持して呼ぶ）。
func (c *client) wantsDirectPages() bool {
	return c.autoAttach && c.autoFilter.matches("page") && !c.autoFilter.matches("tab")
}

// send はメッセージを送信キューに積む（ブロックしない。hub.mu を保持したまま呼んでよい）。
func (c *client) send(msg []byte) {
	select {
	case <-c.done:
		return
	default:
	}
	select {
	case c.out <- msg:
	default:
		c.h.log.Warn("cdpproxy: client send queue full; disconnecting", "name", c.s.opts.Name)
		go c.close()
	}
}

func (c *client) sendResult(m *clientMsg, result json.RawMessage) {
	c.send(buildResponse(m.ID, m.SessionID, result))
}

func (c *client) sendError(m *clientMsg, err error) {
	c.send(buildErrorRaw(m.ID, m.SessionID, errorObjectFor(err)))
}

func (c *client) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *client) writeLoop() {
	for {
		select {
		case msg := <-c.out:
			_ = c.conn.SetWriteDeadline(time.Now().Add(clientWriteTimeout))
			if err := c.conn.WriteMessage(msg); err != nil {
				c.close()
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *client) readLoop() {
	for {
		msg, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		c.handle(msg)
	}
}

// goSlow は上流の応答を待つ処理を別 goroutine で走らせる（読み込みループを止めないため）。
func (c *client) goSlow(fn func()) {
	select {
	case c.slow <- struct{}{}:
	case <-c.done:
		return
	}
	go func() {
		defer func() { <-c.slow }()
		fn()
	}()
}

func (c *client) slowCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), c.h.upstreamWait+c.h.callTimeout)
}

// handle はクライアントからの 1 メッセージを処理する。
func (c *client) handle(raw []byte) {
	var m clientMsg
	if err := json.Unmarshal(raw, &m); err != nil || len(m.ID) == 0 || m.Method == "" {
		c.send(buildErrorRaw(m.ID, m.SessionID, errObject(codeInvalidRequest, "invalid CDP message")))
		return
	}
	c.s.touch()
	// params には cookie やトークンが含まれうるので、メソッド名だけを記録する。
	c.h.log.Debug("cdpproxy: command", "name", c.s.opts.Name, "method", m.Method, "scoped", m.SessionID != "")
	if m.SessionID != "" {
		c.handleScoped(&m)
		return
	}
	c.handleBrowser(&m)
}

// handleBrowser は sessionId なし（ブラウザレベル）のコマンドを書き換え・制限する。
func (c *client) handleBrowser(m *clientMsg) {
	switch m.Method {
	case "Target.setDiscoverTargets":
		c.setDiscoverTargets(m)
	case "Target.setAutoAttach":
		c.goSlow(func() { c.setAutoAttach(m) })
	case "Target.getBrowserContexts":
		c.getBrowserContexts(m)
	case "Target.createBrowserContext":
		c.goSlow(func() { c.createBrowserContext(m) })
	case "Target.disposeBrowserContext":
		c.disposeBrowserContext(m)
	case "Target.createTarget":
		c.goSlow(func() { c.createTarget(m) })
	case "Target.getTargets":
		c.getTargets(m)
	case "Target.getTargetInfo":
		c.getTargetInfo(m)
	case "Target.attachToTarget":
		c.attachToTarget(m)
	case "Target.closeTarget", "Target.activateTarget":
		c.ownTargetOp(m)
	case "Target.detachFromTarget":
		c.detachFromTarget(m)
	case "Browser.getVersion":
		c.h.forward(c, m, m.Params, nil, nil)
	case "Browser.close":
		// 共有ブラウザは閉じない。この Session のコンテキストだけを破棄して成功を返す。
		c.goSlow(func() {
			c.s.disposeAll("Browser.close from client")
			c.sendResult(m, nil)
		})
	case "Browser.getWindowForTarget":
		c.getWindowForTarget(m)
	case "Browser.getWindowBounds", "Browser.setWindowBounds", "Browser.setContentsSize":
		c.windowOp(m)
	case "Browser.setDownloadBehavior", "Browser.grantPermissions", "Browser.setPermission", "Storage.setCookies":
		c.goSlow(func() { c.contextScoped(m, true, "") })
	case "Browser.resetPermissions", "Browser.cancelDownload", "Storage.clearCookies":
		c.contextScoped(m, false, `{}`)
	case "Storage.getCookies":
		c.contextScoped(m, false, `{"cookies":[]}`)
	default:
		// Tracing / SystemInfo / Target.exposeDevToolsProtocol / Browser.crash など、
		// 他の Session に影響しうるブラウザレベルのメソッドは通さない。
		c.sendError(m, errNotPermitted())
	}
}

// handleScoped は sessionId 付きのコマンドを、自分の CDP セッションに限って通す。
func (c *client) handleScoped(m *clientMsg) {
	h := c.h
	h.mu.Lock()
	r := h.cdp[m.SessionID]
	ok := r != nil && r.owner == c.s
	h.mu.Unlock()
	if !ok {
		c.sendError(m, &proxyError{codeSessionUnknown, msgSessionUnknown})
		return
	}
	switch {
	case strings.HasPrefix(m.Method, "Target."):
		if !c.checkScopedTarget(m) {
			return
		}
	case strings.HasPrefix(m.Method, "Browser."):
		switch m.Method {
		case "Browser.getVersion":
		case "Browser.getWindowForTarget":
			c.getWindowForTarget(m)
			return
		case "Browser.getWindowBounds", "Browser.setWindowBounds", "Browser.setContentsSize":
			c.windowOp(m)
			return
		default:
			c.sendError(m, errNotPermitted())
			return
		}
	}
	switch m.Method {
	case "Storage.getCookies", "Storage.setCookies", "Storage.clearCookies":
		// Chrome はページセッション上の Storage.*Cookies で browserContextId を受け付けず（"only allowed for
		// Browser target"）、省略すると Chrome 本来の既定コンテキスト（daemon のもの）を読み書きする（実機で確認）。
		// 素通しすると他人のコンテキストに触れるので、ブラウザレベルの同じメソッドに置き換え、
		// Session の既定コンテキストを差し込んで（指定時は自分のものに限って）送る。応答は元の sessionId で返す。
		switch m.Method {
		case "Storage.setCookies":
			c.goSlow(func() { c.contextScoped(m, true, "") })
		case "Storage.getCookies":
			c.contextScoped(m, false, `{"cookies":[]}`)
		default:
			c.contextScoped(m, false, `{}`)
		}
		return
	}
	// キー名の文字は JSON の Unicode エスケープ（バックスラッシュ u と 16 進 4 桁）でも書けるので、
	// バックスラッシュを含むときは文字列検索で済ませずに必ず解析して確かめる。
	if bytes.Contains(m.Params, []byte(`"browserContextId"`)) || bytes.IndexByte(m.Params, '\\') >= 0 {
		p, err := paramsObject(m.Params)
		if err != nil {
			c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
			return
		}
		if id := getString(p, "browserContextId"); id != "" {
			h.mu.Lock()
			owned := h.ownsContextLocked(c.s, id)
			h.mu.Unlock()
			if !owned {
				c.sendError(m, errContextNotFound(id))
				return
			}
		}
	}
	h.forward(c, m, m.Params, nil, nil)
}

// checkScopedTarget は sessionId 付きの Target.* を検査する。通してよければ true（拒否時はエラーを送信済み）。
func (c *client) checkScopedTarget(m *clientMsg) bool {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return false
	}
	h := c.h
	ownTarget := func(id string) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.ownsTargetLocked(c.s, id)
	}
	switch m.Method {
	case "Target.setAutoAttach":
		if getBool(p, "autoAttach") && !getBool(p, "flatten") {
			c.sendError(m, &proxyError{codeServerError, msgFlattenOnly})
			return false
		}
		return true
	case "Target.autoAttachRelated", "Target.activateTarget", "Target.closeTarget":
		if !ownTarget(getString(p, "targetId")) {
			c.sendError(m, errTargetNotFound())
			return false
		}
		return true
	case "Target.getTargetInfo":
		if id := getString(p, "targetId"); id != "" && !ownTarget(id) {
			c.sendError(m, errTargetNotFound())
			return false
		}
		return true
	case "Target.detachFromTarget":
		if sid := getString(p, "sessionId"); sid != "" {
			h.mu.Lock()
			r := h.cdp[sid]
			ok := r != nil && r.owner == c.s
			h.mu.Unlock()
			if !ok {
				c.sendError(m, &proxyError{codeSessionUnknown, msgSessionUnknown})
				return false
			}
		} else if id := getString(p, "targetId"); id != "" && !ownTarget(id) {
			c.sendError(m, errTargetNotFound())
			return false
		}
		return true
	}
	c.sendError(m, errNotPermitted())
	return false
}

// setDiscoverTargets はクライアントごとに discover を模倣する。有効化したときは既存の自分のターゲットについて
// Chrome と同じく targetCreated を合成して送る（応答より前に）。
func (c *client) setDiscoverTargets(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	discover := getBool(p, "discover")
	filter := parseFilter(p["filter"])
	h := c.h
	h.mu.Lock()
	defer h.mu.Unlock()
	c.discover = discover
	c.discoverFilter = filter
	if discover {
		for _, t := range h.sortedTargetsLocked(c.s) {
			if filter.matches(t.typ) {
				c.send(buildEvent("Target.targetCreated", "", struct {
					TargetInfo json.RawMessage `json:"targetInfo"`
				}{t.info}))
			}
		}
	}
	c.sendResult(m, nil)
}

// existingAttachable は、ブラウザレベルの自動アタッチを有効にしたとき既存ターゲットとしてアタッチされる種別か。
func existingAttachable(f targetFilter, typ string) bool {
	switch typ {
	case "tab", "service_worker", "shared_worker":
		return f.matches(typ)
	case "page":
		return f.matches("page") && !f.matches("tab")
	}
	return false
}

// setAutoAttach はブラウザレベルの自動アタッチをクライアントごとに模倣する。
// 上流は Hub が一度だけ有効にしてある。有効化時は既存の自分のターゲットにクライアントの代わりに
// アタッチし、その attachedToTarget を応答より前に届ける（Chrome と同じ順序）。
func (c *client) setAutoAttach(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	auto := getBool(p, "autoAttach")
	if auto && !getBool(p, "flatten") {
		c.sendError(m, &proxyError{codeServerError, msgFlattenOnly})
		return
	}
	h := c.h
	h.mu.Lock()
	c.autoAttach = auto
	c.waitForDebugger = getBool(p, "waitForDebuggerOnStart")
	c.autoFilter = parseFilter(p["filter"])
	gen := h.gen
	ready := h.alive && h.initDone
	var todo []string
	if auto && ready {
		for _, t := range h.sortedTargetsLocked(c.s) {
			if t.typ == "browser" || !existingAttachable(c.autoFilter, t.typ) ||
				h.clientHasTargetLocked(c, t.id) || h.attachPendingLocked(c, t.id) {
				continue
			}
			h.pendingAttach[t.id] = append(h.pendingAttach[t.id], c)
			todo = append(todo, t.id)
		}
	}
	h.mu.Unlock()
	for _, id := range todo {
		h.attachOnBehalf(gen, c, id)
	}
	c.sendResult(m, nil)
}

func (c *client) getBrowserContexts(m *clientMsg) {
	h := c.h
	h.mu.Lock()
	ids := []string{}
	for id, r := range h.contexts {
		if r.owner == c.s && !r.disposed && !r.isDefault {
			ids = append(ids, id)
		}
	}
	def := c.s.defaultCtx
	if def == "" {
		def = h.defaultCtxID
	}
	h.mu.Unlock()
	sort.Strings(ids)
	res := map[string]any{"browserContextIds": ids}
	if def != "" {
		res["defaultBrowserContextId"] = def
	}
	c.sendResult(m, mustJSON(res))
}

func (c *client) createBrowserContext(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	// パイプ接続では「切断時に破棄」の意味が変わるので常に false にする（破棄は Session が管理する）。
	p["disposeOnDetach"] = json.RawMessage("false")
	s, h := c.s, c.h
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	h.mu.Lock()
	if s.closed {
		h.mu.Unlock()
		c.sendError(m, errNotPermitted())
		return
	}
	err = s.checkContextLimitLocked()
	h.mu.Unlock()
	if err != nil {
		c.sendError(m, err)
		return
	}
	if err := s.admit(); err != nil {
		c.sendError(m, err)
		return
	}
	ctx, cancel := c.slowCtx()
	defer cancel()
	gen, err := h.waitReady(ctx)
	if err != nil {
		c.sendError(m, err)
		return
	}
	res, err := h.call(ctx, gen, "", "Target.createBrowserContext", mustJSON(p))
	if err != nil {
		c.sendError(m, err)
		return
	}
	var r struct {
		ID string `json:"browserContextId"`
	}
	_ = json.Unmarshal(res, &r)
	h.mu.Lock()
	sameGen := gen == h.gen && h.alive
	ok := r.ID != "" && sameGen && !s.closed
	if ok {
		h.contexts[r.ID] = &ctxRec{id: r.ID, owner: s}
	}
	h.mu.Unlock()
	if !ok {
		if r.ID != "" && sameGen {
			// 作成中に Session が閉じられた。作ったコンテキストを残さない。
			_ = h.callQuiet(gen, "", "Target.disposeBrowserContext", mustJSON(map[string]string{"browserContextId": r.ID}))
		}
		c.sendError(m, errBrowserGone())
		return
	}
	c.sendResult(m, res)
}

func (c *client) disposeBrowserContext(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	id := getString(p, "browserContextId")
	h := c.h
	h.mu.Lock()
	owned := h.ownsContextLocked(c.s, id)
	h.mu.Unlock()
	if !owned {
		c.sendError(m, errContextNotFound(id))
		return
	}
	h.forward(c, m, m.Params, func(res json.RawMessage) (json.RawMessage, error) {
		h.mu.Lock()
		if r := h.contexts[id]; r != nil && r.owner == c.s {
			r.disposed = true
			if c.s.defaultCtx == id {
				c.s.defaultCtx = ""
			}
			h.gcContextLocked(id)
		}
		h.mu.Unlock()
		return res, nil
	}, nil)
}

// isDefaultAliasLocked は「既定コンテキスト」を指す id か（空・Chrome 本来の既定・Session の既定）。
func (c *client) isDefaultAliasLocked(id string) bool {
	return id == "" || (c.h.defaultCtxID != "" && id == c.h.defaultCtxID) || (c.s.defaultCtx != "" && id == c.s.defaultCtx)
}

// createTarget は browserContextId を Session のコンテキストに差し替えて転送する。
func (c *client) createTarget(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	s, h := c.s, c.h
	ctxID := getString(p, "browserContextId")
	h.mu.Lock()
	alias := c.isDefaultAliasLocked(ctxID)
	owned := h.ownsContextLocked(s, ctxID)
	h.mu.Unlock()
	ctx, cancel := c.slowCtx()
	defer cancel()
	if alias {
		id, err := s.ensureDefaultContext(ctx)
		if err != nil {
			c.sendError(m, err)
			return
		}
		ctxID = id
	} else if !owned {
		c.sendError(m, errContextNotFound(ctxID))
		return
	}
	if _, err := h.waitReady(ctx); err != nil {
		c.sendError(m, err)
		return
	}
	h.mu.Lock()
	rec := h.contexts[ctxID]
	if rec == nil || rec.owner != s || rec.disposed {
		h.mu.Unlock()
		c.sendError(m, errContextNotFound(ctxID))
		return
	}
	if n := h.countPagesLocked(ctxID) + rec.inflight; n >= s.opts.MaxPagesPerContext {
		h.mu.Unlock()
		c.sendError(m, &proxyError{codeServerError,
			"devpool: page limit per browser context reached (" + strconv.Itoa(s.opts.MaxPagesPerContext) + ")"})
		return
	}
	rec.inflight++
	h.mu.Unlock()
	finish := func() {
		h.mu.Lock()
		rec.inflight--
		h.mu.Unlock()
	}
	setString(p, "browserContextId", ctxID)
	h.forward(c, m, mustJSON(p), func(res json.RawMessage) (json.RawMessage, error) {
		finish()
		return res, nil
	}, finish)
}

// getTargets は応答を自分のターゲット（と browser ターゲット）だけに絞る。
func (c *client) getTargets(m *clientMsg) {
	h := c.h
	h.forward(c, m, m.Params, func(res json.RawMessage) (json.RawMessage, error) {
		var r struct {
			TargetInfos []json.RawMessage `json:"targetInfos"`
		}
		if err := json.Unmarshal(res, &r); err != nil {
			return nil, &proxyError{codeServerError, "invalid getTargets response"}
		}
		out := make([]json.RawMessage, 0, len(r.TargetInfos))
		h.mu.Lock()
		for _, raw := range r.TargetInfos {
			var ti targetInfo
			if json.Unmarshal(raw, &ti) != nil {
				continue
			}
			if ti.Type == "browser" || h.ownerOfCtxLocked(ti.BrowserContextID) == c.s {
				out = append(out, raw)
			}
		}
		h.mu.Unlock()
		return mustJSON(map[string]any{"targetInfos": out}), nil
	}, nil)
}

func (c *client) getTargetInfo(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	if id := getString(p, "targetId"); id != "" {
		h := c.h
		h.mu.Lock()
		owned := h.ownsTargetLocked(c.s, id)
		h.mu.Unlock()
		if !owned {
			c.sendError(m, errTargetNotFound())
			return
		}
	}
	c.h.forward(c, m, m.Params, nil, nil)
}

func (c *client) attachToTarget(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	id := getString(p, "targetId")
	h := c.h
	h.mu.Lock()
	owned := h.ownsTargetLocked(c.s, id)
	if owned && getBool(p, "flatten") {
		h.pendingAttach[id] = append(h.pendingAttach[id], c)
	}
	h.mu.Unlock()
	if !owned {
		c.sendError(m, errTargetNotFound())
		return
	}
	if !getBool(p, "flatten") {
		c.sendError(m, &proxyError{codeServerError, msgFlattenOnly})
		return
	}
	h.forward(c, m, m.Params, nil, func() {
		h.mu.Lock()
		h.removePendingAttachLocked(id, c)
		h.mu.Unlock()
	})
}

func (c *client) ownTargetOp(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	h := c.h
	h.mu.Lock()
	owned := h.ownsTargetLocked(c.s, getString(p, "targetId"))
	h.mu.Unlock()
	if !owned {
		c.sendError(m, errTargetNotFound())
		return
	}
	h.forward(c, m, m.Params, nil, nil)
}

func (c *client) detachFromTarget(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	h := c.h
	sid := getString(p, "sessionId")
	tid := getString(p, "targetId")
	h.mu.Lock()
	var ok bool
	switch {
	case sid != "":
		r := h.cdp[sid]
		ok = r != nil && r.owner == c.s
	case tid != "":
		ok = h.ownsTargetLocked(c.s, tid)
	}
	h.mu.Unlock()
	if !ok {
		c.sendError(m, &proxyError{codeSessionUnknown, msgSessionUnknown})
		return
	}
	h.forward(c, m, m.Params, nil, nil)
}

// getWindowForTarget は自分のターゲットのウィンドウだけを問い合わせ、得た windowId を記録する。
func (c *client) getWindowForTarget(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	h := c.h
	tid := getString(p, "targetId")
	if tid != "" || m.SessionID == "" {
		h.mu.Lock()
		owned := h.ownsTargetLocked(c.s, tid)
		h.mu.Unlock()
		if !owned {
			c.sendError(m, errTargetNotFound())
			return
		}
	}
	h.forward(c, m, m.Params, func(res json.RawMessage) (json.RawMessage, error) {
		var r struct {
			WindowID int64 `json:"windowId"`
		}
		if json.Unmarshal(res, &r) == nil {
			h.mu.Lock()
			c.s.windows[r.WindowID] = true
			h.mu.Unlock()
		}
		return res, nil
	}, nil)
}

// windowOp は getWindowForTarget で得た自分のウィンドウに対する操作だけを通す。
func (c *client) windowOp(m *clientMsg) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	wid, ok := getInt(p, "windowId")
	h := c.h
	h.mu.Lock()
	allowed := ok && c.s.windows[wid]
	h.mu.Unlock()
	if !allowed {
		c.sendError(m, &proxyError{codeServerError, "Browser window not found"})
		return
	}
	h.forward(c, m, m.Params, nil, nil)
}

// contextScoped は browserContextId を取るメソッドを、自分のコンテキストに限定してブラウザレベルで送る
// （ページセッション上の Storage の Cookie 系もブラウザレベルに置き換える。応答は元の sessionId で返す）。
// 省略（または既定コンテキスト指定）なら Session の既定コンテキストを差し込む。既定コンテキストが
// まだ無いとき、create=false なら上流に送らず empty を返す（読み取り系はコンテキストを作らない）。
func (c *client) contextScoped(m *clientMsg, create bool, empty string) {
	p, err := paramsObject(m.Params)
	if err != nil {
		c.sendError(m, &proxyError{codeInvalidParams, "invalid params"})
		return
	}
	h := c.h
	id := getString(p, "browserContextId")
	h.mu.Lock()
	alias := c.isDefaultAliasLocked(id)
	def := c.s.defaultCtx
	owned := h.ownsContextLocked(c.s, id)
	h.mu.Unlock()
	if alias {
		if def == "" {
			if !create {
				c.sendResult(m, json.RawMessage(empty))
				return
			}
			ctx, cancel := c.slowCtx()
			defer cancel()
			d, err := c.s.ensureDefaultContext(ctx)
			if err != nil {
				c.sendError(m, err)
				return
			}
			def = d
		}
		setString(p, "browserContextId", def)
	} else if !owned {
		c.sendError(m, errContextNotFound(id))
		return
	}
	h.forwardAs(c, m, "", mustJSON(p), nil, nil)
}
