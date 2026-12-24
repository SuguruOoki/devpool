package pressure

import (
	"sync"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

const (
	N = core.PressureNormal
	W = core.PressureWarning
	C = core.PressureCritical
)

var t0 = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

func baseConfig() Config {
	return Config{
		EscalateSamples:        3,
		RecoveryStable:         60 * time.Second,
		UseKernelLevel:         true,
		AvailableWarnMB:        768,
		AvailableCriticalMB:    256,
		SwapoutWarnPagesPerSec: 500,
	}
}

// snap はサンプルを作る。avail は Physical(24GB) - Used で表す空き。
func snap(sec int, kernel int, avail int64) core.MemorySnapshot {
	return core.MemorySnapshot{
		At:          t0.Add(time.Duration(sec) * time.Second),
		PhysicalMB:  24576,
		UsedMB:      24576 - avail,
		AvailableMB: avail,
		KernelLevel: kernel,
	}
}

func TestCandidate(t *testing.T) {
	tests := []struct {
		name string
		cfg  func(*Config)
		s    core.MemorySnapshot
		want core.Pressure
	}{
		{name: "余裕あり", s: snap(0, 1, 8000), want: N},
		{name: "kernel level 2 は WARNING", s: snap(0, 2, 8000), want: W},
		{name: "kernel level 4 は CRITICAL", s: snap(0, 4, 8000), want: C},
		{name: "kernel level を使わない設定", cfg: func(c *Config) { c.UseKernelLevel = false }, s: snap(0, 4, 8000), want: N},
		{name: "空きが WARNING しきい値未満", s: snap(0, 1, 700), want: W},
		{name: "空きが CRITICAL しきい値未満", s: snap(0, 1, 200), want: C},
		{name: "空きがしきい値ちょうどは上げない", s: snap(0, 1, 768), want: N},
		{
			name: "AvailableMB が無ければ Physical - Used から求める",
			s:    core.MemorySnapshot{At: t0, PhysicalMB: 24576, UsedMB: 24400, KernelLevel: 1},
			want: C,
		},
		{
			name: "メモリ量が取れていないサンプルは空き 0 と誤認しない",
			s:    core.MemorySnapshot{At: t0, KernelLevel: 1},
			want: N,
		},
		{
			name: "スワップアウトが続いていれば WARNING",
			s:    func() core.MemorySnapshot { s := snap(0, 1, 8000); s.SwapOutsPerSec = 800; return s }(),
			want: W,
		},
		{
			name: "スワップの使用量だけでは上げない（20GB 使用でも NORMAL）",
			s: func() core.MemorySnapshot {
				s := snap(0, 1, 8000)
				s.SwapUsedMB = 20480
				s.SwapTotalMB = 21504
				return s
			}(),
			want: N,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			if tt.cfg != nil {
				tt.cfg(&cfg)
			}
			if got := New(cfg).Candidate(tt.s); got != tt.want {
				t.Fatalf("Candidate = %v, want %v", got, tt.want)
			}
		})
	}
}

// sample は Observe に渡すサンプルと、その直後に期待する段階。
type sample struct {
	sec        int
	kernel     int
	avail      int64
	swapUsedMB int64
	swapOuts   float64
	want       core.Pressure
}

func TestObserveTransitions(t *testing.T) {
	tests := []struct {
		name    string
		cfg     func(*Config)
		samples []sample
	}{
		{
			name: "WARNING は 3 回連続で上がる",
			samples: []sample{
				{sec: 0, kernel: 2, avail: 8000, want: N},
				{sec: 5, kernel: 2, avail: 8000, want: N},
				{sec: 10, kernel: 2, avail: 8000, want: W},
			},
		},
		{
			name: "途中で途切れると連続数はやり直し",
			samples: []sample{
				{sec: 0, kernel: 2, avail: 8000, want: N},
				{sec: 5, kernel: 2, avail: 8000, want: N},
				{sec: 10, kernel: 1, avail: 8000, want: N},
				{sec: 15, kernel: 2, avail: 8000, want: N},
				{sec: 20, kernel: 2, avail: 8000, want: N},
				{sec: 25, kernel: 2, avail: 8000, want: W},
			},
		},
		{
			name: "NORMAL から CRITICAL へ直接上がる",
			samples: []sample{
				{sec: 0, kernel: 4, avail: 8000, want: N},
				{sec: 5, kernel: 4, avail: 8000, want: N},
				{sec: 10, kernel: 4, avail: 8000, want: C},
			},
		},
		{
			name: "WARNING と CRITICAL が混ざると、まず満たした段階まで上げる",
			samples: []sample{
				{sec: 0, kernel: 2, avail: 8000, want: N},
				{sec: 5, kernel: 4, avail: 8000, want: N},
				{sec: 10, kernel: 4, avail: 8000, want: W}, // WARNING 以上が 3 連続
				{sec: 15, kernel: 4, avail: 8000, want: C}, // CRITICAL が 3 連続
			},
		},
		{
			name: "下げるのは RecoveryStable 経過後に 1 段ずつ",
			samples: []sample{
				{sec: 0, kernel: 4, avail: 8000, want: N},
				{sec: 5, kernel: 4, avail: 8000, want: N},
				{sec: 10, kernel: 4, avail: 8000, want: C},
				{sec: 15, kernel: 1, avail: 8000, want: C}, // 低い候補の開始
				{sec: 70, kernel: 1, avail: 8000, want: C}, // 55 秒: まだ
				{sec: 75, kernel: 1, avail: 8000, want: W}, // 60 秒: 1 段だけ下げる
				{sec: 80, kernel: 1, avail: 8000, want: W},
				{sec: 130, kernel: 1, avail: 8000, want: W}, // WARNING になってから 55 秒
				{sec: 135, kernel: 1, avail: 8000, want: N}, // 60 秒で NORMAL
			},
		},
		{
			name: "安定の計測中に高い候補が戻ると計測をやり直す",
			samples: []sample{
				{sec: 0, kernel: 2, avail: 8000, want: N},
				{sec: 5, kernel: 2, avail: 8000, want: N},
				{sec: 10, kernel: 2, avail: 8000, want: W},
				{sec: 15, kernel: 1, avail: 8000, want: W},
				{sec: 50, kernel: 2, avail: 8000, want: W}, // 計測リセット
				{sec: 55, kernel: 1, avail: 8000, want: W},
				{sec: 80, kernel: 1, avail: 8000, want: W},  // 15 秒からなら 65 秒だが、55 秒から 25 秒
				{sec: 115, kernel: 1, avail: 8000, want: N}, // 55 秒から 60 秒
			},
		},
		{
			name: "交互に揺れるサンプルでは上がりも下がりもしない（フラッピングしない）",
			samples: func() []sample {
				var out []sample
				for i := 0; i < 40; i++ {
					k := 1
					if i%2 == 1 {
						k = 2
					}
					out = append(out, sample{sec: i * 5, kernel: k, avail: 8000, want: N})
				}
				return out
			}(),
		},
		{
			name: "WARNING 中に揺れても下がらない",
			samples: func() []sample {
				out := []sample{
					{sec: 0, kernel: 2, avail: 8000, want: N},
					{sec: 5, kernel: 2, avail: 8000, want: N},
					{sec: 10, kernel: 2, avail: 8000, want: W},
				}
				for i := 0; i < 40; i++ {
					k := 1
					if i%2 == 1 {
						k = 2
					}
					out = append(out, sample{sec: 15 + i*5, kernel: k, avail: 8000, want: W})
				}
				return out
			}(),
		},
		{
			name: "スワップ使用量が大きいだけでは上がらない",
			samples: func() []sample {
				var out []sample
				for i := 0; i < 20; i++ {
					out = append(out, sample{sec: i * 5, kernel: 1, avail: 8000, swapUsedMB: 20480, want: N})
				}
				return out
			}(),
		},
		{
			name: "スワップアウトが続けば WARNING、止まれば安定後に NORMAL",
			samples: []sample{
				{sec: 0, kernel: 1, avail: 8000, swapOuts: 900, want: N},
				{sec: 5, kernel: 1, avail: 8000, swapOuts: 900, want: N},
				{sec: 10, kernel: 1, avail: 8000, swapOuts: 900, want: W},
				{sec: 15, kernel: 1, avail: 8000, swapUsedMB: 20480, want: W},
				{sec: 75, kernel: 1, avail: 8000, swapUsedMB: 20480, want: N}, // 使用量は残っていても下がる
			},
		},
		{
			name: "空き容量で上がる",
			samples: []sample{
				{sec: 0, kernel: 1, avail: 200, want: N},
				{sec: 5, kernel: 1, avail: 200, want: N},
				{sec: 10, kernel: 1, avail: 200, want: C},
			},
		},
		{
			name: "EscalateSamples 1 と RecoveryStable 0 でも 1 段ずつ下がる",
			cfg:  func(c *Config) { c.EscalateSamples = 1; c.RecoveryStable = 0 },
			samples: []sample{
				{sec: 0, kernel: 4, avail: 8000, want: C},
				{sec: 5, kernel: 1, avail: 8000, want: W},
				{sec: 10, kernel: 1, avail: 8000, want: N},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			if tt.cfg != nil {
				tt.cfg(&cfg)
			}
			m := New(cfg)
			for i, sm := range tt.samples {
				s := snap(sm.sec, sm.kernel, sm.avail)
				s.SwapUsedMB = sm.swapUsedMB
				s.SwapOutsPerSec = sm.swapOuts
				if got := m.Observe(s); got != sm.want {
					t.Fatalf("sample %d (t=%ds): Observe = %v, want %v", i, sm.sec, got, sm.want)
				}
				if m.State() != sm.want {
					t.Fatalf("sample %d: State = %v, want %v", i, m.State(), sm.want)
				}
			}
		})
	}
}

func TestSince(t *testing.T) {
	m := New(baseConfig())
	if !m.Since().IsZero() {
		t.Fatal("観測前の Since はゼロ値のはず")
	}
	m.Observe(snap(0, 1, 8000))
	if !m.Since().Equal(t0) {
		t.Fatalf("Since = %v, want %v", m.Since(), t0)
	}
	m.Observe(snap(5, 4, 8000))
	m.Observe(snap(10, 4, 8000))
	m.Observe(snap(15, 4, 8000))
	if m.State() != C || !m.Since().Equal(t0.Add(15*time.Second)) {
		t.Fatalf("State=%v Since=%v, want CRITICAL at +15s", m.State(), m.Since())
	}
	m.Observe(snap(20, 4, 8000)) // 同じ段階が続いても Since は変わらない
	if !m.Since().Equal(t0.Add(15 * time.Second)) {
		t.Fatalf("Since が変わった: %v", m.Since())
	}
	if m.LastCandidate() != C {
		t.Fatalf("LastCandidate = %v", m.LastCandidate())
	}
}

func TestConcurrentObserve(t *testing.T) {
	m := New(baseConfig())
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				m.Observe(snap(g*1000+i, 1+(i%2), 8000))
				_ = m.State()
				_ = m.Since()
			}
		}(g)
	}
	wg.Wait()
}

// TestCandidateUsedOnlyIsUnknown は UsedMB だけがあり PhysicalMB も AvailableMB も無いサンプルを
// 「空き 0MB」と誤認して CRITICAL にしないことを確かめる（回帰テスト）。
func TestCandidateUsedOnlyIsUnknown(t *testing.T) {
	m := New(baseConfig())
	s := core.MemorySnapshot{At: t0, UsedMB: 20000, KernelLevel: 1}
	if got := m.Candidate(s); got != N {
		t.Fatalf("Candidate = %v, want NORMAL（空きが求められないサンプル）", got)
	}
	// 3 回続けても上がらない
	for i := 0; i < 3; i++ {
		s.At = t0.Add(time.Duration(i) * 5 * time.Second)
		if got := m.Observe(s); got != N {
			t.Fatalf("Observe = %v, want NORMAL", got)
		}
	}
}

// TestSetConfig はしきい値を差し替えても現在の段階を保持し、次のサンプルから新しいしきい値で判定することを確かめる。
func TestSetConfig(t *testing.T) {
	m := New(baseConfig())
	for i := 0; i < 3; i++ {
		m.Observe(snap(i*5, 2, 8000))
	}
	if m.State() != W {
		t.Fatalf("State = %v, want WARNING", m.State())
	}
	since := m.Since()
	cfg := baseConfig()
	cfg.EscalateSamples = 0 // 1 とみなす
	cfg.AvailableCriticalMB = 9000
	m.SetConfig(cfg)
	if m.State() != W || !m.Since().Equal(since) {
		t.Fatalf("差し替えで段階が変わった: %v %v", m.State(), m.Since())
	}
	if got := m.Config().EscalateSamples; got != 1 {
		t.Fatalf("EscalateSamples = %d, want 1", got)
	}
	// 空き 8000MB は新しい CRITICAL しきい値 9000MB 未満。EscalateSamples 1 なので 1 回で上がる。
	if got := m.Observe(snap(15, 2, 8000)); got != C {
		t.Fatalf("Observe = %v, want CRITICAL", got)
	}
}
