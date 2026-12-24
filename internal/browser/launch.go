package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/cdp"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

// RoleBrowser は管理ブラウザの所有権記録の Role。
const RoleBrowser = "browser"

// LaunchSpec はブラウザプロセスの起動指定。
type LaunchSpec struct {
	InstanceID int64
	Engine     string
	Headless   bool
	Executable string
	Args       []string // BuildArgs で組み立て・検証済み
	ProfileDir string
	Env        []string // 完全な環境（所有権トークンは Launcher が足す）
}

// Process は起動したブラウザプロセス。
type Process interface {
	// PID はブラウザ本体（プロセスグループのリーダー）の PID。
	PID() int
	// Ownership は所有権の記録（daemon が永続化し、再起動後に RecoverStale へ渡す）。
	Ownership() core.Ownership
	// Conn は --remote-debugging-pipe の CDP 接続。
	Conn() *cdp.Conn
	// Done はブラウザ本体が終了したときに閉じる。
	Done() <-chan struct{}
	// Members は所有権を確認できた生存中のプロセス（本体と子孫）の PID。
	Members() []int
	// Terminate は所有するプロセスだけに SIGTERM → grace 後 SIGKILL を送り、残った PID を返す。
	Terminate(grace time.Duration) []int
}

// Launcher はブラウザを起動する。テストでは差し替える。
type Launcher interface {
	Launch(ctx context.Context, spec LaunchSpec) (Process, error)
}

// LauncherFunc は関数を Launcher として使う。
type LauncherFunc func(ctx context.Context, spec LaunchSpec) (Process, error)

// Launch は f を呼ぶ。
func (f LauncherFunc) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	return f(ctx, spec)
}

// DefaultLauncher は procmgr で起動する Launcher。
// ブラウザは独自のプロセスグループで動き、環境変数 DEVPOOL_OWNER_TOKEN を持つ。
// fd 3（Chrome が読む）と fd 4（Chrome が書く）にパイプを渡す。TCP ポートは開かない。
func DefaultLauncher() Launcher { return procLauncher{} }

type procLauncher struct{}

func (procLauncher) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	toChromeR, toChromeW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	fromChromeR, fromChromeW, err := os.Pipe()
	if err != nil {
		toChromeR.Close()
		toChromeW.Close()
		return nil, err
	}
	// 標準出力・標準エラーはプロファイル内のファイルへ（停止時にプロファイルごと消える）。
	// *os.File を渡すと exec がコピー用のゴルーチンを作らず、子孫が残っても Wait が詰まらない。
	logf, err := os.OpenFile(filepath.Join(spec.ProfileDir, "devpool-browser.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		toChromeR.Close()
		toChromeW.Close()
		fromChromeR.Close()
		fromChromeW.Close()
		return nil, err
	}
	p, err := procmgr.Start(procmgr.Spec{
		Argv:       append([]string{spec.Executable}, spec.Args...),
		Dir:        spec.ProfileDir,
		Env:        spec.Env,
		Stdout:     logf,
		Stderr:     logf,
		ExtraFiles: []*os.File{toChromeR, fromChromeW}, // fd 3, fd 4
		Role:       RoleBrowser,
		RefID:      fmt.Sprintf("instance-%d", spec.InstanceID),
	})
	toChromeR.Close()
	fromChromeW.Close()
	logf.Close()
	if err != nil {
		toChromeW.Close()
		fromChromeR.Close()
		return nil, fmt.Errorf("browser: start %s: %w", spec.Executable, err)
	}
	conn := cdp.NewPipeConn(toChromeW, fromChromeR)
	return &procProcess{p: p, conn: conn}, nil
}

type procProcess struct {
	p    *procmgr.Proc
	conn *cdp.Conn
}

func (pp *procProcess) PID() int                  { return pp.p.Owner.PID }
func (pp *procProcess) Ownership() core.Ownership { return pp.p.Owner }
func (pp *procProcess) Conn() *cdp.Conn           { return pp.conn }
func (pp *procProcess) Done() <-chan struct{}     { return pp.p.Done() }

func (pp *procProcess) Members() []int {
	var out []int
	for _, m := range procmgr.Members(pp.p.Owner, pp.p.Tracker) {
		out = append(out, m.PID)
	}
	return out
}

// Refresh は現在の所有プロセス群を tracker に記録する（親を失った子孫も停止対象として追えるように）。
func (pp *procProcess) Refresh() { pp.p.Refresh() }

func (pp *procProcess) Terminate(grace time.Duration) []int {
	return procmgr.TerminateProc(pp.p, grace).Remaining
}

// browserEnv はブラウザに渡す最小限の環境変数を作る。daemon の秘密情報（トークンなど）は渡さない。
// extra は KEY=VALUE で、同じキーを上書きする（テストで HOME を一時ディレクトリにするなど）。
func browserEnv(extra []string) []string {
	keep := []string{"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_ALL", "SHELL"}
	env := map[string]string{}
	var order []string
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
			order = append(order, k)
		}
	}
	for _, kv := range extra {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || k == core.EnvOwnerToken {
			continue
		}
		if _, exists := env[k]; !exists {
			order = append(order, k)
		}
		env[k] = v
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+env[k])
	}
	return out
}

// readTail はファイルの末尾 n バイトを読む（起動失敗時の診断用）。
func readTail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	off := st.Size() - n
	if off < 0 {
		off = 0
	}
	b := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ---- プロセスのサンプリング ----

// ProcessSample はブラウザ本体または子孫プロセスの 1 回分の観測値。
type ProcessSample struct {
	PID         int     `json:"pid"`
	PPID        int     `json:"ppid"`
	Type        string  `json:"type"`               // browser / renderer / gpu-process / utility / crashpad-handler / zygote / other
	SubType     string  `json:"sub_type,omitempty"` // utility の --utility-sub-type
	Name        string  `json:"name,omitempty"`
	FootprintMB float64 `json:"footprint_mb"` // phys_footprint。取得できない場合は -1
	RSSMB       float64 `json:"rss_mb"`
	CPUPercent  float64 `json:"cpu_percent"` // 前回サンプルとの差分。初回や不明は -1
}

// ClassifyArgs はプロセスの引数から Chrome のプロセス種別を判定する。
// 引数だけを見る（環境変数は見ない）。
func ClassifyArgs(args []string) (typ, sub string) {
	for i, a := range args {
		if i == 0 {
			continue
		}
		switch {
		case strings.HasPrefix(a, "--type="):
			typ = strings.TrimPrefix(a, "--type=")
		case strings.HasPrefix(a, "--utility-sub-type="):
			sub = strings.TrimPrefix(a, "--utility-sub-type=")
		case strings.Contains(a, "ptype=crashpad-handler"):
			if typ == "" {
				typ = "crashpad-handler"
			}
		}
	}
	if typ == "" && len(args) > 0 && strings.Contains(filepath.Base(args[0]), "crashpad") {
		typ = "crashpad-handler"
	}
	return typ, sub
}

// procSampler は既定のサンプラー。全 PID の親子関係から root の子孫を求め、
// 子孫だけ phys_footprint と CPU 時間を読む。種別は (PID, 開始時刻) ごとに一度だけ引数から判定してキャッシュする。
type procSampler struct {
	mu    sync.Mutex
	uid   int
	types map[int]typeCache
	cpu   map[int]cpuPrev
}

type typeCache struct {
	start time.Time
	typ   string
	sub   string
}

type cpuPrev struct {
	at    time.Time
	cpu   time.Duration
	start time.Time
}

func newProcSampler() *procSampler {
	return &procSampler{uid: os.Getuid(), types: map[int]typeCache{}, cpu: map[int]cpuPrev{}}
}

// Sample は root（ブラウザ本体）と子孫のサンプルを返す。root が存在しなければエラー。
func (s *procSampler) Sample(root int) ([]ProcessSample, error) {
	pids, err := sysinfo.ListPIDs()
	if err != nil {
		return nil, err
	}
	basics := make(map[int]sysinfo.Basic, 64)
	children := map[int][]int{}
	for _, pid := range pids {
		b, err := sysinfo.GetBasic(pid)
		if err != nil || b.UID != s.uid {
			continue
		}
		basics[pid] = b
		children[b.PPID] = append(children[b.PPID], pid)
	}
	if _, ok := basics[root]; !ok {
		return nil, fmt.Errorf("browser process %d: %w", root, sysinfo.ErrNoProcess)
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ProcessSample
	seen := map[int]bool{}
	nextTypes := map[int]typeCache{}
	nextCPU := map[int]cpuPrev{}
	stack := []int{root}
	for len(stack) > 0 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		b := basics[pid]
		ps := ProcessSample{PID: pid, PPID: b.PPID, Name: b.Name, FootprintMB: -1, RSSMB: -1, CPUPercent: -1}
		if u, err := sysinfo.GetUsage(pid); err == nil {
			ps.FootprintMB = float64(u.FootprintBytes) / (1 << 20)
			ps.RSSMB = float64(u.ResidentBytes) / (1 << 20)
			if prev, ok := s.cpu[pid]; ok && prev.start.Equal(b.StartTime) {
				if dt := now.Sub(prev.at); dt > 0 {
					ps.CPUPercent = float64(u.CPUTime-prev.cpu) / float64(dt) * 100
				}
			}
			nextCPU[pid] = cpuPrev{at: now, cpu: u.CPUTime, start: b.StartTime}
		}
		if pid == root {
			ps.Type = "browser"
		} else if tc, ok := s.types[pid]; ok && tc.start.Equal(b.StartTime) {
			ps.Type, ps.SubType = tc.typ, tc.sub
			nextTypes[pid] = tc
		} else {
			typ, sub := "other", ""
			// 引数だけを使う。環境変数は秘密情報を含みうるため、受け取ったら即座に捨てる。
			if args, _, err := sysinfo.GetArgsEnv(pid); err == nil {
				if t, st := ClassifyArgs(args); t != "" {
					typ, sub = t, st
				}
			} else if errors.Is(err, syscall.EPERM) {
				typ = "unknown"
			}
			ps.Type, ps.SubType = typ, sub
			nextTypes[pid] = typeCache{start: b.StartTime, typ: typ, sub: sub}
		}
		out = append(out, ps)
		stack = append(stack, children[pid]...)
	}
	s.types = nextTypes
	s.cpu = nextCPU
	return out, nil
}

// totalMB は観測値の phys_footprint の合計（不明な値は除く）。
func totalMB(samples []ProcessSample) float64 {
	t := 0.0
	for _, s := range samples {
		if s.FootprintMB > 0 {
			t += s.FootprintMB
		}
	}
	return t
}

func totalCPU(samples []ProcessSample) float64 {
	t, known := 0.0, false
	for _, s := range samples {
		if s.CPUPercent >= 0 {
			t += s.CPUPercent
			known = true
		}
	}
	if !known {
		return -1
	}
	return t
}
