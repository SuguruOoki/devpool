package pressure

import (
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

const (
	swapWindow = 5 * time.Minute
	// 最短の設定間隔 1 秒で 5 分間。長時間の監視でも保持量を固定する。
	swapPoints = 301
)

type usagePoint struct {
	at   time.Time
	used float64
}

// SwapMonitor は単一の計測ループからだけ使う。集計結果に内部バッファは渡さない。
type SwapMonitor struct {
	prev        core.SwapSample
	points      [swapPoints]usagePoint
	head, count int
	out, usage  swapAlert
}

// swapAlert はスワップだけの通知状態。カーネルや空き容量の警告とは独立に変化する。
type swapAlert struct {
	streak      int
	active      bool
	stableSince time.Time
}

func (a *swapAlert) observe(now time.Time, known, high bool, samples int, recovery time.Duration) {
	if !known {
		// 欠測を低負荷の確認に数えない。
		a.gap()
		return
	}
	if high {
		a.stableSince = time.Time{}
		if !a.active {
			a.streak++
			a.active = a.streak >= max(samples, 1)
		}
		return
	}
	a.streak = 0
	if a.active {
		if a.stableSince.IsZero() {
			a.stableSince = now
		}
		if now.Sub(a.stableSince) >= recovery {
			*a = swapAlert{}
		}
	}
}

func (a *swapAlert) gap() {
	a.streak, a.stableSince = 0, time.Time{}
}

func (c Config) swapLimit(pageBytes uint64) float64 {
	if c.SwapoutWarnMiBPerSec > 0 {
		return c.SwapoutWarnMiBPerSec
	}
	return max(c.SwapoutWarnPagesPerSec, 0) * (float64(pageBytes) / (1 << 20))
}

func (c Config) highSwapOut(r core.SwapReport) bool {
	limit := c.swapLimit(r.PageBytes)
	return r.Rates != nil && limit > 0 && r.Rates.OutMiBPerSec >= limit
}

// Observe は 2 回の時間差とページ差から速度を求める。スリープや計測中断を
// またぐ平均値を直近の速度としないよう、壁時計と単調時計を両方確認する。
func (m *SwapMonitor) Observe(s core.SwapSample, cfg Config, interval time.Duration) core.SwapReport {
	r := core.SwapReport{
		At: s.At, PageBytes: s.PageBytes, Usage: s.Usage,
		WarnOutMiBPerSec: cfg.swapLimit(s.PageBytes), WarnUsedMiB: cfg.SwapUsedWarnMiB,
	}
	prev := m.prev
	dt := s.At.Sub(prev.At)
	wall := s.At.Round(0).Sub(prev.At.Round(0))
	maxGap := 3 * max(time.Second, interval)
	if prev.At.IsZero() || dt <= 0 || dt > maxGap || wall <= 0 || wall > maxGap {
		m.count, m.head = 0, 0
		m.out.gap()
		m.usage.gap()
	} else if s.PageBytes > 0 && s.PageBytes == prev.PageBytes && s.PagesIn >= prev.PagesIn && s.PagesOut >= prev.PagesOut {
		seconds := dt.Seconds()
		pageMiB := float64(s.PageBytes) / (1 << 20)
		out := float64(s.PagesOut-prev.PagesOut) / seconds
		r.Rates = &core.SwapRates{
			Seconds: seconds, OutPagesPerSec: out,
			InMiBPerSec:  float64(s.PagesIn-prev.PagesIn) / seconds * pageMiB,
			OutMiBPerSec: out * pageMiB,
		}
	}
	if s.Usage != nil {
		r.Trend = m.trend(s.At, s.Usage.UsedMiB)
	} else {
		m.count, m.head = 0, 0
	}
	m.prev = s
	if cfg.SwapoutWarnMiBPerSec <= 0 && cfg.SwapoutWarnPagesPerSec <= 0 {
		m.out = swapAlert{}
	} else {
		m.out.observe(s.At, r.Rates != nil, cfg.highSwapOut(r), cfg.EscalateSamples, cfg.RecoveryStable)
	}
	if cfg.SwapUsedWarnMiB <= 0 {
		m.usage = swapAlert{}
	} else {
		m.usage.observe(s.At, s.Usage != nil, s.Usage != nil && s.Usage.UsedMiB >= cfg.SwapUsedWarnMiB, 1, cfg.RecoveryStable)
	}
	r.OutWarning, r.UsageHigh = m.out.active, m.usage.active
	return r
}

func (m *SwapMonitor) trend(at time.Time, used float64) *core.SwapTrend {
	for m.count > 0 && (m.count == len(m.points) || at.Sub(m.points[m.head].at) > swapWindow) {
		m.head = (m.head + 1) % len(m.points)
		m.count--
	}
	m.points[(m.head+m.count)%len(m.points)] = usagePoint{at, used}
	m.count++
	if m.count < 2 {
		return nil
	}
	first := m.points[m.head]
	peak := used
	for i := 0; i < m.count; i++ {
		peak = max(peak, m.points[(m.head+i)%len(m.points)].used)
	}
	return &core.SwapTrend{Seconds: at.Sub(first.at).Seconds(), ChangeMiB: used - first.used, PeakMiB: peak}
}
