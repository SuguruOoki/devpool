// Package tune は、環境に合わせた設定を実測から選ぶための計算。設定の変更はしない。
package tune

import (
	"fmt"
	"math"
	"sort"
)

// Core は CPU のコアの種類（性能の高い順）。
type Core struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// Trial は 1 回の実行の実測。
type Trial struct {
	Workers int     `json:"workers"`
	Seconds float64 `json:"seconds"`
	PeakMB  int64   `json:"peak_mb"`
	OK      bool    `json:"ok"`
	JobID   int64   `json:"job_id"`
	State   string  `json:"state"`
}

// Result はワーカー数ごとの集計。
type Result struct {
	Workers int     `json:"workers"`
	Runs    int     `json:"runs"`
	Failed  int     `json:"failed"`
	Seconds float64 `json:"seconds"`     // 最速の実行（最初の実行に含まれるキャッシュ作成を避ける）
	PeakMB  int64   `json:"peak_mb"`     // 最大値
	Cost    float64 `json:"cost_gb_sec"` // 時間 × メモリ。小さいほど、ほかのジョブの待機を増やさない
	Usable  bool    `json:"usable"`      // 全回成功し、実測がある
}

// Candidates は比較するワーカー数。1 と小さい並列数に、最も速いコアの数を加える。limit は CPU の予算。
func Candidates(cores []Core, limit int) []int {
	set := map[int]bool{1: true, 2: true, 4: true}
	if len(cores) > 1 {
		set[cores[0].Count] = true
	}
	var out []int
	for n := range set {
		if n >= 1 && n <= max(1, limit) {
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// Order は実行順。回ごとに向きを変え、キャッシュや温度の影響が片方に偏らないようにする。
func Order(workers []int, rounds int) []int {
	var out []int
	for r := range rounds {
		for i := range workers {
			if r%2 == 1 {
				i = len(workers) - 1 - i
			}
			out = append(out, workers[i])
		}
	}
	return out
}

// Choose は、使えるもののうち時間 × メモリが最小のワーカー数を選ぶ。
// 1 ワーカーより 10% 以上速くならなければ、変更の手間に見合わないため 1 のままにする。0 は判断できないことを表す。
func Choose(trials []Trial) ([]Result, int, string) {
	by := map[int]*Result{}
	for _, t := range trials {
		r := by[t.Workers]
		if r == nil {
			r = &Result{Workers: t.Workers, Seconds: math.Inf(1)}
			by[t.Workers] = r
		}
		r.Runs++
		if !t.OK || t.PeakMB <= 0 || t.Seconds <= 0 {
			r.Failed++
			continue
		}
		r.Seconds, r.PeakMB = min(r.Seconds, t.Seconds), max(r.PeakMB, t.PeakMB)
	}
	var out []Result
	for _, r := range by {
		if math.IsInf(r.Seconds, 1) {
			r.Seconds = 0
		}
		r.Usable = r.Failed == 0
		r.Cost = math.Round(r.Seconds*float64(r.PeakMB)/1024*100) / 100
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Workers < out[j].Workers })
	if len(out) == 0 || out[0].Workers != 1 || !out[0].Usable {
		return out, 0, "基準になる 1 ワーカーの実測がそろっていないため、判断できない"
	}
	cost := func(r Result) float64 { return r.Seconds * float64(r.PeakMB) }
	best := out[0]
	for _, r := range out[1:] {
		if r.Usable && cost(r) < cost(best) && r.Seconds <= out[0].Seconds*.9 {
			best = r
		}
	}
	if best.Workers == 1 {
		return out, 1, "並列にしても、増えるメモリに見合うほど速くならなかった"
	}
	return out, best.Workers, fmt.Sprintf("時間 × メモリが最小（%.1f 秒 → %.1f 秒、ピーク %d → %d MiB）", out[0].Seconds, best.Seconds, out[0].PeakMB, best.PeakMB)
}
