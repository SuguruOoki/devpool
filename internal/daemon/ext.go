package daemon

import (
	"context"
	"encoding/json"
	"time"

	"github.com/SuguruOoki/devpool/internal/ipc"
)

// prepared は sandbox モードでジョブを実行する準備の結果。
type prepared struct {
	Dir string   // 実行ディレクトリ（sandbox 内）
	Env []string // 実行する環境変数（明示したものと引き継ぎ指定のものだけ）
	// SrcDir・WorktreeRoot があれば、出力中の sandbox のパスを Worktree のパスに置き換える
	SrcDir       string
	WorktreeRoot string
}

// sandboxHook は検証専用環境（スナップショット・同期・依存関係）の機能。
type sandboxHook interface {
	capture(ctx context.Context, r *run) (snapshotID string, err error)
	prepare(ctx context.Context, d *Daemon, r *run) (*prepared, error)
	status() any
	managedPIDs() map[int]string
	close()
}

// browserHook は Browser Manager と MCP 用の CDP プロキシの機能。
type browserHook interface {
	tick(d *Daemon)
	measureRun(d *Daemon, r *run)
	reclaimableMB() int64
	reclaimIdle(d *Daemon)
	status() any
	mcpStatus() any
	managedPIDs() map[int]string
	handle(d *Daemon, cl *client, req ipc.Request) bool
	close()
	// stopIdleForHeavy は重いジョブの前にアイドルのブラウザを止め、解放を確かめる。
	stopIdleForHeavy(r *run) error
	// runBrowserCheck は組み込みのブラウザ検証ジョブを実行する（終了コードとメッセージ）。
	runBrowserCheck(r *run, params string) (int, string)
}

// previewHook は開発サーバー（preview）の管理。
type previewHook interface {
	tick(d *Daemon)
	reclaimableMB() int64
	reclaimIdle(d *Daemon)
	status() any
	managedPIDs() map[int]string
	handle(d *Daemon, cl *client, req ipc.Request) bool
	close()
}

// extensions は daemon の拡張機能。初期化に失敗したものは nil（その機能は理由付きで無効）。
type extensions struct {
	sandbox sandboxHook
	browser browserHook
	preview previewHook
	errors  map[string]string // 機能名 → 無効の理由
}

func (e *extensions) disabled(name string, err error) {
	if e.errors == nil {
		e.errors = map[string]string{}
	}
	e.errors[name] = err.Error()
}

func (e *extensions) tick(d *Daemon) {
	if e.browser != nil {
		e.browser.tick(d)
	}
	if e.preview != nil {
		e.preview.tick(d)
	}
}

func (e *extensions) measureRun(d *Daemon, r *run) {
	if e.browser != nil {
		e.browser.measureRun(d, r)
	}
}

func (e *extensions) reclaimableMB() int64 {
	var n int64
	if e.browser != nil {
		n += e.browser.reclaimableMB()
	}
	if e.preview != nil {
		n += e.preview.reclaimableMB()
	}
	return n
}

// reclaim はスケジューラが求めた回収を行う（devpool が起動したアイドル資源だけ）。
func (e *extensions) reclaim(d *Daemon, kind string) {
	switch kind {
	case "browser-idle":
		if e.browser != nil {
			e.browser.reclaimIdle(d)
		}
	case "preview-idle":
		if e.preview != nil {
			e.preview.reclaimIdle(d)
		}
	case "exclusive":
		// 専有モード: pin されていないアイドル資源を止める（実行中のジョブは止めない）
		if e.browser != nil {
			e.browser.reclaimIdle(d)
		}
		if e.preview != nil {
			e.preview.reclaimIdle(d)
		}
	}
}

func (e *extensions) managedPIDs() map[int]string {
	out := map[int]string{}
	for _, h := range []interface{ managedPIDs() map[int]string }{asPIDer(e.sandbox), asPIDer(e.browser), asPIDer(e.preview)} {
		if h == nil {
			continue
		}
		for pid, who := range h.managedPIDs() {
			out[pid] = who
		}
	}
	return out
}

func asPIDer(v any) interface{ managedPIDs() map[int]string } {
	switch h := v.(type) {
	case sandboxHook:
		if h != nil {
			return h
		}
	case browserHook:
		if h != nil {
			return h
		}
	case previewHook:
		if h != nil {
			return h
		}
	}
	return nil
}

func rawJSON(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

func (e *extensions) status(d *Daemon) EnvView {
	var v EnvView
	if e.sandbox != nil {
		v.Sandboxes = rawJSON(e.sandbox.status())
	} else if why, ok := e.errors["sandbox"]; ok {
		v.Sandboxes = rawJSON(map[string]string{"disabled": why})
	}
	if e.preview != nil {
		v.Previews = rawJSON(e.preview.status())
	} else if why, ok := e.errors["preview"]; ok {
		v.Previews = rawJSON(map[string]string{"disabled": why})
	}
	if e.browser != nil {
		v.Browser = rawJSON(e.browser.status())
		v.MCP = rawJSON(e.browser.mcpStatus())
	} else if why, ok := e.errors["browser"]; ok {
		v.Browser = rawJSON(map[string]string{"disabled": why})
	}
	return v
}

func (e *extensions) handle(d *Daemon, cl *client, req ipc.Request) bool {
	if e.browser != nil && e.browser.handle(d, cl, req) {
		return true
	}
	if e.preview != nil && e.preview.handle(d, cl, req) {
		return true
	}
	return false
}

func (e *extensions) close() {
	if e.preview != nil {
		e.preview.close()
	}
	if e.browser != nil {
		e.browser.close()
	}
	if e.sandbox != nil {
		e.sandbox.close()
	}
}

func (d *Daemon) stopExtensions() { d.ext.close() }

// cleanup は拡張機能ごとの片付け（dry なら対象を返すだけ）。
func (e *extensions) cleanup(d *Daemon, dry bool, cutoff time.Time) []cleanupItem {
	var out []cleanupItem
	if c, ok := e.sandbox.(interface {
		cleanup(*Daemon, bool, time.Time) []cleanupItem
	}); ok && e.sandbox != nil {
		out = append(out, c.cleanup(d, dry, cutoff)...)
	}
	if c, ok := e.browser.(interface {
		cleanup(*Daemon, bool, time.Time) []cleanupItem
	}); ok && e.browser != nil {
		out = append(out, c.cleanup(d, dry, cutoff)...)
	}
	return out
}
