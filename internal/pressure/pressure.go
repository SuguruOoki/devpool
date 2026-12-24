// Package pressure はメモリプレッシャーの段階（NORMAL / WARNING / CRITICAL）を
// ヒステリシス付きで判定する状態機械。
//
// 1 回のサンプルごとに「候補の段階」を求め、
//   - 上げるとき: 候補が現在より高いサンプルが EscalateSamples 回連続したら上げる（CRITICAL へ直接上がりうる）
//   - 下げるとき: 候補が現在より低い状態が RecoveryStable 続いたら 1 段だけ下げる
//
// とすることで、境界付近でサンプルが揺れても段階が頻繁に切り替わらないようにする。
// スワップの使用量（SwapUsedMB）は段階の判定に使わない。過去に溜まったスワップが残っているだけで
// 恒久的に重い処理が止まることを防ぐため。時刻は snapshot.At だけを使う。
package pressure

import (
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// Config は判定のしきい値。0 以下のしきい値はその判定を無効にする。
type Config struct {
	EscalateSamples        int           // 段階を上げるのに必要な連続サンプル数（1 未満は 1）
	RecoveryStable         time.Duration // 段階を 1 つ下げるのに必要な、低い候補が続く時間
	UseKernelLevel         bool          // kern.memorystatus_vm_pressure_level を使うか
	AvailableWarnMB        int64         // 空き（Physical - Used）がこれ未満なら WARNING
	AvailableCriticalMB    int64         // 空きがこれ未満なら CRITICAL
	SwapoutWarnPagesPerSec float64       // スワップアウト速度がこれ以上なら WARNING
	SwapoutWarnMiBPerSec   float64       // 正のときページ数指定より優先
	SwapUsedWarnMiB        float64       // 容量の注意表示専用
}

// Machine はヒステリシス付きの状態機械。複数の goroutine から同時に使ってよい。
type Machine struct {
	mu    sync.Mutex
	cfg   Config
	state core.Pressure
	since time.Time // 現在の段階になった時刻（最初の観測までゼロ値）

	// streak[l] は候補が l 以上だったサンプルの連続数（l = Warning, Critical）。
	streak [3]int
	// lowerSince は候補が現在の段階より低い状態が始まった時刻（ゼロ値なら低い状態ではない）。
	lowerSince time.Time
	lastCand   core.Pressure
	observed   bool
}

// New は NORMAL から始まる状態機械を作る。
func New(cfg Config) *Machine {
	if cfg.EscalateSamples < 1 {
		cfg.EscalateSamples = 1
	}
	return &Machine{cfg: cfg, state: core.PressureNormal}
}

// Config は設定を返す。
func (m *Machine) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// SetConfig はしきい値を差し替える（daemon の設定再読み込み用）。現在の段階・連続数・安定の計測は保持し、
// 次のサンプルから新しいしきい値で判定する。
func (m *Machine) SetConfig(cfg Config) {
	if cfg.EscalateSamples < 1 {
		cfg.EscalateSamples = 1
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = cfg
}

// State は現在の段階を返す。
func (m *Machine) State() core.Pressure {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// Since は現在の段階になった時刻を返す（まだ観測していなければゼロ値）。
func (m *Machine) Since() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.since
}

// LastCandidate は直近のサンプルの候補段階を返す（表示用）。
func (m *Machine) LastCandidate() core.Pressure {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastCand
}

// Candidate は 1 回のサンプルだけから見た段階を返す（ヒステリシスなし）。
func (m *Machine) Candidate(s core.MemorySnapshot) core.Pressure {
	m.mu.Lock()
	cfg := m.cfg
	m.mu.Unlock()
	return candidate(cfg, s)
}

func candidate(cfg Config, s core.MemorySnapshot) core.Pressure {
	c := core.PressureNormal
	raise := func(p core.Pressure) {
		if p > c {
			c = p
		}
	}
	if cfg.UseKernelLevel {
		switch {
		case s.KernelLevel >= 4:
			raise(core.PressureCritical)
		case s.KernelLevel >= 2:
			raise(core.PressureWarning)
		}
	}
	// 空き容量が分からないサンプル（PhysicalMB も AvailableMB も無い）では空き容量の判定をしない
	// （0MB 空きと誤認しない）。UsedMB だけがあっても空きは求められない。
	if s.PhysicalMB > 0 || s.AvailableMB != 0 {
		avail := s.AvailableMB
		if avail == 0 && s.PhysicalMB > 0 {
			avail = s.PhysicalMB - s.UsedMB
		}
		if cfg.AvailableCriticalMB > 0 && avail < cfg.AvailableCriticalMB {
			raise(core.PressureCritical)
		} else if cfg.AvailableWarnMB > 0 && avail < cfg.AvailableWarnMB {
			raise(core.PressureWarning)
		}
	}
	// 連続して続くかは EscalateSamples で判定する（1 回のスパイクでは上がらない）。
	if s.Swap != nil && cfg.highSwapOut(*s.Swap) {
		raise(core.PressureWarning)
	} else if s.Swap == nil && cfg.SwapoutWarnMiBPerSec <= 0 && cfg.SwapoutWarnPagesPerSec > 0 && s.SwapOutsPerSec >= cfg.SwapoutWarnPagesPerSec {
		raise(core.PressureWarning) // 従来のページ数だけを持つサンプル
	}
	// s.SwapUsedMB は意図的に使わない。
	return c
}

// Observe はサンプルを 1 つ取り込み、ヒステリシス適用後の段階を返す。
func (m *Machine) Observe(s core.MemorySnapshot) core.Pressure {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := s.At
	if !m.observed {
		m.observed = true
		m.since = now
	}
	cand := candidate(m.cfg, s)
	m.lastCand = cand

	// 連続数の更新（候補が l 以上なら加算、そうでなければ 0 に戻す）。
	for l := core.PressureWarning; l <= core.PressureCritical; l++ {
		if cand >= l {
			m.streak[l]++
		} else {
			m.streak[l] = 0
		}
	}

	// 上げる: 現在より高い段階のうち、連続数を満たす最も高い段階へ。
	for l := core.PressureCritical; l > m.state; l-- {
		if m.streak[l] >= m.cfg.EscalateSamples {
			m.setState(l, now)
			m.lowerSince = time.Time{}
			return m.state
		}
	}

	// 下げる: 候補が現在より低い状態が RecoveryStable 続いたら 1 段だけ下げる。
	if cand < m.state {
		if m.lowerSince.IsZero() {
			m.lowerSince = now
		}
		if now.Sub(m.lowerSince) >= m.cfg.RecoveryStable {
			m.setState(m.state-1, now)
			// 次の段階へ下げるには、新しい段階で改めて RecoveryStable を満たす必要がある。
			m.lowerSince = time.Time{}
			if cand < m.state {
				m.lowerSince = now
			}
		}
	} else {
		// 現在と同じかより高い候補が出たら安定の計測をやり直す。
		m.lowerSince = time.Time{}
	}
	return m.state
}

func (m *Machine) setState(p core.Pressure, now time.Time) {
	if p != m.state {
		m.state = p
		m.since = now
	}
}
