package cdpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// ErrHubClosed は Close 済みの Hub への操作で返す。
var ErrHubClosed = errors.New("cdpproxy: hub closed")

// HubOptions は Hub の設定。
type HubOptions struct {
	// IDs は上流 id の払い出し器。nil なら NewRangeAllocator(DefaultIDBase)。
	IDs IDAllocator
	// Logger はログ出力先（nil なら捨てる）。メソッド名だけを記録し、params は記録しない。
	Logger *slog.Logger
	// CallTimeout は Hub 自身が上流に送るコマンドの応答待ち上限（既定 15 秒）。
	CallTimeout time.Duration
	// UpstreamWait はブラウザのリサイクル中に、コンテキスト生成などを新しいブラウザの準備完了まで待つ上限（既定 30 秒）。
	UpstreamWait time.Duration
}

// Hub は 1 つの上流ブラウザ（1 本のパイプ接続）につき 1 つ作り、複数の Session を束ねる。
//
// 上流には一度だけ Target.setDiscoverTargets（全種別）と、flatten・waitForDebuggerOnStart 付きの
// Target.setAutoAttach を送り、届いたメッセージを次の規則で各 Session（のクライアント接続）へ振り分ける。
//   - 応答: 払い出した上流 id で照合し、元のクライアント id に戻して返す
//   - sessionId 付きのイベント: その CDP セッションを持つクライアントへ
//   - ブラウザレベルの Target.targetCreated/targetInfoChanged/targetDestroyed/targetCrashed:
//     targetInfo.browserContextId を所有する Session のうち、discover を有効にしたクライアントへ
//   - Target.attachedToTarget/detachedFromTarget: コンテキストの所有者へ（入れ子の flatten 自動アタッチは
//     親 sessionId の所有者へ）。新しい CDP セッションの所有者を記録する
//   - それ以外のブラウザレベルのイベント: 破棄
//
// Hub は上流接続のブラウザレベルの Target discovery / auto-attach の設定を専有する前提で動く。
// daemon が同じパイプで setAutoAttach などを変更してはならない。どの Session にも属さないターゲット
// （daemon 自身が既定コンテキストに作ったページなど）が自動アタッチされた場合は、
// Runtime.runIfWaitingForDebugger で再開してから切り離す。
type Hub struct {
	ids          IDAllocator
	log          *slog.Logger
	callTimeout  time.Duration
	upstreamWait time.Duration

	rebindMu sync.Mutex

	mu          sync.Mutex
	closed      bool
	closeCh     chan struct{}
	up          Upstream
	upCancel    func()
	gen         uint64
	alive       bool // 現在の上流が生きている
	initDone    bool // 現在の上流の初期化（discover / auto-attach）が完了した
	ready       chan struct{}
	readyClosed bool
	// defaultCtxID は Chrome 本来の既定コンテキストの id。クライアントがこれを指定した場合は
	// Session の既定コンテキストの別名として扱う。
	defaultCtxID string
	version      json.RawMessage // Browser.getVersion の結果（世代ごとにキャッシュ）

	pending       map[int64]*pendingCall
	sessions      map[*Session]struct{}
	contexts      map[string]*ctxRec
	targets       map[string]*targetRec
	cdp           map[string]*cdpRec
	pendingAttach map[string][]*client // targetId → 明示アタッチを待っているクライアント（先着順）
	seq           uint64
	// internal は Hub.Call による daemon 自身のアタッチを表す番兵（接続を持たないクライアント）。
	internal *client
}

type pendingCall struct {
	gen       uint64
	client    *client
	origID    json.RawMessage
	sessionID string
	method    string
	onResult  func(json.RawMessage) (json.RawMessage, error)
	onError   func()
	done      chan callReply // Hub 内部の呼び出しのとき
}

type callReply struct {
	result json.RawMessage
	err    error
}

// ctxRec はブラウザコンテキストの所有記録。
type ctxRec struct {
	id        string
	owner     *Session
	isDefault bool // Session の既定コンテキスト（遅延生成したもの）
	disposed  bool // 破棄を要求済み（ターゲットの破棄イベントの配送のため記録は残す）
	inflight  int  // 応答待ちの createTarget 数（ページ数上限の判定用）
}

// targetRec は上流のターゲットの記録。
type targetRec struct {
	id   string
	typ  string
	ctx  string
	info json.RawMessage // 最新の TargetInfo（生 JSON）
	seq  uint64
}

// cdpRec は上流の CDP セッション（flatten）の記録。
type cdpRec struct {
	id       string
	targetID string
	parent   string // 入れ子の自動アタッチなら親の sessionId
	owner    *Session
	client   *client // nil なら Hub 所有（再開・切断待ち）か daemon 専用
	internal bool    // Hub.Call で daemon が作ったセッション（Hub は切り離さない。イベントは捨てる）
}

// NewHub は Hub を作る。up が nil でなければ Rebind(up) まで行い、その初期化エラーを返す
// （エラーでも Hub は返すので、あとで Rebind し直せる）。
func NewHub(up Upstream, opts HubOptions) (*Hub, error) {
	h := &Hub{
		ids:           opts.IDs,
		log:           opts.Logger,
		callTimeout:   opts.CallTimeout,
		upstreamWait:  opts.UpstreamWait,
		closeCh:       make(chan struct{}),
		ready:         make(chan struct{}),
		pending:       map[int64]*pendingCall{},
		sessions:      map[*Session]struct{}{},
		contexts:      map[string]*ctxRec{},
		targets:       map[string]*targetRec{},
		cdp:           map[string]*cdpRec{},
		pendingAttach: map[string][]*client{},
		internal:      &client{done: make(chan struct{})},
	}
	if h.ids == nil {
		h.ids = NewRangeAllocator(DefaultIDBase)
	}
	if h.log == nil {
		h.log = slog.New(slog.DiscardHandler)
	}
	if h.callTimeout <= 0 {
		h.callTimeout = 15 * time.Second
	}
	if h.upstreamWait <= 0 {
		h.upstreamWait = 30 * time.Second
	}
	if up != nil {
		return h, h.Rebind(up)
	}
	return h, nil
}

// Rebind は Hub を新しい上流ブラウザにつなぎ直す。前の上流が生きていれば切り離し、
// 各クライアントへ自分のターゲットの破棄イベントを送ってから、新しい上流を初期化する。
// クライアントの WebSocket 接続は維持され、以後の createTarget は新しいブラウザにコンテキストを作る。
func (h *Hub) Rebind(up Upstream) error {
	if up == nil {
		return errors.New("cdpproxy: nil upstream")
	}
	h.rebindMu.Lock()
	defer h.rebindMu.Unlock()

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrHubClosed
	}
	oldGen, hadAlive := h.gen, h.alive
	h.mu.Unlock()
	if hadAlive {
		h.upstreamGone(oldGen, "rebind")
	}

	h.mu.Lock()
	h.gen++
	gen := h.gen
	h.up = up
	h.alive = true
	h.initDone = false
	h.defaultCtxID = ""
	h.version = nil
	h.mu.Unlock()

	cancel := up.Subscribe(func(msg []byte) { h.onUpstream(gen, msg) })
	h.mu.Lock()
	if h.gen == gen && h.alive {
		h.upCancel = cancel
		cancel = nil
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
		return errBrowserGone()
	}
	go h.watchDone(gen, up)
	return h.initUpstream(gen)
}

func (h *Hub) initUpstream(gen uint64) error {
	ctx, cancel := context.WithTimeout(context.Background(), h.callTimeout)
	defer cancel()
	if _, err := h.call(ctx, gen, "", "Target.setDiscoverTargets",
		json.RawMessage(`{"discover":true,"filter":[{}]}`)); err != nil {
		return errors.New("cdpproxy: Target.setDiscoverTargets: " + err.Error())
	}
	// Puppeteer と同じく、ページは tab の子として（tab セッション上の自動アタッチで）つなぐ。
	if _, err := h.call(ctx, gen, "", "Target.setAutoAttach",
		json.RawMessage(`{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":true,"filter":[{"type":"page","exclude":true},{}]}`)); err != nil {
		return errors.New("cdpproxy: Target.setAutoAttach: " + err.Error())
	}
	res, err := h.call(ctx, gen, "", "Target.getBrowserContexts", nil)
	if err != nil {
		return errors.New("cdpproxy: Target.getBrowserContexts: " + err.Error())
	}
	var bc struct {
		Default string `json:"defaultBrowserContextId"`
	}
	_ = json.Unmarshal(res, &bc)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gen != gen || !h.alive {
		return errBrowserGone()
	}
	h.defaultCtxID = bc.Default
	h.initDone = true
	if !h.readyClosed {
		close(h.ready)
		h.readyClosed = true
	}
	h.log.Info("cdpproxy: upstream ready", "generation", gen)
	return nil
}

func (h *Hub) watchDone(gen uint64, up Upstream) {
	select {
	case <-up.Done():
		h.upstreamGone(gen, "upstream done")
	case <-h.closeCh:
	}
}

// upstreamGone は上流がいなくなったときの後始末をする（自分のターゲットの破棄を各クライアントに通知し、
// 所有記録を忘れ、応答待ちのコマンドをエラーで終える）。
func (h *Hub) upstreamGone(gen uint64, reason string) {
	h.mu.Lock()
	if gen != h.gen || !h.alive {
		h.mu.Unlock()
		return
	}
	h.alive = false
	h.initDone = false
	cancel := h.upCancel
	h.upCancel = nil
	pend := h.pending
	h.pending = map[int64]*pendingCall{}

	for s := range h.sessions {
		for _, c := range s.clients {
			if c.closed {
				continue
			}
			// 入れ子の深いセッションから順に detachedFromTarget を送る。
			var recs []*cdpRec
			for _, r := range h.cdp {
				if r.client == c {
					recs = append(recs, r)
				}
			}
			sort.Slice(recs, func(i, j int) bool { return h.depth(recs[i]) > h.depth(recs[j]) })
			for _, r := range recs {
				c.send(buildEvent("Target.detachedFromTarget", r.parent,
					map[string]string{"sessionId": r.id, "targetId": r.targetID}))
			}
			if c.discover {
				for _, t := range h.sortedTargetsLocked(s) {
					if t.typ != "browser" && c.discoverFilter.matches(t.typ) {
						c.send(buildEvent("Target.targetDestroyed", "", map[string]string{"targetId": t.id}))
					}
				}
			}
		}
		s.defaultCtx = ""
		s.windows = map[int64]bool{}
	}
	h.contexts = map[string]*ctxRec{}
	h.targets = map[string]*targetRec{}
	h.cdp = map[string]*cdpRec{}
	h.pendingAttach = map[string][]*client{}
	h.version = nil
	if !h.readyClosed {
		close(h.ready)
	}
	h.ready = make(chan struct{})
	h.readyClosed = false
	h.mu.Unlock()

	h.log.Warn("cdpproxy: upstream gone", "generation", gen, "reason", reason)
	if cancel != nil {
		cancel()
	}
	for _, p := range pend {
		if p.done != nil {
			p.done <- callReply{err: errBrowserGone()}
			continue
		}
		if p.onError != nil {
			p.onError()
		}
		if p.client != nil {
			p.client.send(buildErrorRaw(p.origID, p.sessionID, errorObjectFor(errBrowserGone())))
		}
	}
}

// Close はすべての Session を閉じ、上流の購読をやめる（上流ブラウザ自体は閉じない）。
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	var ss []*Session
	for s := range h.sessions {
		ss = append(ss, s)
	}
	h.mu.Unlock()
	for _, s := range ss {
		_ = s.Close()
	}
	h.mu.Lock()
	cancel := h.upCancel
	h.upCancel = nil
	h.alive = false
	pend := h.pending
	h.pending = map[int64]*pendingCall{}
	close(h.closeCh)
	if !h.readyClosed {
		close(h.ready)
		h.readyClosed = true
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, p := range pend {
		if p.done != nil {
			p.done <- callReply{err: ErrHubClosed}
		}
	}
	return nil
}

// waitReady は上流の準備完了を待ち、その世代を返す。
func (h *Hub) waitReady(ctx context.Context) (uint64, error) {
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return 0, ErrHubClosed
		}
		if h.alive && h.initDone {
			g := h.gen
			h.mu.Unlock()
			return g, nil
		}
		ch := h.ready
		h.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return 0, errBrowserGone()
		}
	}
}

func (h *Hub) takePending(id int64) *pendingCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.pending[id]
	delete(h.pending, id)
	return p
}

// call は Hub 自身のコマンドを指定世代の上流に送り、応答を待つ。
func (h *Hub) call(ctx context.Context, gen uint64, sessionID, method string, params json.RawMessage) (json.RawMessage, error) {
	h.mu.Lock()
	if gen != h.gen || !h.alive {
		h.mu.Unlock()
		return nil, errBrowserGone()
	}
	up := h.up
	id := h.ids.NextID()
	p := &pendingCall{gen: gen, method: method, done: make(chan callReply, 1)}
	h.pending[id] = p
	h.mu.Unlock()
	if err := up.Send(buildRequest(id, method, sessionID, params)); err != nil {
		h.takePending(id)
		return nil, err
	}
	select {
	case r := <-p.done:
		return r.result, r.err
	case <-ctx.Done():
		h.takePending(id)
		return nil, ctx.Err()
	}
}

// callQuiet は結果を使わない内部コマンドを送る（エラーはログのみ）。
func (h *Hub) callQuiet(gen uint64, sessionID, method string, params json.RawMessage) error {
	ctx, cancel := context.WithTimeout(context.Background(), h.callTimeout)
	defer cancel()
	_, err := h.call(ctx, gen, sessionID, method, params)
	if err != nil {
		h.log.Debug("cdpproxy: internal command failed", "method", method, "err", err)
	}
	return err
}

// Call は daemon 自身のコマンドを Hub 経由で現在の上流へ送り、応答を待つ（id は Hub が払い出す）。
// 上流の準備ができていなければ ctx の期限まで待つ。ブラウザレベルの Target.attachToTarget（flatten）で
// 得た CDP セッションは daemon 専用として記録し、Hub は切り離さない（そのセッションのイベントは届かない）。
// daemon が Hub を通さずに同じパイプへ Target.attachToTarget / setAutoAttach / setDiscoverTargets を
// 送ると、Hub の振り分けと衝突する（Hub は所有者不明のセッションを切り離す）ので、この Call を使うこと。
func (h *Hub) Call(ctx context.Context, sessionID, method string, params json.RawMessage) (json.RawMessage, error) {
	gen, err := h.waitReady(ctx)
	if err != nil {
		return nil, err
	}
	targetID := ""
	if method == "Target.attachToTarget" && sessionID == "" {
		if p, err := paramsObject(params); err == nil {
			targetID = getString(p, "targetId")
		}
		if targetID != "" {
			h.mu.Lock()
			h.pendingAttach[targetID] = append(h.pendingAttach[targetID], h.internal)
			h.mu.Unlock()
		}
	}
	res, err := h.call(ctx, gen, sessionID, method, params)
	if err != nil && targetID != "" {
		h.mu.Lock()
		h.removePendingAttachLocked(targetID, h.internal)
		h.mu.Unlock()
	}
	return res, err
}

// forward はクライアントのコマンドを上流へ転送する。応答は onUpstream が元の id に戻して返す。
func (h *Hub) forward(c *client, m *clientMsg, params json.RawMessage,
	onResult func(json.RawMessage) (json.RawMessage, error), onError func()) {
	h.forwardAs(c, m, m.SessionID, params, onResult, onError)
}

// forwardAs は上流へは upSessionID（"" ならブラウザレベル）で送り、応答はクライアントの元の sessionId で返す。
func (h *Hub) forwardAs(c *client, m *clientMsg, upSessionID string, params json.RawMessage,
	onResult func(json.RawMessage) (json.RawMessage, error), onError func()) {
	h.mu.Lock()
	if !h.alive || !h.initDone {
		h.mu.Unlock()
		if onError != nil {
			onError()
		}
		c.sendError(m, errBrowserGone())
		return
	}
	up, gen := h.up, h.gen
	id := h.ids.NextID()
	h.pending[id] = &pendingCall{gen: gen, client: c, origID: m.ID, sessionID: m.SessionID,
		method: m.Method, onResult: onResult, onError: onError}
	h.mu.Unlock()
	if err := up.Send(buildRequest(id, m.Method, upSessionID, params)); err != nil {
		if h.takePending(id) != nil {
			if onError != nil {
				onError()
			}
			c.sendError(m, errBrowserGone())
		}
	}
}

// onUpstream は上流から届いたメッセージを振り分ける（Upstream の購読コールバック）。
func (h *Hub) onUpstream(gen uint64, raw []byte) {
	var m upMsg
	if err := json.Unmarshal(raw, &m); err != nil {
		return
	}
	h.mu.Lock()
	current := gen == h.gen && h.alive
	h.mu.Unlock()
	if !current {
		return
	}
	if m.ID != nil {
		h.onResponse(gen, *m.ID, &m)
		return
	}
	if m.Method == "" {
		return
	}
	if m.SessionID != "" {
		h.onSessionEvent(gen, raw, &m)
		return
	}
	switch m.Method {
	case "Target.targetCreated", "Target.targetInfoChanged":
		h.onTargetInfo(gen, raw, &m)
	case "Target.targetDestroyed", "Target.targetCrashed":
		h.onTargetGone(raw, &m)
	case "Target.attachedToTarget":
		h.onAttached(gen, raw, &m)
	case "Target.detachedFromTarget":
		h.onDetached(raw, &m)
	default:
		// その他のブラウザレベルのイベント（Browser.downloadWillBegin など）は破棄する。
	}
}

func (h *Hub) onResponse(gen uint64, id int64, m *upMsg) {
	h.mu.Lock()
	p := h.pending[id]
	if p == nil || p.gen != gen {
		// daemon 自身のコマンドの応答など、Hub が払い出していない id は無視する。
		h.mu.Unlock()
		return
	}
	delete(h.pending, id)
	h.mu.Unlock()
	if p.done != nil {
		if len(m.Error) > 0 {
			p.done <- callReply{err: &upstreamError{raw: m.Error}}
		} else {
			p.done <- callReply{result: m.Result}
		}
		return
	}
	c := p.client
	if len(m.Error) > 0 {
		if p.onError != nil {
			p.onError()
		}
		c.send(buildErrorRaw(p.origID, p.sessionID, m.Error))
		return
	}
	res := m.Result
	if p.onResult != nil {
		r2, err := p.onResult(res)
		if err != nil {
			c.send(buildErrorRaw(p.origID, p.sessionID, errorObjectFor(err)))
			return
		}
		res = r2
	}
	c.send(buildResponse(p.origID, p.sessionID, res))
}

// onSessionEvent は sessionId 付きのイベントを、その CDP セッションを持つクライアントへ送る。
func (h *Hub) onSessionEvent(gen uint64, raw []byte, m *upMsg) {
	switch m.Method {
	case "Target.attachedToTarget":
		// 入れ子の flatten 自動アタッチ。親セッションの所有者が子も所有する。
		var p struct {
			SessionID  string     `json:"sessionId"`
			TargetInfo targetInfo `json:"targetInfo"`
			Waiting    bool       `json:"waitingForDebugger"`
		}
		_ = json.Unmarshal(m.Params, &p)
		h.mu.Lock()
		parent := h.cdp[m.SessionID]
		if parent == nil || p.SessionID == "" {
			h.mu.Unlock()
			return
		}
		cl := parent.client
		if cl != nil && cl.closed {
			cl = nil
		}
		h.cdp[p.SessionID] = &cdpRec{id: p.SessionID, targetID: p.TargetInfo.TargetID, parent: m.SessionID,
			owner: parent.owner, client: cl}
		if cl != nil {
			cl.send(raw)
		}
		h.mu.Unlock()
		if cl == nil {
			// 親が Hub 所有（切断待ち）なら子も再開して切り離す。
			go h.resumeAndDetach(gen, p.SessionID, m.SessionID, p.Waiting)
		}
	case "Target.detachedFromTarget":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		h.mu.Lock()
		var cl *client
		if r := h.cdp[p.SessionID]; r != nil {
			cl = r.client
		} else if parent := h.cdp[m.SessionID]; parent != nil {
			cl = parent.client
		}
		h.forgetSessionLocked(p.SessionID)
		if cl != nil && !cl.closed {
			cl.send(raw)
		}
		h.mu.Unlock()
	default:
		h.mu.Lock()
		if r := h.cdp[m.SessionID]; r != nil && r.client != nil && !r.client.closed {
			r.client.send(raw)
		}
		h.mu.Unlock()
	}
}

// onTargetInfo はターゲットの作成・更新イベントを記録し、所有 Session の discover クライアントへ送る。
func (h *Hub) onTargetInfo(gen uint64, raw []byte, m *upMsg) {
	var p struct {
		TargetInfo json.RawMessage `json:"targetInfo"`
	}
	_ = json.Unmarshal(m.Params, &p)
	var ti targetInfo
	if err := json.Unmarshal(p.TargetInfo, &ti); err != nil || ti.TargetID == "" {
		return
	}
	var attachFor []*client
	h.mu.Lock()
	h.upsertTargetLocked(ti, p.TargetInfo)
	if ti.Type == "browser" {
		// browser ターゲットの情報は全員に見せてよい（アタッチは拒否する）。
		for s := range h.sessions {
			h.deliverDiscoveryLocked(s, ti.Type, raw)
		}
	} else if owner := h.ownerOfCtxLocked(ti.BrowserContextID); owner != nil {
		h.deliverDiscoveryLocked(owner, ti.Type, raw)
		if m.Method == "Target.targetCreated" && ti.Type == "page" {
			// tab を除外して page を直接自動アタッチしたいクライアント（filter 省略時の既定など）には、
			// 上流の自動アタッチでは届かないので明示的にアタッチする。
			for _, c := range owner.clients {
				if !c.closed && c.wantsDirectPages() && !h.clientHasTargetLocked(c, ti.TargetID) &&
					!h.attachPendingLocked(c, ti.TargetID) {
					h.pendingAttach[ti.TargetID] = append(h.pendingAttach[ti.TargetID], c)
					attachFor = append(attachFor, c)
				}
			}
		}
	}
	h.mu.Unlock()
	for _, c := range attachFor {
		go h.attachOnBehalf(gen, c, ti.TargetID)
	}
}

func (h *Hub) onTargetGone(raw []byte, m *upMsg) {
	var p struct {
		TargetID string `json:"targetId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.targets[p.TargetID]
	if t == nil {
		return
	}
	if t.typ == "browser" {
		for s := range h.sessions {
			h.deliverDiscoveryLocked(s, t.typ, raw)
		}
	} else if owner := h.ownerOfCtxLocked(t.ctx); owner != nil {
		h.deliverDiscoveryLocked(owner, t.typ, raw)
	}
	if m.Method == "Target.targetDestroyed" {
		delete(h.targets, p.TargetID)
		delete(h.pendingAttach, p.TargetID)
		h.gcContextLocked(t.ctx)
	}
}

// gcContextLocked は破棄要求済みでターゲットが残っていないコンテキストの記録を消す
// （破棄イベントの配送のために残していた記録が、アイドル回収の繰り返しで溜まらないようにする）。
func (h *Hub) gcContextLocked(ctxID string) {
	r := h.contexts[ctxID]
	if r == nil || !r.disposed || r.inflight > 0 {
		return
	}
	for _, t := range h.targets {
		if t.ctx == ctxID {
			return
		}
	}
	delete(h.contexts, ctxID)
}

// onAttached はブラウザレベルの Target.attachedToTarget を処理する。
func (h *Hub) onAttached(gen uint64, raw []byte, m *upMsg) {
	var p struct {
		SessionID  string          `json:"sessionId"`
		TargetInfo json.RawMessage `json:"targetInfo"`
		Waiting    bool            `json:"waitingForDebugger"`
	}
	_ = json.Unmarshal(m.Params, &p)
	var ti targetInfo
	_ = json.Unmarshal(p.TargetInfo, &ti)
	if p.SessionID == "" {
		return
	}
	h.mu.Lock()
	if ti.TargetID != "" {
		h.upsertTargetLocked(ti, p.TargetInfo)
	}
	owner := h.ownerOfCtxLocked(ti.BrowserContextID)
	if owner != nil && owner.closed {
		owner = nil
	}
	rec := &cdpRec{id: p.SessionID, targetID: ti.TargetID, owner: owner}
	h.cdp[p.SessionID] = rec

	// 明示的な attachToTarget（クライアント自身または代理）の結果。自動アタッチの新規ターゲットは
	// waitingForDebugger=true で届くので区別できる。
	if q := h.pendingAttach[ti.TargetID]; len(q) > 0 && !p.Waiting {
		c := q[0]
		if len(q) == 1 {
			delete(h.pendingAttach, ti.TargetID)
		} else {
			h.pendingAttach[ti.TargetID] = q[1:]
		}
		if c == h.internal {
			rec.internal = true
			h.mu.Unlock()
			return
		}
		if !c.closed && owner != nil && c.s == owner {
			rec.client = c
			c.send(raw)
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		go h.resumeAndDetach(gen, p.SessionID, "", false)
		return
	}
	if owner == nil {
		h.mu.Unlock()
		go h.resumeAndDetach(gen, p.SessionID, "", p.Waiting)
		return
	}
	var wants []*client
	for _, c := range owner.clients {
		if !c.closed && c.autoAttach && ti.Type != "browser" && c.autoFilter.matches(ti.Type) &&
			!h.clientHasTargetLocked(c, ti.TargetID) {
			wants = append(wants, c)
		}
	}
	if len(wants) == 0 {
		h.mu.Unlock()
		go h.resumeAndDetach(gen, p.SessionID, "", p.Waiting)
		return
	}
	first := wants[0]
	rec.client = first
	resume := false
	if p.Waiting && !first.waitForDebugger {
		// クライアントは停止状態での開始を求めていないので、代わりに再開する。
		first.send(rewriteWaiting(m.Params))
		resume = true
	} else {
		first.send(raw)
	}
	others := wants[1:]
	for _, c := range others {
		h.pendingAttach[ti.TargetID] = append(h.pendingAttach[ti.TargetID], c)
	}
	h.mu.Unlock()
	if resume {
		go func() { _ = h.callQuiet(gen, p.SessionID, "Runtime.runIfWaitingForDebugger", nil) }()
	}
	for _, c := range others {
		go h.attachOnBehalf(gen, c, ti.TargetID)
	}
}

func rewriteWaiting(params json.RawMessage) []byte {
	obj, err := paramsObject(params)
	if err != nil {
		return buildEvent("Target.attachedToTarget", "", json.RawMessage(params))
	}
	obj["waitingForDebugger"] = json.RawMessage("false")
	return buildEvent("Target.attachedToTarget", "", obj)
}

func (h *Hub) onDetached(raw []byte, m *upMsg) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.cdp[p.SessionID]
	h.forgetSessionLocked(p.SessionID)
	if r != nil && r.client != nil && !r.client.closed {
		r.client.send(raw)
	}
}

// forgetSessionLocked は CDP セッションとその子孫の記録を消す。
func (h *Hub) forgetSessionLocked(id string) {
	if _, ok := h.cdp[id]; !ok {
		return
	}
	delete(h.cdp, id)
	for cid, r := range h.cdp {
		if r.parent == id {
			h.forgetSessionLocked(cid)
		}
	}
}

func (h *Hub) depth(r *cdpRec) int {
	d := 0
	for r != nil && r.parent != "" && d < 16 {
		r = h.cdp[r.parent]
		d++
	}
	return d
}

// resumeAndDetach は誰も使わない CDP セッションを再開してから切り離す。
func (h *Hub) resumeAndDetach(gen uint64, sessionID, parentSessionID string, waiting bool) {
	if waiting {
		_ = h.callQuiet(gen, sessionID, "Runtime.runIfWaitingForDebugger", nil)
	}
	_ = h.callQuiet(gen, parentSessionID, "Target.detachFromTarget", mustJSON(map[string]string{"sessionId": sessionID}))
}

// attachOnBehalf はクライアントの代わりに Target.attachToTarget を送る（結果のイベントはそのクライアントに届く）。
func (h *Hub) attachOnBehalf(gen uint64, c *client, targetID string) {
	err := h.callQuiet(gen, "", "Target.attachToTarget", mustJSON(map[string]any{"targetId": targetID, "flatten": true}))
	if err != nil {
		h.mu.Lock()
		h.removePendingAttachLocked(targetID, c)
		h.mu.Unlock()
	}
}

func (h *Hub) removePendingAttachLocked(targetID string, c *client) {
	q := h.pendingAttach[targetID]
	for i, x := range q {
		if x == c {
			q = append(q[:i:i], q[i+1:]...)
			break
		}
	}
	if len(q) == 0 {
		delete(h.pendingAttach, targetID)
	} else {
		h.pendingAttach[targetID] = q
	}
}

func (h *Hub) attachPendingLocked(c *client, targetID string) bool {
	for _, x := range h.pendingAttach[targetID] {
		if x == c {
			return true
		}
	}
	return false
}

func (h *Hub) upsertTargetLocked(ti targetInfo, info json.RawMessage) {
	t := h.targets[ti.TargetID]
	if t == nil {
		h.seq++
		t = &targetRec{id: ti.TargetID, seq: h.seq}
		h.targets[ti.TargetID] = t
	}
	t.typ = ti.Type
	t.ctx = ti.BrowserContextID
	t.info = append(json.RawMessage(nil), info...)
}

func (h *Hub) deliverDiscoveryLocked(s *Session, typ string, raw []byte) {
	for _, c := range s.clients {
		if !c.closed && c.discover && c.discoverFilter.matches(typ) {
			c.send(raw)
		}
	}
}

// ownerOfCtxLocked はコンテキストの所有 Session（破棄要求済みでも配送のため返す）。
func (h *Hub) ownerOfCtxLocked(ctxID string) *Session {
	if ctxID == "" {
		return nil
	}
	if r := h.contexts[ctxID]; r != nil {
		return r.owner
	}
	return nil
}

// ownsContextLocked は s がまだ使えるコンテキストとして ctxID を持っているか。
func (h *Hub) ownsContextLocked(s *Session, ctxID string) bool {
	r := h.contexts[ctxID]
	return r != nil && r.owner == s && !r.disposed
}

// ownsTargetLocked は s のコンテキストに属するターゲットか。
func (h *Hub) ownsTargetLocked(s *Session, targetID string) bool {
	t := h.targets[targetID]
	if t == nil {
		return false
	}
	return h.ownerOfCtxLocked(t.ctx) == s
}

func (h *Hub) clientHasTargetLocked(c *client, targetID string) bool {
	for _, r := range h.cdp {
		if r.client == c && r.parent == "" && r.targetID == targetID {
			return true
		}
	}
	return false
}

// sortedTargetsLocked は s が所有するターゲットと browser ターゲットを作成順に返す。
func (h *Hub) sortedTargetsLocked(s *Session) []*targetRec {
	var out []*targetRec
	for _, t := range h.targets {
		if len(t.info) == 0 {
			continue
		}
		if t.typ == "browser" || h.ownerOfCtxLocked(t.ctx) == s {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out
}

func (h *Hub) countPagesLocked(ctxID string) int {
	n := 0
	for _, t := range h.targets {
		if t.ctx == ctxID && t.typ == "page" {
			n++
		}
	}
	return n
}

// browserVersion は Browser.getVersion の結果（世代ごとにキャッシュ）を返す。
func (h *Hub) browserVersion(ctx context.Context) (json.RawMessage, error) {
	h.mu.Lock()
	if v := h.version; v != nil && h.alive && h.initDone {
		h.mu.Unlock()
		return v, nil
	}
	h.mu.Unlock()
	gen, err := h.waitReady(ctx)
	if err != nil {
		return nil, err
	}
	res, err := h.call(ctx, gen, "", "Browser.getVersion", nil)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	if h.gen == gen {
		h.version = res
	}
	h.mu.Unlock()
	return res, nil
}
