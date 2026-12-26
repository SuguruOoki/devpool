// Package memlog は、メモリの記録と、配分を見直すための集計を扱う。設定の変更は行わない。
package memlog

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/estimator"
	"github.com/SuguruOoki/devpool/internal/store"
)

const (
	// Interval は記録の間隔。Retention を過ぎた記録は消す。
	Interval  = time.Minute
	Retention = 30 * 24 * time.Hour
	// Schema は report の形式。互換性のない変更で上げる。
	Schema = "devpool.memory-report/1"
	// MinRuns は調整候補を出すのに必要な、種別ごとの実行回数。
	MinRuns = 20
)

// Sample は 1 回分の記録。コマンドの引数・パス・環境変数は含めない。
// Min / Max は、前回の記録からの間に観測した値（2 秒ごとの計測の極値）。
type Sample struct {
	At             time.Time        `json:"at"`
	UsedMB         int64            `json:"used_mb"`
	MaxUsedMB      int64            `json:"max_used_mb"`
	AvailableMB    int64            `json:"available_mb"`
	MinAvailableMB int64            `json:"min_available_mb"`
	CompressedMB   int64            `json:"compressed_mb"`
	SwapUsedMB     int64            `json:"swap_used_mb"`
	MaxSwapOut     float64          `json:"max_swapout_pages_per_sec"`
	Pressure       string           `json:"pressure"` // 区間中で最も悪い段階
	ReservedMB     int64            `json:"reserved_mb"`
	ManagedMB      int64            `json:"managed_mb"`   // 実行中ジョブの実測の合計
	FootprintMB    int64            `json:"footprint_mb"` // 全プロセスの phys_footprint（圧縮・スワップ分を含む）
	Apps           map[string]int64 `json:"apps_mb,omitempty"`
	Jobs           []JobPoint       `json:"jobs,omitempty"`
}

// JobPoint は記録時点のジョブ。
type JobPoint struct {
	ID         int64  `json:"id"`
	Project    string `json:"project,omitempty"`
	Kind       string `json:"kind"`
	State      string `json:"state"`
	EstimateMB int64  `json:"estimate_mb"`
	MeasuredMB int64  `json:"measured_mb,omitempty"`
	WaitCode   string `json:"wait_code,omitempty"`
}

// Window は、記録と記録の間の極値を持つ。
type Window struct {
	n                 int
	maxUsed, minAvail int64
	maxSwapOut        float64
	worst             core.Pressure
	last              time.Time
}

// Observe は計測値を加え、記録すべき時刻なら true を返す。段階が悪化したときは間隔を待たない。
func (w *Window) Observe(m core.MemorySnapshot, now time.Time) bool {
	worse := w.n > 0 && m.Pressure > w.worst
	if w.n == 0 {
		w.maxUsed, w.minAvail, w.worst = m.UsedMB, m.AvailableMB, m.Pressure
	}
	w.n++
	w.maxUsed, w.minAvail = max(w.maxUsed, m.UsedMB), min(w.minAvail, m.AvailableMB)
	w.maxSwapOut, w.worst = max(w.maxSwapOut, m.SwapOutsPerSec), max(w.worst, m.Pressure)
	return worse || w.last.IsZero() || now.Sub(w.last) >= Interval || now.Before(w.last)
}

// Flush は記録を作り、次の区間を始める。
func (w *Window) Flush(m core.MemorySnapshot, now time.Time) Sample {
	s := Sample{At: now, UsedMB: m.UsedMB, MaxUsedMB: w.maxUsed, AvailableMB: m.AvailableMB, MinAvailableMB: w.minAvail,
		CompressedMB: m.CompressedMB, SwapUsedMB: m.SwapUsedMB, MaxSwapOut: math.Round(w.maxSwapOut), Pressure: w.worst.String()}
	*w = Window{last: now}
	return s
}

// Tunables は、メモリ配分に関わる設定。
type Tunables struct {
	PhysicalMB        int64            `json:"physical_mb"`
	ReserveGB         float64          `json:"resources.emergency_reserve_gb"`
	DesktopGB         float64          `json:"resources.desktop_baseline_gb"`
	HeavyConcurrency  int              `json:"resources.heavy_job_concurrency"`
	SafetyFactor      float64          `json:"scheduler.safety_factor"`
	MinSamples        int              `json:"scheduler.min_samples"`
	DefaultTimeoutSec int              `json:"scheduler.default_timeout_seconds"`
	EstimatesMB       map[string]int64 `json:"estimates_mb"`
}

// Stat は分布。
type Stat struct {
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
	Max int64 `json:"max"`
}

func stat(xs []int64) Stat {
	if len(xs) == 0 {
		return Stat{}
	}
	s := append([]int64{}, xs...)
	sort.Slice(s, func(a, b int) bool { return s[a] < s[b] })
	at := func(p float64) int64 { return s[max(0, int(math.Ceil(p*float64(len(s))))-1)] }
	return Stat{P50: at(.5), P95: at(.95), Max: s[len(s)-1]}
}

// Report は devpool memory report の応答。
type Report struct {
	Schema        string            `json:"schema"`
	Since         time.Time         `json:"since"`
	Until         time.Time         `json:"until"`
	Coverage      Coverage          `json:"coverage"`
	Current       Tunables          `json:"current_settings"`
	ConfigPath    string            `json:"config_path"`
	ConfigChanges []ConfigChange    `json:"config_changes"`
	Machine       Machine           `json:"machine"`
	Apps          []App             `json:"apps"`
	JobKinds      []Kind            `json:"job_kinds"`
	WaitMinutes   []Wait            `json:"wait_minutes"`
	Hourly        []Hour            `json:"hourly"`
	Findings      []Finding         `json:"findings"`
	Rules         []string          `json:"rules"`
	Definitions   map[string]string `json:"definitions"`
}

// Coverage は記録がどれだけそろっているか。
type Coverage struct {
	Samples         int       `json:"samples"`
	FirstSample     time.Time `json:"first_sample,omitempty"`
	RecordedMinutes int       `json:"recorded_minutes"`
	PeriodMinutes   int       `json:"period_minutes"`
	Jobs            int       `json:"jobs"`
	JobsTruncated   bool      `json:"jobs_truncated"`
}

// ConfigChange は設定が変わった時点と、その時点の設定（前後の比較に使う）。
type ConfigChange struct {
	At       time.Time `json:"at"`
	Settings string    `json:"settings_json"`
}

// Machine はマシン全体の分布。
type Machine struct {
	UsedMB            Stat               `json:"used_mb"`
	MinAvailableMB    int64              `json:"min_available_mb"`
	MedianAvailableMB int64              `json:"median_available_mb"`
	SwapUsedMB        Stat               `json:"swap_used_mb"`
	PressurePercent   map[string]float64 `json:"pressure_percent"`
}

// App は管理対象外を含むアプリごとの使用量。
type App struct {
	Name    string `json:"name"`
	MB      Stat   `json:"mb"`
	Samples int    `json:"samples"`
}

// Kind はジョブの種別ごとの、予測と実測の差。
type Kind struct {
	Project          string  `json:"project"`
	Kind             string  `json:"kind"`
	Mode             string  `json:"mode"`
	Cold             bool    `json:"cold"`
	Runs             int     `json:"runs"` // 実測のある実行
	PeakMB           Stat    `json:"peak_mb"`
	EstimateMB       Stat    `json:"estimate_mb"`
	LatestEstimateMB int64   `json:"latest_estimate_mb"`
	LatestBasis      string  `json:"latest_estimate_basis"`
	OverRunPercent   float64 `json:"peak_over_estimate_percent"`
	UnusedPercent    float64 `json:"unused_reservation_percent"`
	WaitSec          Stat    `json:"wait_seconds"`
	NeverStarted     int     `json:"timed_out_before_start"`
	CanceledWaiting  int     `json:"canceled_before_start"`
	Skipped          int     `json:"skipped"`
	Exhausted        int     `json:"resource_exhausted"`
	Scopes           []Scope `json:"scopes,omitempty"`

	peaks, ests, waits []int64
	over               int
	unused, reserved   int64
	scopes             map[string]*Scope
}

// Scope は同じ引数の実行のまとまり。引数は出さず、識別用のハッシュだけを出す。
type Scope struct {
	ID     string `json:"id"`
	Tool   string `json:"tool"`
	Runs   int    `json:"runs"`
	PeakMB Stat   `json:"peak_mb"`
	peaks  []int64
}

// Wait は待機理由ごとの延べ時間。
type Wait struct {
	Code    string  `json:"code"`
	Kind    string  `json:"kind"`
	Minutes float64 `json:"job_minutes"`
}

// Hour は 1 時間ごとの推移。
type Hour struct {
	At             time.Time `json:"at"`
	AvgUsedMB      int64     `json:"avg_used_mb"`
	MinAvailableMB int64     `json:"min_available_mb"`
	MaxManagedMB   int64     `json:"max_managed_mb"`
	MaxQueued      int       `json:"max_queued"`
	n              int64
}

// Finding は調整候補。Setting が空なら、設定ではなく運用や実装で対処する。
type Finding struct {
	Code     string `json:"code"`
	Target   string `json:"target"`
	Evidence string `json:"evidence"`
	Setting  string `json:"setting,omitempty"`
	Current  any    `json:"current,omitempty"`
	Proposed any    `json:"proposed,omitempty"`
	Tradeoff string `json:"tradeoff"`
}

func percent(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return math.Round(a/b*1000) / 10
}

// Build は記録とジョブの履歴を集計する。
func Build(samples []Sample, jobs []store.JobRecord, cur Tunables, since, until time.Time) Report {
	r := Report{Schema: Schema, Since: since, Until: until, Current: cur,
		ConfigChanges: []ConfigChange{}, Apps: []App{}, JobKinds: []Kind{}, WaitMinutes: []Wait{}, Hourly: []Hour{}, Findings: []Finding{},
		Rules: []string{
			"設定は自動で変更しない。変更内容と根拠をユーザーに示し、承認を得てから変更する。",
			"一度に変える設定は 1 つ。変更後の期間を --since で指定し、同じ指標で前後を比べる。",
			"待機時間の短縮だけで判断しない。pressure_percent、swap_used_mb、resource_exhausted が悪化したら元に戻す。",
			"coverage の記録が短い、または runs が少ない項目は、結論を出さずに記録を続ける。",
		},
		Definitions: map[string]string{
			"peak_mb":                    "ジョブのプロセス群の phys_footprint の最大値（MiB）。圧縮・スワップ分を含む",
			"unused_reservation_percent": "予測値のうち、ピーク時にも使わなかった割合",
			"apps":                       "閾値以上か監視対象のプロセスだけの合計。devpool のジョブも含む。物理メモリの使用量とは一致しない",
			"wait_minutes":               "記録時点で待機していたジョブの延べ時間。同じ時間帯に 2 件待てば 2 倍になる",
			"timed_out_before_start":     "待機したままタイムアウトし、一度も実行されなかった件数",
		}}
	r.machine(samples)
	r.kinds(jobs)
	r.Coverage.PeriodMinutes = int(until.Sub(since).Minutes())
	r.Coverage.Jobs = len(jobs)
	r.find()
	return r
}

func (r *Report) machine(samples []Sample) {
	r.Coverage.Samples = len(samples)
	r.Machine.PressurePercent = map[string]float64{}
	if len(samples) == 0 {
		return
	}
	r.Coverage.FirstSample = samples[0].At
	var used, avail, swap []int64
	apps, waits, press := map[string][]int64{}, map[[2]string]float64{}, map[string]float64{}
	hours := map[int64]*Hour{}
	r.Machine.MinAvailableMB = samples[0].MinAvailableMB
	total := 0.0
	for i, s := range samples {
		// 各記録は直前の区間を表す。停止・スリープ中の空白は数えない。
		w := Interval.Minutes()
		if i > 0 {
			w = min(max(s.At.Sub(samples[i-1].At), 0), 2*Interval).Minutes()
		}
		total += w
		press[s.Pressure] += w
		used, avail, swap = append(used, s.UsedMB), append(avail, s.AvailableMB), append(swap, s.SwapUsedMB)
		r.Machine.MinAvailableMB = min(r.Machine.MinAvailableMB, s.MinAvailableMB)
		for k, v := range s.Apps {
			apps[k] = append(apps[k], v)
		}
		queued := 0
		for _, j := range s.Jobs {
			if j.State == string(core.StateQueued) {
				queued++
				waits[[2]string{j.WaitCode, j.Kind}] += w
			}
		}
		at := s.At.Truncate(time.Hour)
		h := hours[at.Unix()]
		if h == nil {
			h = &Hour{At: at, MinAvailableMB: s.MinAvailableMB}
			hours[at.Unix()] = h
		}
		h.n++
		h.AvgUsedMB += s.UsedMB
		h.MinAvailableMB = min(h.MinAvailableMB, s.MinAvailableMB)
		h.MaxManagedMB, h.MaxQueued = max(h.MaxManagedMB, s.ManagedMB), max(h.MaxQueued, queued)
	}
	r.Coverage.RecordedMinutes = int(total)
	r.Machine.UsedMB, r.Machine.SwapUsedMB, r.Machine.MedianAvailableMB = stat(used), stat(swap), stat(avail).P50
	for k, v := range press {
		r.Machine.PressurePercent[k] = percent(v, total)
	}
	for k, v := range apps {
		r.Apps = append(r.Apps, App{Name: k, MB: stat(v), Samples: len(v)})
	}
	sort.Slice(r.Apps, func(a, b int) bool {
		x, y := r.Apps[a], r.Apps[b]
		return x.MB.P50 > y.MB.P50 || x.MB.P50 == y.MB.P50 && x.Name < y.Name
	})
	for k, v := range waits {
		r.WaitMinutes = append(r.WaitMinutes, Wait{Code: k[0], Kind: k[1], Minutes: math.Round(v*10) / 10})
	}
	sort.Slice(r.WaitMinutes, func(a, b int) bool {
		x, y := r.WaitMinutes[a], r.WaitMinutes[b]
		return x.Minutes > y.Minutes || x.Minutes == y.Minutes && x.Code+x.Kind < y.Code+y.Kind
	})
	for _, h := range hours {
		h.AvgUsedMB /= h.n
		r.Hourly = append(r.Hourly, *h)
	}
	sort.Slice(r.Hourly, func(a, b int) bool { return r.Hourly[a].At.Before(r.Hourly[b].At) })
}

// kinds は新しい順の履歴を、予測に使う単位（プロジェクト・種別・モード・cold）でまとめる。
func (r *Report) kinds(jobs []store.JobRecord) {
	m := map[string]*Kind{}
	for _, j := range jobs {
		key := fmt.Sprintf("%s\x00%s\x00%s\x00%t", j.Project, j.Kind, j.Mode, j.Cold)
		k := m[key]
		if k == nil {
			k = &Kind{Project: j.Project, Kind: string(j.Kind), Mode: string(j.Mode), Cold: j.Cold,
				LatestEstimateMB: j.EstimateMB, LatestBasis: j.EstimateBasis, scopes: map[string]*Scope{}}
			m[key] = k
		}
		switch {
		case j.State == core.StateSkipped:
			k.Skipped++
		case j.State == core.StateResourceExhausted:
			k.Exhausted++
		case j.StartedAt.IsZero() && j.State == core.StateTimedOut:
			k.NeverStarted++
		case j.StartedAt.IsZero() && j.State == core.StateCanceled:
			k.CanceledWaiting++
		}
		if !j.StartedAt.IsZero() {
			k.waits = append(k.waits, int64(max(0, j.StartedAt.Sub(j.EnqueuedAt)).Seconds()))
		}
		// 予測と同じ条件の実測だけを使う
		if j.PeakMB <= 0 || j.State != core.StateSucceeded && j.State != core.StateFailed {
			continue
		}
		k.peaks, k.ests = append(k.peaks, j.PeakMB), append(k.ests, j.EstimateMB)
		k.reserved += j.EstimateMB
		k.unused += max(0, j.EstimateMB-j.PeakMB)
		if j.PeakMB > j.EstimateMB {
			k.over++
		}
		tool := filepath.Base(strings.SplitN(j.Command, " ", 2)[0])
		sum := sha256.Sum256([]byte(j.Scope))
		id := hex.EncodeToString(sum[:4])
		s := k.scopes[tool+id]
		if s == nil {
			s = &Scope{ID: id, Tool: tool}
			k.scopes[tool+id] = s
		}
		s.peaks = append(s.peaks, j.PeakMB)
	}
	for _, k := range m {
		k.Runs = len(k.peaks)
		k.PeakMB, k.EstimateMB, k.WaitSec = stat(k.peaks), stat(k.ests), stat(k.waits)
		k.OverRunPercent = percent(float64(k.over), float64(k.Runs))
		k.UnusedPercent = percent(float64(k.unused), float64(k.reserved))
		for _, s := range k.scopes {
			if s.Runs = len(s.peaks); s.Runs >= 3 {
				s.PeakMB = stat(s.peaks)
				k.Scopes = append(k.Scopes, *s)
			}
		}
		sort.Slice(k.Scopes, func(a, b int) bool {
			x, y := k.Scopes[a], k.Scopes[b]
			return x.Runs > y.Runs || x.Runs == y.Runs && x.Tool+x.ID < y.Tool+y.ID
		})
		if len(k.Scopes) > 5 {
			k.Scopes = k.Scopes[:5]
		}
		r.JobKinds = append(r.JobKinds, *k)
	}
	sort.Slice(r.JobKinds, func(a, b int) bool {
		x, y := r.JobKinds[a], r.JobKinds[b]
		return x.Runs > y.Runs || x.Runs == y.Runs && x.Project+x.Kind+x.Mode < y.Project+y.Kind+y.Mode
	})
}

func (r *Report) find() {
	add := func(f Finding) { r.Findings = append(r.Findings, f) }
	peaks := map[string][]int64{}
	spread := map[string][2]int64{} // プロジェクトごとの P95 の最小と最大
	never := 0
	for _, k := range r.JobKinds {
		never += k.NeverStarted
		peaks[k.Kind] = append(peaks[k.Kind], k.peaks...)
		if k.Runs < MinRuns {
			continue
		}
		lo, hi := k.PeakMB.P95, k.PeakMB.P95
		if v, ok := spread[k.Kind]; ok {
			lo, hi = min(lo, v[0]), max(hi, v[1])
		}
		spread[k.Kind] = [2]int64{lo, hi}
		target := strings.Trim(k.Project+" "+k.Kind+" "+k.Mode, " ")
		// 過去に超過していても、最新の予測が P95 を上回っていれば解消済みとみなす
		if k.OverRunPercent > 5 && k.PeakMB.P95 > k.LatestEstimateMB {
			add(Finding{Code: "estimate_too_low", Target: target,
				Evidence: fmt.Sprintf("%d 件中 %.1f%% で実測が予測を超えた（ピーク P95 %d MiB / 最新の予測 %d MiB）", k.Runs, k.OverRunPercent, k.PeakMB.P95, k.LatestEstimateMB),
				Setting:  "scheduler.safety_factor", Current: r.Current.SafetyFactor,
				Tradeoff: "上げると同時実行時のメモリ不足は減るが、全種別の待機が増える。超過が初期値を使った時期に偏っていないかを先に確認する"})
		}
		if k.PeakMB.P50*2 <= k.LatestEstimateMB && k.PeakMB.P50*2 <= k.PeakMB.P95 {
			add(Finding{Code: "mixed_workloads", Target: target,
				Evidence: fmt.Sprintf("%d 件のピークは中央値 %d / P95 %d MiB とばらつきが大きく、最新の予測は %d MiB", k.Runs, k.PeakMB.P50, k.PeakMB.P95, k.LatestEstimateMB),
				Tradeoff: "予測値を一律に下げると、大きい実行でメモリが不足する。scopes を見て、対象範囲ごとに予測を分けられるかを検討する"})
		}
	}
	names := make([]string, 0, len(peaks))
	for k := range peaks {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		cur := r.Current.EstimatesMB[k]
		if len(peaks[k]) < MinRuns || cur <= 0 {
			continue
		}
		if v := spread[k]; v[1] > 2*v[0] {
			continue // プロジェクト間の差が大きく、1 つの初期値にまとめられない
		}
		want := estimator.WithSafetyFactor(stat(peaks[k]).P95, r.Current.SafetyFactor)
		want = (want + 99) / 100 * 100
		if ratio := float64(want) / float64(cur); ratio > 1.25 || ratio < 0.8 {
			add(Finding{Code: "initial_estimate", Target: k,
				Evidence: fmt.Sprintf("全プロジェクト %d 件のピーク P95 × %.2f は %d MiB、初期値は %d MiB", len(peaks[k]), r.Current.SafetyFactor, want, cur),
				Setting:  "estimates_mb." + k, Current: cur, Proposed: want,
				Tradeoff: fmt.Sprintf("実測が %d 件未満の組み合わせにだけ効く。十分な履歴があるジョブの予測は変わらない", max(1, r.Current.MinSamples))})
		}
	}
	if never > 0 {
		add(Finding{Code: "timed_out_waiting", Target: "queue", Evidence: fmt.Sprintf("%d 件が一度も実行されずにタイムアウトした", never),
			Tradeoff: "上限時間を延ばすだけでは空きメモリは増えない。wait_minutes の理由を確かめ、memory_headroom なら apps の使用量を先に減らす"})
	}
	for _, a := range r.Apps {
		// 1 時間以上、物理メモリの 1/6 以上を使い続けているもの
		if a.Samples >= 60 && r.Current.PhysicalMB > 0 && a.MB.P50*6 >= r.Current.PhysicalMB {
			add(Finding{Code: "heavy_app", Target: a.Name, Evidence: fmt.Sprintf("中央値 %d / P95 %d MiB（%d 回の記録）", a.MB.P50, a.MB.P95, a.Samples),
				Tradeoff: "devpool は管理対象外のアプリを停止しない。タブや VM のメモリ上限の見直しをユーザーに提案する"})
		}
	}
}
