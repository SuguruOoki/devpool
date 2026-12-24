package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sync"

	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/redact"
)

type leaseState int

const (
	leasePending leaseState = iota // 準備中（コンテキスト作成中）
	leaseActive
	leaseEnding // 終了処理中（返却・回収・中断）
	leaseEnded
)

// Lease は貸し出し中のブラウザコンテキスト。
type Lease struct {
	m    *Manager
	id   int64
	req  LeaseRequest
	inst *instance

	// ContextID は貸し出し専用の BrowserContext の ID（Acquire が返した後は変わらない）。
	ContextID string

	// 以下は Manager.mu で保護する
	state     leaseState
	err       error
	grantedAt time.Time
	expiresAt time.Time
	done      chan struct{}

	// 以下は mu で保護する
	mu          sync.Mutex
	pages       []Page
	pageCount   int             // 作成中を含むページ数（上限の判定に使う）
	popups      map[string]bool // 貸し出しのページが開いたポップアップ（返却時に閉じる）
	crashed     map[string]bool // renderer がクラッシュしたページ
	console     []ConsoleEntry  // リングバッファ
	chead       int
	clen        int
	netSessions map[string]bool
	wsOpen      map[string]bool
	artifacts   string
}

// ConsoleEntry はコンソール出力 1 件（Runtime.consoleAPICalled / Runtime.exceptionThrown）。
type ConsoleEntry struct {
	At       time.Time `json:"at"`
	TargetID string    `json:"target_id"`
	Level    string    `json:"level"`
	Text     string    `json:"text"`
}

// PageMetrics はページ 1 つの計測値。取得できない値は -1（推測しない）。
type PageMetrics struct {
	TargetID         string   `json:"target_id"`
	JSHeapUsedSize   int64    `json:"js_heap_used_size"`
	JSHeapTotalSize  int64    `json:"js_heap_total_size"`
	Nodes            int64    `json:"nodes"`
	JSEventListeners int64    `json:"js_event_listeners"`
	Documents        int64    `json:"documents"`
	Frames           int64    `json:"frames"`
	DOMDocuments     int64    `json:"dom_documents"` // Memory.getDOMCounters
	DOMNodes         int64    `json:"dom_nodes"`
	DOMListeners     int64    `json:"dom_listeners"`
	Unknown          []string `json:"unknown,omitempty"` // 取得できなかった項目
	Error            string   `json:"error,omitempty"`
}

const maxConsoleText = 2048

// ID は貸し出しの ID。
func (l *Lease) ID() int64 { return l.id }

// Request は貸し出しの要求（正規化後）。
func (l *Lease) Request() LeaseRequest { return l.req }

// Conn は CDP 接続。フラット化セッション（Page.SessionID）を指定してコマンドを送れる。
func (l *Lease) Conn() *cdp.Conn { return l.inst.conn }

// Done は貸し出しが終了（返却・回収・中断・クラッシュ）したときに閉じる。
// daemon はこれを監視し、Err が ErrResourceExhausted ならジョブを resource_exhausted として報告する。
func (l *Lease) Done() <-chan struct{} { return l.done }

// Err は貸し出しが Manager 側の理由で終了した場合の原因（ErrResourceExhausted・ErrLeaseExpired・
// ErrBrowserCrashed・ErrClosed）。正常な返却や貸し出し中は nil。
func (l *Lease) Err() error {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	return l.err
}

// Outcome は Err をジョブの状態に対応づける。正常・貸し出し中は空。
func (l *Lease) Outcome() core.JobState {
	switch err := l.Err(); {
	case err == nil:
		return ""
	case errors.Is(err, ErrResourceExhausted):
		return core.StateResourceExhausted
	case errors.Is(err, ErrLeaseExpired):
		return core.StateTimedOut
	case errors.Is(err, ErrClosed), errors.Is(err, ErrStopped):
		return core.StateInterrupted
	default:
		return core.StateFailed
	}
}

// Info は表示用の情報。
func (l *Lease) Info() LeaseInfo {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	return l.infoLocked()
}

func (l *Lease) infoLocked() LeaseInfo {
	st := map[leaseState]string{leasePending: "starting", leaseActive: "active", leaseEnding: "releasing", leaseEnded: "ended"}[l.state]
	l.mu.Lock()
	n := len(l.pages)
	l.mu.Unlock()
	return LeaseInfo{
		ID: l.id, JobID: l.req.JobID, Worktree: l.req.Worktree, Agent: l.req.Agent, Session: l.req.Session,
		Purpose: l.req.Purpose, Pinned: l.req.Pinned, ContextID: l.ContextID, Pages: n, State: st,
		GrantedAt: l.grantedAt, ExpiresAt: l.expiresAt,
	}
}

// usable は操作できる状態かを確かめる。
func (l *Lease) usable() error {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	switch l.state {
	case leasePending, leaseActive:
		return nil
	}
	if l.err != nil {
		return l.err
	}
	return ErrLeaseEnded
}

func (l *Lease) call(ctx context.Context, method string, params any, session string) (json.RawMessage, error) {
	if err := l.usable(); err != nil {
		return nil, err
	}
	res, err := l.inst.conn.Call(ctx, method, params, session)
	if err != nil {
		if cause := l.Err(); cause != nil {
			return nil, fmt.Errorf("%w (%v)", cause, err)
		}
	}
	return res, err
}

// Pages は貸し出し中のページの一覧（コピー）。
func (l *Lease) Pages() []Page {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Page(nil), l.pages...)
}

// NewPage はページを 1 つ追加する（max_pages_per_context が上限）。
func (l *Lease) NewPage(ctx context.Context) (Page, error) {
	if err := l.usable(); err != nil {
		return Page{}, err
	}
	return l.openPage(ctx)
}

func (l *Lease) openPage(ctx context.Context) (Page, error) {
	max := l.m.cfg.MaxPagesPerContext
	l.mu.Lock()
	if l.pageCount >= max {
		l.mu.Unlock()
		return Page{}, fmt.Errorf("browser: max_pages_per_context (%d) reached", max)
	}
	l.pageCount++
	l.mu.Unlock()
	ok := false
	conn := l.inst.conn
	m := l.m
	var createdTarget, createdSession string
	defer func() {
		if ok {
			return
		}
		l.mu.Lock()
		l.pageCount--
		l.mu.Unlock()
		if createdTarget == "" {
			return
		}
		// 作りかけのページを閉じる。残すと貸し出しの一覧に無いページになり、返却時にページのリークと
		// 誤って判定される。ブラウザが応答しない場合に戻れなくならないよう期限を付ける。
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = conn.Call(cctx, "Target.closeTarget", map[string]any{"targetId": createdTarget}, "")
		cancel()
		m.mu.Lock()
		if l.inst.targets[createdTarget] == l {
			delete(l.inst.targets, createdTarget)
		}
		if createdSession != "" && l.inst.sessions[createdSession] == l {
			delete(l.inst.sessions, createdSession)
		}
		m.mu.Unlock()
	}()
	res, err := conn.Call(ctx, "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": l.ContextID}, "")
	if err != nil {
		return Page{}, fmt.Errorf("browser: create page: %w", err)
	}
	var ct struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(res, &ct); err != nil || ct.TargetID == "" {
		return Page{}, fmt.Errorf("browser: create page: bad response %s", truncate(string(res), 200))
	}
	createdTarget = ct.TargetID
	m.mu.Lock()
	l.inst.targets[ct.TargetID] = l
	m.mu.Unlock()
	res, err = conn.Call(ctx, "Target.attachToTarget", map[string]any{"targetId": ct.TargetID, "flatten": true}, "")
	if err != nil {
		return Page{}, fmt.Errorf("browser: attach page: %w", err)
	}
	var at struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(res, &at); err != nil || at.SessionID == "" {
		return Page{}, fmt.Errorf("browser: attach page: bad response %s", truncate(string(res), 200))
	}
	createdSession = at.SessionID
	m.mu.Lock()
	l.inst.sessions[at.SessionID] = l
	m.mu.Unlock()
	p := Page{TargetID: ct.TargetID, SessionID: at.SessionID}
	// コンソール・読み込み完了・計測に必要なドメインを有効にする（Inspector は無くてもよい）
	for _, method := range []string{"Page.enable", "Runtime.enable", "Performance.enable"} {
		if _, err := conn.Call(ctx, method, nil, p.SessionID); err != nil {
			return Page{}, fmt.Errorf("browser: %s: %w", method, err)
		}
	}
	_, _ = conn.Call(ctx, "Inspector.enable", nil, p.SessionID)
	l.mu.Lock()
	l.pages = append(l.pages, p)
	l.mu.Unlock()
	ok = true
	return p, nil
}

// checkPage は貸し出しが使える状態で、ページが貸し出しのものかを確かめる。
func (l *Lease) checkPage(p Page) error {
	if err := l.usable(); err != nil {
		return err
	}
	if !l.hasPage(p) {
		return errors.New("browser: page does not belong to this lease")
	}
	return nil
}

// hasPage は貸し出しのページかを確かめる。
func (l *Lease) hasPage(p Page) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, q := range l.pages {
		if q == p {
			return true
		}
	}
	return false
}

// Navigate はページを url へ移動し、Page.loadEventFired を待つ（期限は ctx と NavigateTimeout の短い方）。
// 同一ドキュメント内の移動（# の変更）は Page.navigate の応答に loaderId が無いので、load を待たずに戻る。
// 注意: Page.loadEventFired には loaderId が無いため、直前の移動の遅れた load イベントで待ちが早く終わることがある。
func (l *Lease) Navigate(ctx context.Context, page Page, url string) error {
	if err := l.checkPage(page); err != nil {
		return err
	}
	conn := l.inst.conn
	nctx, cancel := context.WithTimeout(ctx, l.m.opts.NavigateTimeout)
	defer cancel()
	w := conn.Expect(func(ev cdp.Event) bool {
		switch ev.Method {
		case "Page.loadEventFired", "Inspector.targetCrashed":
			return ev.SessionID == page.SessionID
		case "Target.targetCrashed", "Target.targetDestroyed":
			var p struct {
				TargetID string `json:"targetId"`
			}
			_ = json.Unmarshal(ev.Params, &p)
			return p.TargetID == page.TargetID
		}
		return false
	})
	defer w.Cancel()
	res, err := l.call(nctx, "Page.navigate", map[string]any{"url": url}, page.SessionID)
	if err != nil {
		return fmt.Errorf("browser: navigate to %s: %w", redact.URL(url), err)
	}
	var nr struct {
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	_ = json.Unmarshal(res, &nr)
	if nr.ErrorText != "" {
		return fmt.Errorf("browser: navigate to %s: %s", redact.URL(url), nr.ErrorText)
	}
	if nr.LoaderID == "" {
		// 同一ドキュメント内の移動（# の変更など）。CDP は loaderId を省き、load イベントも来ないので待たない
		l.m.recordPhase(ctx, l.inst, l, PhaseAfterLoad, true)
		return nil
	}
	ev, err := w.Wait(nctx)
	if err != nil {
		if cause := l.Err(); cause != nil {
			return cause
		}
		return fmt.Errorf("browser: waiting for load of %s: %w", redact.URL(url), err)
	}
	switch ev.Method {
	case "Inspector.targetCrashed", "Target.targetCrashed":
		return ErrTargetCrashed
	case "Target.targetDestroyed":
		return errors.New("browser: page closed during navigation")
	}
	l.m.recordPhase(ctx, l.inst, l, PhaseAfterLoad, true)
	return nil
}

// Evaluate は JavaScript の式を評価し、値を JSON で返す（Runtime.evaluate、returnByValue）。
// Promise は解決を待つ。例外はエラーとして返す。
func (l *Lease) Evaluate(ctx context.Context, page Page, expr string) (json.RawMessage, error) {
	if err := l.checkPage(page); err != nil {
		return nil, err
	}
	res, err := l.call(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}, page.SessionID)
	if err != nil {
		return nil, err
	}
	var r struct {
		Result struct {
			Type                string          `json:"type"`
			Value               json.RawMessage `json:"value"`
			UnserializableValue string          `json:"unserializableValue"`
			Description         string          `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, err
	}
	if r.ExceptionDetails != nil {
		msg := r.ExceptionDetails.Text
		if r.ExceptionDetails.Exception != nil && r.ExceptionDetails.Exception.Description != "" {
			msg = r.ExceptionDetails.Exception.Description
		}
		return nil, fmt.Errorf("browser: evaluate: %s", truncate(msg, 500))
	}
	if r.Result.UnserializableValue != "" {
		return json.Marshal(r.Result.UnserializableValue)
	}
	if len(r.Result.Value) == 0 {
		return json.RawMessage("null"), nil
	}
	return r.Result.Value, nil
}

// Screenshot は Page.captureScreenshot の PNG を path に書く。base64 は 1 枚分だけをメモリに置き、
// 復号しながらファイルへ書き出す。
func (l *Lease) Screenshot(ctx context.Context, page Page, path string) error {
	if err := l.checkPage(page); err != nil {
		return err
	}
	res, err := l.call(ctx, "Page.captureScreenshot", map[string]any{"format": "png"}, page.SessionID)
	if err != nil {
		return fmt.Errorf("browser: screenshot: %w", err)
	}
	return writeBase64Field(res, "data", path)
}

// writeBase64Field は JSON の文字列フィールド（base64）を復号しながら path へ書く。
func writeBase64Field(res json.RawMessage, field, path string) error {
	key := []byte(`"` + field + `":"`)
	i := bytes.Index(res, key)
	var src io.Reader
	if i >= 0 {
		rest := res[i+len(key):]
		j := bytes.IndexByte(rest, '"')
		if j < 0 {
			return errors.New("browser: malformed screenshot response")
		}
		data := rest[:j]
		if bytes.IndexByte(data, '\\') >= 0 {
			// エスケープを含む（通常は無い）場合だけ JSON として読む
			var v map[string]string
			if err := json.Unmarshal(res, &v); err != nil {
				return err
			}
			src = strings.NewReader(v[field])
		} else {
			src = bytes.NewReader(data)
		}
	} else {
		return errors.New("browser: screenshot response has no data")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, base64.NewDecoder(base64.StdEncoding, src)); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("browser: decode screenshot: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// artifactDir は貸し出し専用の成果物ディレクトリ（ダウンロード・スクリーンショット）を作って返す。
func (l *Lease) artifactDir() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.artifacts != "" {
		return l.artifacts, nil
	}
	if l.m.artifactsDir == "" {
		return "", errors.New("browser: artifacts dir is not configured")
	}
	dir := filepath.Join(l.m.artifactsDir, "browser", fmt.Sprintf("lease-%d-job-%d-%s", l.id, l.req.JobID, randHex(3)))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	l.artifacts = dir
	return dir, nil
}

// ArtifactsDir は貸し出しの成果物ディレクトリ（未作成なら作る）。
func (l *Lease) ArtifactsDir() (string, error) { return l.artifactDir() }

// failureScreenshot は最初のページのスクリーンショットを成果物ディレクトリへ保存する。
func (l *Lease) failureScreenshot(ctx context.Context) (string, error) {
	pages := l.Pages()
	if len(pages) == 0 || l.m.artifactsDir == "" {
		return "", nil
	}
	l.mu.Lock()
	crashed := l.crashed[pages[0].TargetID]
	l.mu.Unlock()
	if crashed {
		return "", nil
	}
	dir, err := l.artifactDir()
	if err != nil {
		return "", err
	}
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := l.inst.conn.Call(sctx, "Page.captureScreenshot", map[string]any{"format": "png"}, pages[0].SessionID)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "failure.png")
	return path, writeBase64Field(res, "data", path)
}

// ConsoleLog はコンソール出力（上限 artifacts.console_log_limit 件のリングバッファ）のコピー。
func (l *Lease) ConsoleLog() []ConsoleEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ConsoleEntry, 0, l.clen)
	for i := 0; i < l.clen; i++ {
		out = append(out, l.console[(l.chead+i)%len(l.console)])
	}
	return out
}

func (l *Lease) addConsole(e ConsoleEntry) {
	limit := l.m.cfg.Artifacts.ConsoleLogLimit
	if len(e.Text) > maxConsoleText {
		e.Text = e.Text[:maxConsoleText] + "..."
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.console == nil {
		l.console = make([]ConsoleEntry, limit)
	}
	if l.clen == len(l.console) {
		l.console[l.chead] = e
		l.chead = (l.chead + 1) % len(l.console)
		return
	}
	l.console[(l.chead+l.clen)%len(l.console)] = e
	l.clen++
}

// EnableNetwork はページの Network ドメインを有効にする（WebSocket 数の追跡に使う）。
// 応答本文のバッファは小さく制限する。
func (l *Lease) EnableNetwork(ctx context.Context, page Page) error {
	if err := l.checkPage(page); err != nil {
		return err
	}
	if _, err := l.call(ctx, "Network.enable", map[string]any{"maxTotalBufferSize": 1 << 20, "maxResourceBufferSize": 256 << 10}, page.SessionID); err != nil {
		return err
	}
	l.mu.Lock()
	if l.netSessions == nil {
		l.netSessions = map[string]bool{}
	}
	l.netSessions[page.SessionID] = true
	l.mu.Unlock()
	return nil
}

// webSockets は開いている WebSocket の数。Network を有効にしたページが無ければ -1（unknown）。
func (l *Lease) webSockets() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.netSessions) == 0 {
		return -1
	}
	return len(l.wsOpen)
}

// Mark は任意の時点（例: "after-action"）の時系列サンプルを記録する（ページの計測値を含む）。
func (l *Lease) Mark(ctx context.Context, phase string) {
	if phase == "" {
		phase = PhaseAfterAction
	}
	if l.usable() != nil {
		return
	}
	l.m.recordPhase(ctx, l.inst, l, phase, true)
}

// Metrics はページごとの計測値（Performance.getMetrics と Memory.getDOMCounters）を返す。
// 取得できない値は -1 として Unknown に名前を入れる（推測しない）。
func (l *Lease) Metrics(ctx context.Context) ([]PageMetrics, error) {
	if err := l.usable(); err != nil {
		return nil, err
	}
	var out []PageMetrics
	for _, p := range l.Pages() {
		out = append(out, l.pageMetrics(ctx, p))
	}
	return out, nil
}

func (l *Lease) pageMetrics(ctx context.Context, p Page) PageMetrics {
	pm := PageMetrics{TargetID: p.TargetID, JSHeapUsedSize: -1, JSHeapTotalSize: -1, Nodes: -1, JSEventListeners: -1,
		Documents: -1, Frames: -1, DOMDocuments: -1, DOMNodes: -1, DOMListeners: -1}
	l.mu.Lock()
	crashed := l.crashed[p.TargetID]
	l.mu.Unlock()
	if crashed {
		pm.Error = "renderer crashed"
		pm.Unknown = []string{"all"}
		return pm
	}
	conn := l.inst.conn
	mctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	want := map[string]*int64{
		"JSHeapUsedSize": &pm.JSHeapUsedSize, "JSHeapTotalSize": &pm.JSHeapTotalSize, "Nodes": &pm.Nodes,
		"JSEventListeners": &pm.JSEventListeners, "Documents": &pm.Documents, "Frames": &pm.Frames,
	}
	if res, err := conn.Call(mctx, "Performance.getMetrics", nil, p.SessionID); err == nil {
		var r struct {
			Metrics []struct {
				Name  string  `json:"name"`
				Value float64 `json:"value"`
			} `json:"metrics"`
		}
		if json.Unmarshal(res, &r) == nil {
			for _, mv := range r.Metrics {
				if ptr, ok := want[mv.Name]; ok {
					*ptr = int64(mv.Value)
				}
			}
		}
	} else {
		pm.Error = "Performance.getMetrics: " + err.Error()
	}
	if res, err := conn.Call(mctx, "Memory.getDOMCounters", nil, p.SessionID); err == nil {
		var r struct {
			Documents        *int64 `json:"documents"`
			Nodes            *int64 `json:"nodes"`
			JSEventListeners *int64 `json:"jsEventListeners"`
		}
		if json.Unmarshal(res, &r) == nil {
			if r.Documents != nil {
				pm.DOMDocuments = *r.Documents
			}
			if r.Nodes != nil {
				pm.DOMNodes = *r.Nodes
			}
			if r.JSEventListeners != nil {
				pm.DOMListeners = *r.JSEventListeners
			}
		}
	}
	for _, kv := range []struct {
		name string
		v    int64
	}{
		{"JSHeapUsedSize", pm.JSHeapUsedSize}, {"JSHeapTotalSize", pm.JSHeapTotalSize}, {"Nodes", pm.Nodes},
		{"JSEventListeners", pm.JSEventListeners}, {"Documents", pm.Documents}, {"Frames", pm.Frames},
		{"DOMCounters.documents", pm.DOMDocuments}, {"DOMCounters.nodes", pm.DOMNodes}, {"DOMCounters.jsEventListeners", pm.DOMListeners},
	} {
		if kv.v < 0 {
			pm.Unknown = append(pm.Unknown, kv.name)
		}
	}
	return pm
}
