// Package leak はブラウザのメモリリークの兆候を検知する。
//
// 入力は 2 種類:
//   - settled 値: ジョブ終了後、ページとコンテキストを閉じて SettleSeconds 待ってから測ったブラウザ全体のメモリ。
//   - モニタのサンプル: 一定間隔で測ったブラウザ全体のメモリ。
//
// 判定の原則:
//   - どれか 1 つの信号が出たら RecycleRecommended（再起動の推奨）にする。再起動は安価で安全なため。
//   - Suspected（リークの疑い）は、独立した信号が 2 つ以上出て、かつ増加が持続している場合に限る。
//     1 回の大きな跳ね上がりは「1 つの条件」とみなし、どれだけ量が大きくてもリークとは結論しない
//     （傾き・基準からの増加・移動平均はいずれも同じ 1 回の跳ね上がりで同時に出てしまうため）。
//   - 小さな揺れ（ノイズ）は増加として数えない。ノイズの下限は max(16MB, PerJobGrowthMB/8, 直前の値の 2%)。
package leak

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
)

const (
	maxSettled     = 64              // 保持する settled 値の上限
	slopeWindow    = 10              // 1 ジョブあたりの傾きに使う直近の settled 値の数
	minSlopePoints = 4               // 傾きを計算するのに必要な最小件数
	maWindow       = 3               // 移動平均の幅
	maxSamples     = 512             // 保持するモニタのサンプルの上限
	sampleWindow   = 3 * time.Minute // 1 分あたりの増加の計算に使う期間
	minSampleSpan  = time.Minute     // 1 分あたりの増加を判定するのに必要な最短期間
	minSamplePts   = 5
	ewmaAlpha      = 0.3
)

// 信号の名前。
const (
	SignalConsecutive   = "consecutive-increases"
	SignalPerJobSlope   = "per-job-slope"
	SignalBaseline      = "baseline-growth"
	SignalPerMinute     = "per-minute-growth"
	SignalMovingAverage = "moving-average"
)

// Signal は発火した信号。
type Signal struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

// Assessment は判定結果。
type Assessment struct {
	Suspected          bool     `json:"suspected"`
	RecycleRecommended bool     `json:"recycle_recommended"`
	Signals            []Signal `json:"signals"`
	Notes              []string `json:"notes,omitempty"` // 判定の補足（例: 1 回の跳ね上がりのため疑いにしない）
	EWMA               float64  `json:"ewma_mb"`         // settled 値の指数移動平均（値が無ければ -1）
	SlopeMBPerJob      float64  `json:"slope_mb_per_job"`
	SlopeMBPerMin      float64  `json:"slope_mb_per_min"`
	BaselineDeltaMB    float64  `json:"baseline_delta_mb"`
	SettledCount       int      `json:"settled_count"`
	SampleCount        int      `json:"sample_count"`
}

type settledPoint struct {
	jobID int64
	mb    float64
	at    time.Time
}

type samplePoint struct {
	mb float64
	at time.Time
}

// Detector はリーク検知器。並行に使ってよい。
type Detector struct {
	cfg config.LeakConfig

	mu          sync.Mutex
	settled     []settledPoint
	baseline    float64
	hasBaseline bool
	ewma        float64
	hasEWMA     bool
	samples     []samplePoint
	derivEWMA   float64
	hasDeriv    bool
}

// New は検知器を作る。0 以下の閾値は既定値に置き換える。
func New(cfg config.LeakConfig) *Detector {
	def := config.Default().Browser.Leak
	if cfg.ConsecutiveIncreases <= 0 {
		cfg.ConsecutiveIncreases = def.ConsecutiveIncreases
	}
	if cfg.PerJobGrowthMB <= 0 {
		cfg.PerJobGrowthMB = def.PerJobGrowthMB
	}
	if cfg.BaselineGrowthMB <= 0 {
		cfg.BaselineGrowthMB = def.BaselineGrowthMB
	}
	if cfg.PerMinuteGrowthMB <= 0 {
		cfg.PerMinuteGrowthMB = def.PerMinuteGrowthMB
	}
	return &Detector{cfg: cfg}
}

// Reset はブラウザの再起動時に呼ぶ。基準値を含むすべての記録を消す。
func (d *Detector) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.settled = nil
	d.baseline = 0
	d.hasBaseline = false
	d.ewma = 0
	d.hasEWMA = false
	d.samples = nil
	d.derivEWMA = 0
	d.hasDeriv = false
}

// AddSettled はジョブ終了後の settled 値を記録する。起動後の最初の値が基準値になる。
// 負の値（不明）は無視する。
func (d *Detector) AddSettled(jobID int64, mb float64, at time.Time) {
	if mb < 0 || math.IsNaN(mb) || math.IsInf(mb, 0) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.hasBaseline {
		d.baseline = mb
		d.hasBaseline = true
	}
	if !d.hasEWMA {
		d.ewma = mb
		d.hasEWMA = true
	} else {
		d.ewma = ewmaAlpha*mb + (1-ewmaAlpha)*d.ewma
	}
	d.settled = append(d.settled, settledPoint{jobID: jobID, mb: mb, at: at})
	if len(d.settled) > maxSettled {
		d.settled = append([]settledPoint(nil), d.settled[len(d.settled)-maxSettled:]...)
	}
}

// AddSample はモニタのサンプルを記録する。古いサンプルは期間と件数の上限で捨てる。
func (d *Detector) AddSample(mb float64, at time.Time) {
	if mb < 0 || math.IsNaN(mb) || math.IsInf(mb, 0) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if n := len(d.samples); n > 0 {
		prev := d.samples[n-1]
		if !at.After(prev.at) {
			// 時刻が戻った・同時刻のサンプルは微分に使わない
			d.samples[n-1] = samplePoint{mb: mb, at: prev.at}
			return
		}
		dt := at.Sub(prev.at).Minutes()
		deriv := (mb - prev.mb) / dt
		if !d.hasDeriv {
			d.derivEWMA = deriv
			d.hasDeriv = true
		} else {
			d.derivEWMA = ewmaAlpha*deriv + (1-ewmaAlpha)*d.derivEWMA
		}
	}
	d.samples = append(d.samples, samplePoint{mb: mb, at: at})
	cut := 0
	limit := at.Add(-2 * sampleWindow)
	for cut < len(d.samples) && d.samples[cut].at.Before(limit) {
		cut++
	}
	if len(d.samples)-cut > maxSamples {
		cut = len(d.samples) - maxSamples
	}
	if cut > 0 {
		d.samples = append([]samplePoint(nil), d.samples[cut:]...)
	}
}

// noiseFloor は増加として数える最小の差。
func (d *Detector) noiseFloor(prev float64) float64 {
	return math.Max(16, math.Max(float64(d.cfg.PerJobGrowthMB)/8, prev*0.02))
}

// Assess は現在の記録から判定する。
func (d *Detector) Assess() Assessment {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := Assessment{EWMA: -1, SettledCount: len(d.settled), SampleCount: len(d.samples)}
	if d.hasEWMA {
		a.EWMA = d.ewma
	}
	var fired []Signal
	rises := 0 // 直近の窓の中でノイズを超えた増加の回数（持続性の判定に使う）

	// settled 値に基づく信号
	if n := len(d.settled); n > 0 {
		vals := make([]float64, 0, n)
		for _, s := range d.settled {
			vals = append(vals, s.mb)
		}
		last := vals[n-1]
		a.BaselineDeltaMB = last - d.baseline

		// 連続増加（末尾から数える）
		consec := 0
		for i := n - 1; i >= 1; i-- {
			if vals[i]-vals[i-1] >= d.noiseFloor(vals[i-1]) {
				consec++
			} else {
				break
			}
		}
		if consec >= d.cfg.ConsecutiveIncreases {
			fired = append(fired, Signal{Name: SignalConsecutive, Detail: fmt.Sprintf("settled memory increased %d times in a row (threshold %d)", consec, d.cfg.ConsecutiveIncreases)})
		}

		win := vals
		if len(win) > slopeWindow {
			win = win[len(win)-slopeWindow:]
		}
		for i := 1; i < len(win); i++ {
			if win[i]-win[i-1] >= d.noiseFloor(win[i-1]) {
				rises++
			}
		}

		// 1 ジョブあたりの傾き（最小二乗法）
		if len(win) >= minSlopePoints {
			a.SlopeMBPerJob = slopeIndex(win)
			if a.SlopeMBPerJob >= float64(d.cfg.PerJobGrowthMB) {
				fired = append(fired, Signal{Name: SignalPerJobSlope, Detail: fmt.Sprintf("linear regression over last %d settled values: %.0fMB/job (threshold %dMB/job)", len(win), a.SlopeMBPerJob, d.cfg.PerJobGrowthMB)})
			}
		}

		// 基準（起動後最初の settled 値）からの増加
		if n >= 2 && a.BaselineDeltaMB >= float64(d.cfg.BaselineGrowthMB) {
			fired = append(fired, Signal{Name: SignalBaseline, Detail: fmt.Sprintf("settled %.0fMB is %.0fMB above baseline %.0fMB (threshold %dMB)", last, a.BaselineDeltaMB, d.baseline, d.cfg.BaselineGrowthMB)})
		}

		// 移動平均: 直近 maWindow 件の平均と、その前の maWindow 件（足りなければ先頭から）の平均の差を
		// 窓の中心間の距離（ジョブ数）で割った値
		if n >= maWindow+2 {
			lastMA := mean(vals[n-maWindow:])
			startPrev := max(0, n-2*maWindow)
			prev := vals[startPrev : n-maWindow]
			prevMA := mean(prev)
			centerLast := float64(n-maWindow) + float64(maWindow-1)/2
			centerPrev := float64(startPrev) + float64(len(prev)-1)/2
			if dist := centerLast - centerPrev; dist > 0 {
				perJob := (lastMA - prevMA) / dist
				if perJob >= float64(d.cfg.PerJobGrowthMB) {
					fired = append(fired, Signal{Name: SignalMovingAverage, Detail: fmt.Sprintf("moving average (%d) rose from %.0fMB to %.0fMB: %.0fMB/job (threshold %dMB/job)", maWindow, prevMA, lastMA, perJob, d.cfg.PerJobGrowthMB)})
				}
			}
		}
	}

	// モニタのサンプルに基づく 1 分あたりの増加
	perMinuteSustained := false
	if len(d.samples) > 0 {
		end := d.samples[len(d.samples)-1].at
		start := end.Add(-sampleWindow)
		var xs, ys []float64
		ups, steps := 0, 0
		var prev *samplePoint
		for i := range d.samples {
			s := d.samples[i]
			if s.at.Before(start) {
				continue
			}
			xs = append(xs, s.at.Sub(start).Minutes())
			ys = append(ys, s.mb)
			if prev != nil {
				steps++
				if s.mb > prev.mb {
					ups++
				}
			}
			prev = &d.samples[i]
		}
		if len(xs) >= 2 {
			a.SlopeMBPerMin = slopeXY(xs, ys)
		}
		span := time.Duration((xs[len(xs)-1] - xs[0]) * float64(time.Minute))
		if len(xs) >= minSamplePts && span >= minSampleSpan &&
			a.SlopeMBPerMin >= float64(d.cfg.PerMinuteGrowthMB) && d.derivEWMA >= float64(d.cfg.PerMinuteGrowthMB)/2 {
			fired = append(fired, Signal{Name: SignalPerMinute, Detail: fmt.Sprintf("monitor samples over %s: %.0fMB/min, EWMA of derivative %.0fMB/min (threshold %dMB/min)", span.Round(time.Second), a.SlopeMBPerMin, d.derivEWMA, d.cfg.PerMinuteGrowthMB)})
			// 増えたステップが過半なら、1 回の跳ね上がりではなく持続的な増加とみなす
			if steps > 0 && float64(ups)/float64(steps) >= 0.6 {
				perMinuteSustained = true
			}
		}
	}

	sort.SliceStable(fired, func(i, j int) bool { return signalOrder(fired[i].Name) < signalOrder(fired[j].Name) })
	a.Signals = fired
	a.RecycleRecommended = len(fired) > 0
	sustained := rises >= 2 || perMinuteSustained
	a.Suspected = len(fired) >= 2 && sustained
	if len(fired) >= 2 && !sustained {
		a.Notes = append(a.Notes, "growth came from a single jump; recycle is recommended but a leak is not concluded")
	}
	if len(fired) == 1 {
		a.Notes = append(a.Notes, "only one signal fired; a leak is not concluded from a single condition")
	}
	return a
}

func signalOrder(name string) int {
	switch name {
	case SignalConsecutive:
		return 0
	case SignalPerJobSlope:
		return 1
	case SignalBaseline:
		return 2
	case SignalMovingAverage:
		return 3
	case SignalPerMinute:
		return 4
	}
	return 9
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// slopeIndex は x=0,1,2,... に対する最小二乗の傾き。
func slopeIndex(ys []float64) float64 {
	xs := make([]float64, len(ys))
	for i := range xs {
		xs[i] = float64(i)
	}
	return slopeXY(xs, ys)
}

func slopeXY(xs, ys []float64) float64 {
	n := len(xs)
	if n < 2 {
		return 0
	}
	mx, my := mean(xs), mean(ys)
	var num, den float64
	for i := 0; i < n; i++ {
		num += (xs[i] - mx) * (ys[i] - my)
		den += (xs[i] - mx) * (xs[i] - mx)
	}
	if den == 0 {
		return 0
	}
	return num / den
}
