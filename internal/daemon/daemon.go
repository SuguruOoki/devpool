// Package daemon は devpool の常駐プロセス。CLI から Unix Domain Socket で要求を受け、
// ジョブのスケジューリング・実行・監視・ブラウザ管理・開発サーバー管理を行う。
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/memlog"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/pressure"
	"github.com/SuguruOoki/devpool/internal/procmgr"
	"github.com/SuguruOoki/devpool/internal/scan"
	"github.com/SuguruOoki/devpool/internal/scheduler"
	"github.com/SuguruOoki/devpool/internal/store"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

// Version は daemon の版（CLI と一致しない場合は再起動を促す）。
var Version = "0.1.0-dev"

// Daemon は常駐プロセスの状態。
type Daemon struct {
	outputs  []retainedOutput
	outputMu sync.Mutex
	paths    paths.Paths
	cfg      config.Config
	projects []config.Project
	store    *store.Store
	sched    *scheduler.Scheduler
	press    *pressure.Machine
	sampler  *sysinfo.Sampler
	logger   *log.Logger

	mu           sync.Mutex
	reloadMu     sync.Mutex // ファイルの読み込みから設定反映までを直列化する
	serviceMu    sync.Mutex // server / preview の重複確認と登録だけを直列化する
	sampleMu     sync.Mutex // sampler は前回値を持つため直列化する
	runs         map[int64]*run
	mem          core.MemorySnapshot
	cpu          capacity.CPU
	cpuSampler   sysinfo.CPUMonitor // monitorLoop owns the previous tick counters
	direct       directBrowser
	swap         pressure.SwapMonitor // monitorLoop だけが更新する
	memWindow    memlog.Window        // monitorLoop だけが更新する
	gate         pressure.Gate
	swapOutKnown bool
	swapOutMiB   float64
	captureMu    sync.Mutex // 重いコピーを直列化する
	lastScan     scan.Report
	lastScanAt   time.Time
	startedAt    time.Time
	kick         chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	listener     net.Listener
	lockFile     *os.File

	ext extensions // sandbox / browser / preview（拡張機能）
}

// Options は daemon の起動オプション。
type Options struct {
	Foreground bool
	LogWriter  io.Writer
}

// Run は daemon を起動し、終了するまでブロックする。
func Run(opt Options) error {
	p := paths.Resolve()
	if err := p.EnsureAll(); err != nil {
		return err
	}
	lock, err := acquireLock(p.DaemonLock())
	if err != nil {
		return err
	}
	defer lock.Close()
	var w io.Writer = opt.LogWriter
	if w == nil {
		f, err := os.OpenFile(p.DaemonLog(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	logger := log.New(w, "devpool ", log.LstdFlags|log.Lmicroseconds)
	cfg, err := config.Load(p)
	if err != nil {
		return err
	}
	projects, err := config.LoadProjects(p)
	if err != nil {
		return err
	}
	st, err := store.Open(p.StateDB())
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{
		paths: p, cfg: cfg, projects: projects, store: st, logger: logger,
		sched:   scheduler.New(schedulerConfig(cfg, projects)),
		press:   pressure.New(PressureConfig(cfg.Pressure)),
		sampler: sysinfo.NewSampler(),
		runs:    map[int64]*run{}, kick: make(chan struct{}, 1),
		ctx: ctx, cancel: cancel, lockFile: lock, startedAt: time.Now(),
	}
	if err := os.WriteFile(p.PIDFile(), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	defer os.Remove(p.PIDFile())
	d.recover()
	if err := d.initExtensions(); err != nil {
		logger.Printf("extensions: %v", err)
	}
	l, err := ipc.Listen(p.Socket())
	if err != nil {
		return err
	}
	d.listener = l
	defer os.Remove(p.Socket())
	logger.Printf("daemon started pid=%d version=%s socket=%s", os.Getpid(), Version, p.Socket())
	for _, w := range d.configWarnings() {
		logger.Printf("config warning: %s", w)
	}
	_ = st.AddEvent("info", "daemon.start", fmt.Sprintf("pid=%d version=%s", os.Getpid(), Version))

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		select {
		case s := <-sigs:
			logger.Printf("signal %v: shutting down", s)
			d.Shutdown("signal " + s.String())
		case <-ctx.Done():
		}
	}()
	d.wg.Add(1)
	go d.monitorLoop()
	d.acceptLoop()
	d.wg.Wait()
	d.stopExtensions()
	_ = st.AddEvent("info", "daemon.stop", "")
	logger.Printf("daemon stopped")
	return nil
}

// acquireLock は daemon の多重起動を防ぐ（flock）。プロセスが死ねばカーネルが解放する。
func acquireLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyRunning
		}
		return nil, err
	}
	return f, nil
}

// ErrAlreadyRunning は別の daemon が動いている。
var ErrAlreadyRunning = errors.New("devpool daemon is already running")

func (d *Daemon) acceptLoop() {
	for {
		c, err := d.listener.Accept()
		if err != nil {
			select {
			case <-d.ctx.Done():
				return
			default:
			}
			d.logger.Printf("accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if !ipc.SameUser(c) {
			c.Close()
			continue
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.serve(ipc.Wrap(c))
		}()
	}
}

// Shutdown は実行中の管理対象をすべて止めてから終了する。
func (d *Daemon) Shutdown(reason string) {
	d.mu.Lock()
	select {
	case <-d.ctx.Done():
		d.mu.Unlock()
		return
	default:
	}
	runs := make([]*run, 0, len(d.runs))
	for _, r := range d.runs {
		runs = append(runs, r)
	}
	d.mu.Unlock()
	for _, r := range runs {
		d.stopRun(r, core.StateInterrupted, "daemon を停止したため中断しました（"+reason+"）")
	}
	d.cancel()
	if d.listener != nil {
		d.listener.Close()
	}
}

// recover は前回の daemon が残した所有プロセスとジョブを回収する。
func (d *Daemon) recover() {
	owned, err := d.store.ListOwned()
	if err != nil {
		d.logger.Printf("recover: %v", err)
	}
	for _, o := range owned {
		// Old releases retained child rows after a completed job. Do not
		// scan unrelated process trees or try to signal a recycled PID.
		// A still-live verified child is handled by the normal recovery path.
		if o.Owner.Role == "job-child" && !procmgr.Verify(o.Owner) {
			_ = d.store.DeleteOwned(o.Ref)
			continue
		}
		res := procmgr.Terminate(o.Owner, 5*time.Second)
		if res.Skipped == "" {
			d.logger.Printf("recover: terminated leftover %s (signaled=%v remaining=%v)", o.Ref, res.Signaled, res.Remaining)
			_ = d.store.AddEvent("warn", "recover.terminate", fmt.Sprintf("%s pid=%d", o.Ref, o.Owner.PID))
		}
		_ = d.store.DeleteOwned(o.Ref)
	}
	jobs, err := d.store.UnfinishedJobs()
	if err != nil {
		d.logger.Printf("recover jobs: %v", err)
		return
	}
	for _, j := range jobs {
		j.State = core.StateInterrupted
		j.Message = "daemon の再起動により中断しました"
		j.FinishedAt = time.Now()
		_ = d.store.UpdateJob(j)
	}
}

func schedulerConfig(cfg config.Config, projects []config.Project) scheduler.Config {
	r := cfg.Resources
	kc := map[core.JobKind]int{
		core.KindTypecheckFull: r.TypecheckConcurrency,
		core.KindTypecheckSrc:  r.TypecheckConcurrency,
		core.KindBuild:         r.BuildConcurrency,
		core.KindPreview:       r.PreviewConcurrency,
		core.KindE2E:           cfg.Browser.MaxConcurrentJobs,
		core.KindBrowser:       cfg.Browser.MaxConcurrentJobs,
	}
	var conflicts [][2]string
	for _, c := range cfg.Conflicts {
		if len(c) == 2 {
			conflicts = append(conflicts, [2]string{c[0], c[1]})
		}
	}
	locks := map[string]int{"sandbox:": cfg.Sandbox.Count, "browser": cfg.Browser.MaxConcurrentJobs}
	for _, p := range projects {
		if p.HeavyTaskLock.Slots > 0 {
			locks["heavy:"+p.Name] = p.HeavyTaskLock.Slots
		}
	}
	return scheduler.Config{
		HeavyConcurrency: r.HeavyJobConcurrency,
		KindConcurrency:  kc,
		LockCapacity:     locks,
		Conflicts:        conflicts,
		AgingInterval:    time.Duration(cfg.Scheduler.AgingIntervalSeconds) * time.Second,
		AgingStep:        float64(cfg.Scheduler.AgingStep),
		StarvationAfter:  time.Duration(cfg.Scheduler.StarvationSeconds) * time.Second,
		MaxQueue:         cfg.Scheduler.MaxQueue,
		HeavyThresholdMB: 2048,
	}
}

// PressureConfig は daemon と CLI の直接計測で共通の判定条件を返す。
func PressureConfig(pc config.PressureConfig) pressure.Config {
	return pressure.Config{
		EscalateSamples:        pc.EscalateSamples,
		RecoveryStable:         time.Duration(pc.RecoveryStableSeconds) * time.Second,
		UseKernelLevel:         pc.UseKernelLevel,
		AvailableWarnMB:        pc.AvailableWarnMB,
		AvailableCriticalMB:    pc.AvailableCriticalMB,
		SwapoutWarnPagesPerSec: pc.SwapoutWarnPagesPerSec,
		SwapoutWarnMiBPerSec:   pc.SwapoutWarnMiBPerSec,
		SwapUsedWarnMiB:        pc.SwapUsedWarnMiB,
	}
}

func (d *Daemon) poke() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

func (d *Daemon) logPath(id int64) string {
	return filepath.Join(d.paths.Logs, fmt.Sprintf("job-%d.filtered.log", id))
}

// configSnapshot returns a consistent pair under the daemon lock.
func (d *Daemon) configSnapshot() (config.Config, []config.Project) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg, d.projects
}
