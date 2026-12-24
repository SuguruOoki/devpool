package sysinfo

import (
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// swapSample は RAM の計測と同じ Mach カウンターを使う。容量の取得失敗は転送速度に影響させない。
func swapSample(vm VM) core.SwapSample {
	s := core.SwapSample{At: time.Now(), PageBytes: vm.PageSize, PagesIn: vm.SwapIns, PagesOut: vm.SwapOuts}
	if total, used, err := Swap(); err == nil {
		s.Usage = &core.SwapUsage{UsedMiB: float64(used) / mb, TotalMiB: float64(total) / mb}
	}
	return s
}

// ReadSwap は daemon を介さずスワップだけを観測する。
func ReadSwap() core.SwapSample {
	vm, _ := GetVM()
	return swapSample(vm)
}

// MemorySnapshot はマシン全体のメモリとスワップの入力を同時に取得する。
// 直近の転送速度、履歴と Pressure は呼び出し側で集計する。
func nativeMemorySnapshot() (core.MemorySnapshot, core.SwapSample, error) {
	vm, err := GetVM()
	sw := swapSample(vm)
	if err != nil {
		return core.MemorySnapshot{}, sw, err
	}
	phys := PhysicalMemory()
	app := int64(vm.Internal) - int64(vm.Purgeable)
	if app < 0 {
		app = 0
	}
	used := app + int64(vm.Wired) + int64(vm.Compressor)
	s := core.MemorySnapshot{
		At:           sw.At,
		PhysicalMB:   int64(phys / mb),
		AppMB:        app / mb,
		WiredMB:      int64(vm.Wired / mb),
		CompressedMB: int64(vm.Compressor / mb),
		CachedMB:     int64((vm.External + vm.Purgeable) / mb),
		FreeMB:       int64(vm.Free / mb),
		UsedMB:       used / mb,
	}
	s.AvailableMB = s.PhysicalMB - s.UsedMB
	s.VerificationMB = VerificationMemory(vm, s.AvailableMB)
	if sw.Usage != nil {
		s.SwapTotalMB = int64(sw.Usage.TotalMiB)
		s.SwapUsedMB = int64(sw.Usage.UsedMiB)
	}
	if lv, err := KernelPressureLevel(); err == nil {
		s.KernelLevel = lv
	}
	return s, sw, nil
}

// VerificationMemory counts free (which includes speculative pages) once.
// Allow at most half the smaller of inactive and file-backed pages, discounting
// speculative pages from file-backed too. Do not count purgeable twice.
func VerificationMemory(vm VM, availableMB int64) int64 {
	files := vm.External - min(vm.External, vm.Speculative)
	return max(0, min(availableMB, int64((vm.Free+min(vm.Inactive, files)/2)/mb)))
}

// Sampler は CPU 使用率を前回サンプルとの差分で計算する。
type Sampler struct {
	mu   sync.Mutex
	prev map[int]cpuSample
}

type cpuSample struct {
	at    time.Time
	cpu   time.Duration
	start time.Time
}

// NewSampler は Sampler を作る。
func NewSampler() *Sampler { return &Sampler{prev: map[int]cpuSample{}} }

// Options は ProcessTable の取得範囲。
type Options struct {
	WithArgs bool // 引数（同一ユーザーのみ）
	WithCwd  bool // 作業ディレクトリ（同一ユーザーのみ）
	OnlyUID  int  // >=0 なら指定 UID のみ。-1 で全員
}

// ProcessTable は全プロセスの情報を返す。取得できない値は -1 / 空。
func (s *Sampler) ProcessTable(opt Options) ([]core.ProcInfo, error) {
	pids, err := ListPIDs()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[int]cpuSample, len(pids))
	out := make([]core.ProcInfo, 0, len(pids))
	var buf pathBuffer
	for _, pid := range pids {
		b, err := GetBasic(pid)
		if err != nil {
			continue
		}
		if opt.OnlyUID >= 0 && b.UID != opt.OnlyUID {
			continue
		}
		p := core.ProcInfo{
			PID: pid, PPID: b.PPID, PGID: b.PGID, UID: b.UID, Name: b.Name,
			StartTime: b.StartTime, RSSMB: -1, FootprintMB: -1, CPUPercent: -1,
		}
		if u, err := GetUsage(pid); err == nil {
			p.RSSMB = float64(u.ResidentBytes) / mb
			p.FootprintMB = float64(u.FootprintBytes) / mb
			p.CPUTimeSec = u.CPUTime.Seconds()
			if prev, ok := s.prev[pid]; ok && prev.start.Equal(b.StartTime) {
				dt := now.Sub(prev.at)
				if dt > 0 {
					p.CPUPercent = float64(u.CPUTime-prev.cpu) / float64(dt) * 100
				}
			}
			next[pid] = cpuSample{at: now, cpu: u.CPUTime, start: b.StartTime}
		}
		if path, err := buf.path(pid); err == nil {
			p.Path = path
			if p.Name == "" {
				p.Name = filepath.Base(path)
			}
		}
		if opt.WithArgs {
			if args, _, err := GetArgsEnv(pid); err == nil {
				p.Args = args
			}
		}
		if opt.WithCwd {
			if cwd, err := buf.cwd(pid); err == nil {
				p.Cwd = cwd
			}
		}
		out = append(out, p)
	}
	s.prev = next
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

// Descendants は pid の子孫（pid 自身を含む）を返す。
func Descendants(table []core.ProcInfo, root int) []core.ProcInfo {
	children := map[int][]int{}
	byPID := map[int]core.ProcInfo{}
	for _, p := range table {
		children[p.PPID] = append(children[p.PPID], p.PID)
		byPID[p.PID] = p
	}
	var out []core.ProcInfo
	seen := map[int]bool{}
	stack := []int{root}
	for len(stack) > 0 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		if p, ok := byPID[pid]; ok {
			out = append(out, p)
		}
		stack = append(stack, children[pid]...)
	}
	return out
}

// Ancestors は pid から launchd までの親の連鎖（pid 自身を含む）。
func Ancestors(table []core.ProcInfo, pid int) []core.ProcInfo {
	byPID := map[int]core.ProcInfo{}
	for _, p := range table {
		byPID[p.PID] = p
	}
	var out []core.ProcInfo
	seen := map[int]bool{}
	for pid > 0 && !seen[pid] {
		seen[pid] = true
		p, ok := byPID[pid]
		if !ok {
			break
		}
		out = append(out, p)
		pid = p.PPID
	}
	return out
}

// HasEnv は同一ユーザーのプロセスの環境変数に key=value が含まれるか。
// 値そのものは返さない（秘密情報を外に出さないため）。
func HasEnv(pid int, key, value string) bool {
	_, env, err := GetArgsEnv(pid)
	if err != nil {
		return false
	}
	want := key + "=" + value
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

// EnvValue は環境変数の値を返す（devpool 自身が設定した非秘密の変数の照合専用）。
func EnvValue(pid int, key string) (string, bool) {
	_, env, err := GetArgsEnv(pid)
	if err != nil {
		return "", false
	}
	prefix := key + "="
	for _, e := range env {
		if len(e) > len(prefix) && e[:len(prefix)] == prefix {
			return e[len(prefix):], true
		}
	}
	return "", false
}
