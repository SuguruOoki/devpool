package cdpproxy

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SuguruOoki/devpool/internal/wsock"
)

// 既定の上限値。
const (
	DefaultMaxContexts        = 4
	DefaultMaxPagesPerContext = 8
	// activityNotifyInterval は OnActivity を呼ぶ最小間隔（メッセージごとに呼ぶと daemon の負荷になるため）。
	activityNotifyInterval = time.Second
	wsPathPrefix           = "/devtools/browser/"
)

// SessionOptions は Session の設定。
type SessionOptions struct {
	// Name と Agent はログ・表示用（例: worktree 名と "claude" / "codex"）。
	Name  string
	Agent string
	// MaxContexts は Session が同時に持てるブラウザコンテキスト数（既定コンテキストを含む。0 以下は DefaultMaxContexts）。
	MaxContexts int
	// MaxPagesPerContext は 1 コンテキストあたりのページ数上限（0 以下は DefaultMaxPagesPerContext）。
	MaxPagesPerContext int
	// Idle はクライアントからのメッセージが途絶えてから自分のコンテキストを破棄するまでの時間（0 は無効）。
	// 破棄してもエンドポイントは残り、次の createTarget で新しいコンテキストを遅延生成する。
	Idle time.Duration
	// OnActivity はクライアントからメッセージが届いたときに呼ぶ（最短 1 秒間隔に間引く）。
	// クライアントの読み込み goroutine から同期的に呼ぶので、すぐに戻ること。
	OnActivity func()
	// OnContextCreate はコンテキストを作る直前に呼ぶ。daemon がリース・メモリの入場制御を行うためのもので、
	// 許可が出るまでブロックしてよい（別 goroutine で呼ぶので読み込みは止まらない。同じ Session の
	// コンテキスト生成はその間待たされる）。エラーを返すと、その内容を CDP エラーとしてクライアントへ返す。
	OnContextCreate func() error
	// DisableHTTPDiscovery が true なら /<token>/json/version も 404 にする（--wsEndpoint で接続させる場合）。
	DisableHTTPDiscovery bool
	// MaxMessageBytes はクライアントから受け取る 1 メッセージの上限（0 以下は wsock.DefaultMaxMessageSize）。
	MaxMessageBytes int64
}

// Endpoint は Session の接続先。
type Endpoint struct {
	// WSURL は chrome-devtools-mcp の --wsEndpoint に渡す URL（トークンを含む）。
	WSURL string
	// HTTPURL は --browserUrl に渡す URL（http://127.0.0.1:PORT/<token>）。Puppeteer はこの末尾に
	// /json/version を付けて取得する。DisableHTTPDiscovery のときは空。
	HTTPURL string
	Port    int
	Token   string
}

// SessionStats は Session の現在の状態（daemon の表示・計測用）。
type SessionStats struct {
	Clients  int
	Contexts int
	Pages    int
}

// Session は 1 つの MCP セッション（エージェント）専用の CDP エンドポイント。
// 127.0.0.1 のランダムなポートで待ち受け、そのセッションのブラウザコンテキストとターゲットだけを見せる。
type Session struct {
	hub   *Hub
	opts  SessionOptions
	token string
	ln    net.Listener
	srv   *http.Server
	ep    Endpoint

	// 以下は hub.mu で保護する。
	clients    []*client
	defaultCtx string
	windows    map[int64]bool
	closed     bool

	ctxMu        sync.Mutex // コンテキスト生成を直列化する（上限判定と生成を一体にするため）
	lastActivity atomic.Int64
	lastNotify   atomic.Int64
	idleTimer    *time.Timer
	closeOnce    sync.Once
	done         chan struct{}
}

// NewSession は新しい Session を作り、127.0.0.1:0 で待ち受けを始める。
func (h *Hub) NewSession(opts SessionOptions) (*Session, error) {
	if opts.MaxContexts <= 0 {
		opts.MaxContexts = DefaultMaxContexts
	}
	if opts.MaxPagesPerContext <= 0 {
		opts.MaxPagesPerContext = DefaultMaxPagesPerContext
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = wsock.DefaultMaxMessageSize
	}
	var tb [32]byte
	if _, err := rand.Read(tb[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tb[:])
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	s := &Session{
		hub:     h,
		opts:    opts,
		token:   token,
		ln:      ln,
		windows: map[int64]bool{},
		done:    make(chan struct{}),
	}
	s.ep = Endpoint{
		WSURL: fmt.Sprintf("ws://127.0.0.1:%d%s%s", port, wsPathPrefix, token),
		Port:  port,
		Token: token,
	}
	if !opts.DisableHTTPDiscovery {
		s.ep.HTTPURL = fmt.Sprintf("http://127.0.0.1:%d/%s", port, token)
	}
	s.srv = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		// /json/version の keep-alive 接続を放置されても溜まらないようにする（WebSocket は Hijack 後なので対象外）。
		IdleTimeout: 30 * time.Second,
		ErrorLog:    log.New(io.Discard, "", 0),
	}
	if opts.Idle > 0 {
		// コールバック（checkIdle）が s.idleTimer の代入より先に走らないよう、実質止まった状態で作り、
		// Hub に登録する前に代入を済ませてから Reset で動かす。
		s.idleTimer = time.AfterFunc(time.Duration(math.MaxInt64), s.checkIdle)
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = ln.Close()
		if s.idleTimer != nil {
			s.idleTimer.Stop()
		}
		return nil, ErrHubClosed
	}
	h.sessions[s] = struct{}{}
	h.mu.Unlock()
	s.lastActivity.Store(time.Now().UnixNano())
	go func() { _ = s.srv.Serve(ln) }()
	if s.idleTimer != nil {
		s.idleTimer.Reset(opts.Idle)
	}
	h.log.Info("cdpproxy: session started", "name", opts.Name, "agent", opts.Agent, "port", port)
	return s, nil
}

// Endpoint は接続先を返す。
func (s *Session) Endpoint() Endpoint { return s.ep }

// Name は Session の名前。
func (s *Session) Name() string { return s.opts.Name }

// Done は Close 完了時に閉じるチャネル。
func (s *Session) Done() <-chan struct{} { return s.done }

// Stats は現在のクライアント数・コンテキスト数・ページ数を返す。
func (s *Session) Stats() SessionStats {
	h := s.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	st := SessionStats{}
	for _, c := range s.clients {
		if !c.closed {
			st.Clients++
		}
	}
	for id, r := range h.contexts {
		if r.owner == s && !r.disposed {
			st.Contexts++
			st.Pages += h.countPagesLocked(id)
		}
	}
	return st
}

// ContextIDs は Session が所有する（破棄要求前の）コンテキスト id を返す。
func (s *Session) ContextIDs() []string {
	h := s.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	var ids []string
	for id, r := range h.contexts {
		if r.owner == s && !r.disposed {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// Close はクライアント接続を閉じ、Session のコンテキストをすべて破棄し、待ち受けをやめる。
// 共有ブラウザ自体は閉じない。
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		h := s.hub
		h.mu.Lock()
		s.closed = true
		clients := append([]*client(nil), s.clients...)
		h.mu.Unlock()
		if s.idleTimer != nil {
			s.idleTimer.Stop()
		}
		_ = s.srv.Close()
		for _, c := range clients {
			c.close()
		}
		s.disposeAll("session closed")
		h.mu.Lock()
		delete(h.sessions, s)
		for id, r := range h.contexts {
			if r.owner == s {
				delete(h.contexts, id)
			}
		}
		for _, r := range h.cdp {
			if r.owner == s {
				r.client = nil
				r.owner = nil
			}
		}
		h.mu.Unlock()
		h.log.Info("cdpproxy: session closed", "name", s.opts.Name)
		close(s.done)
	})
	return nil
}

// disposeAll は Session のコンテキストをすべて破棄する（ターゲットも閉じる）。
func (s *Session) disposeAll(reason string) {
	h := s.hub
	h.mu.Lock()
	var ids []string
	for id, r := range h.contexts {
		if r.owner == s && !r.disposed {
			r.disposed = true
			ids = append(ids, id)
		}
	}
	s.defaultCtx = ""
	gen, ok := h.gen, h.alive && h.initDone
	h.mu.Unlock()
	if !ok || len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	h.log.Info("cdpproxy: disposing contexts", "name", s.opts.Name, "count", len(ids), "reason", reason)
	for _, id := range ids {
		_ = h.callQuiet(gen, "", "Target.disposeBrowserContext", mustJSON(map[string]string{"browserContextId": id}))
		h.mu.Lock()
		h.gcContextLocked(id)
		h.mu.Unlock()
	}
}

// touch はクライアントの活動を記録する。
func (s *Session) touch() {
	now := time.Now().UnixNano()
	s.lastActivity.Store(now)
	if s.opts.OnActivity != nil {
		last := s.lastNotify.Load()
		if now-last >= int64(activityNotifyInterval) && s.lastNotify.CompareAndSwap(last, now) {
			s.opts.OnActivity()
		}
	}
}

func (s *Session) checkIdle() {
	h := s.hub
	h.mu.Lock()
	closed := s.closed
	h.mu.Unlock()
	if closed {
		return
	}
	elapsed := time.Duration(time.Now().UnixNano() - s.lastActivity.Load())
	if elapsed >= s.opts.Idle {
		s.disposeAll("idle")
		s.idleTimer.Reset(s.opts.Idle)
		return
	}
	s.idleTimer.Reset(s.opts.Idle - elapsed)
}

// checkContextLimitLocked はコンテキスト数の上限を確かめる（hub.mu を保持して呼ぶ）。
func (s *Session) checkContextLimitLocked() error {
	n := 0
	for _, r := range s.hub.contexts {
		if r.owner == s && !r.disposed {
			n++
		}
	}
	if n >= s.opts.MaxContexts {
		return &proxyError{codeServerError, fmt.Sprintf("devpool: browser context limit reached (%d)", s.opts.MaxContexts)}
	}
	return nil
}

func (s *Session) admit() error {
	if s.opts.OnContextCreate == nil {
		return nil
	}
	if err := s.opts.OnContextCreate(); err != nil {
		return &proxyError{codeServerError, "devpool: " + err.Error()}
	}
	return nil
}

// ensureDefaultContext は Session の既定コンテキストを返す（なければ OnContextCreate を経て作る）。
func (s *Session) ensureDefaultContext(ctx context.Context) (string, error) {
	h := s.hub
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	h.mu.Lock()
	if s.closed {
		h.mu.Unlock()
		return "", errors.New("devpool: session closed")
	}
	if s.defaultCtx != "" {
		id := s.defaultCtx
		h.mu.Unlock()
		return id, nil
	}
	err := s.checkContextLimitLocked()
	h.mu.Unlock()
	if err != nil {
		return "", err
	}
	if err := s.admit(); err != nil {
		return "", err
	}
	gen, err := h.waitReady(ctx)
	if err != nil {
		return "", err
	}
	res, err := h.call(ctx, gen, "", "Target.createBrowserContext", json.RawMessage(`{"disposeOnDetach":false}`))
	if err != nil {
		return "", err
	}
	var r struct {
		ID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(res, &r); err != nil || r.ID == "" {
		return "", errors.New("devpool: invalid createBrowserContext response")
	}
	h.mu.Lock()
	if gen != h.gen || !h.alive || s.closed {
		stillAlive := gen == h.gen && h.alive
		h.mu.Unlock()
		if stillAlive {
			go func() {
				_ = h.callQuiet(gen, "", "Target.disposeBrowserContext", mustJSON(map[string]string{"browserContextId": r.ID}))
			}()
		}
		return "", errBrowserGone()
	}
	h.contexts[r.ID] = &ctxRec{id: r.ID, owner: s, isDefault: true}
	s.defaultCtx = r.ID
	h.mu.Unlock()
	h.log.Info("cdpproxy: default context created", "name", s.opts.Name)
	return r.ID, nil
}

// ServeHTTP は WebSocket と（トークン付きの）/json/version だけを受け付ける。
func (s *Session) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.hostAllowed(r.Host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, wsPathPrefix) && tokenEqual(path[len(wsPathPrefix):], s.token):
		if !originAllowed(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		conn, err := wsock.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.serveClient(conn)
	case !s.opts.DisableHTTPDiscovery && s.isVersionPath(path):
		if !originAllowed(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveVersion(w, r)
	default:
		http.NotFound(w, r)
	}
}

func tokenEqual(got, want string) bool {
	return len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// isVersionPath は /<token>/json/version（末尾スラッシュ可）か。
func (s *Session) isVersionPath(path string) bool {
	if !strings.HasPrefix(path, "/") {
		return false
	}
	rest := path[1:]
	for _, suf := range []string{"/json/version", "/json/version/"} {
		if strings.HasSuffix(rest, suf) && tokenEqual(strings.TrimSuffix(rest, suf), s.token) {
			return true
		}
	}
	return false
}

// hostAllowed は Host が 127.0.0.1 / localhost と自分のポートか（DNS リバインディング対策）。
func (s *Session) hostAllowed(host string) bool {
	hn, port, err := net.SplitHostPort(host)
	if err != nil {
		return false
	}
	if port != strconv.Itoa(s.ep.Port) {
		return false
	}
	return hn == "127.0.0.1" || strings.EqualFold(hn, "localhost")
}

// originAllowed は Origin が無いか、ループバックか。
func originAllowed(r *http.Request) bool {
	vals := r.Header.Values("Origin")
	if len(vals) == 0 {
		return true
	}
	if len(vals) > 1 {
		return false
	}
	u, err := url.Parse(vals[0])
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return false
	}
	hn := u.Hostname()
	return hn == "127.0.0.1" || hn == "::1" || strings.EqualFold(hn, "localhost")
}

func (s *Session) serveVersion(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	out := map[string]string{"Browser": "devpool-cdpproxy", "webSocketDebuggerUrl": s.ep.WSURL}
	if raw, err := s.hub.browserVersion(ctx); err == nil {
		var v struct {
			ProtocolVersion string `json:"protocolVersion"`
			Product         string `json:"product"`
			Revision        string `json:"revision"`
			UserAgent       string `json:"userAgent"`
			JSVersion       string `json:"jsVersion"`
		}
		if json.Unmarshal(raw, &v) == nil {
			out["Browser"] = v.Product
			out["Protocol-Version"] = v.ProtocolVersion
			out["User-Agent"] = v.UserAgent
			out["V8-Version"] = v.JSVersion
			out["WebKit-Version"] = v.Revision
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

// serveClient は 1 本の WebSocket 接続を処理する（接続が切れるまで戻らない）。
func (s *Session) serveClient(conn *wsock.Conn) {
	h := s.hub
	conn.SetMaxMessageSize(s.opts.MaxMessageBytes)
	c := newClient(s, conn)
	h.mu.Lock()
	if s.closed {
		h.mu.Unlock()
		_ = conn.Close()
		return
	}
	s.clients = append(s.clients, c)
	h.mu.Unlock()
	h.log.Info("cdpproxy: client connected", "name", s.opts.Name)
	s.touch()
	go c.writeLoop()
	c.readLoop()
	c.close()
	s.removeClient(c)
	h.log.Info("cdpproxy: client disconnected", "name", s.opts.Name)
}

// removeClient はクライアントを外し、そのクライアントが持っていた CDP セッションを切り離す
// （ターゲットとコンテキストは残す）。
func (s *Session) removeClient(c *client) {
	h := s.hub
	h.mu.Lock()
	c.closed = true
	for i, x := range s.clients {
		if x == c {
			s.clients = append(s.clients[:i:i], s.clients[i+1:]...)
			break
		}
	}
	var top []string
	for _, r := range h.cdp {
		if r.client == c {
			r.client = nil
			if r.parent == "" {
				top = append(top, r.id)
			}
		}
	}
	for tid := range h.pendingAttach {
		h.removePendingAttachLocked(tid, c)
	}
	gen := h.gen
	h.mu.Unlock()
	if len(top) > 0 {
		go func() {
			for _, sid := range top {
				h.resumeAndDetach(gen, sid, "", true)
			}
		}()
	}
}

// DisposeContexts は Session のコンテキストをすべて破棄する（クライアントの接続は維持する）。
// daemon が MCP セッションの貸し出しを返す前に呼ぶ。次の createTarget では新しいコンテキストを作る。
func (s *Session) DisposeContexts(reason string) { s.disposeAll(reason) }
