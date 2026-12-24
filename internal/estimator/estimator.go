// Package estimator はジョブのピークメモリを過去の実測から予測する。
//
// 実測が少ないうちは設定の初期値（保守的な大きめの値）を使い、十分に集まったら
// P95（nearest-rank）に安全係数を掛けた値を使う。
package estimator

import (
	"fmt"
	"math"
	"sort"
	"strconv"
)

// FloorMB は予測値の下限。極端に小さい実測が混じっても予約が 0 近くにならないようにする。
const FloorMB int64 = 64

// Estimate は実測のピーク（MB）の履歴から予測ピークを返す。
//
//   - 0 以下の実測（取得失敗など）は無視する。
//   - 有効な実測が minSamples 件未満なら initialMB を返す（basis "initial"）。minSamples が 1 未満なら 1 とみなす。
//   - それ以外は P95（nearest-rank）× factor を切り上げた値を返す（basis 例 "p95(n=20)*1.15"）。factor が 0 以下なら 1 とみなす。
//   - どちらの場合も FloorMB を下回らない。
func Estimate(samples []int64, initialMB int64, minSamples int, factor float64) (mb int64, basis string) {
	if minSamples < 1 {
		minSamples = 1
	}
	if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
		factor = 1
	}
	valid := positive(samples)
	if len(valid) < minSamples {
		return max(initialMB, FloorMB), "initial"
	}
	p := percentileSorted(valid, 95)
	basis = fmt.Sprintf("p95(n=%d)*%s", len(valid), strconv.FormatFloat(factor, 'f', -1, 64))
	return WithSafetyFactor(p, factor), basis
}

// WithSafetyFactor applies the same rounding and floor to a measured peak
// whether it was selected from all jobs or a narrower group.
func WithSafetyFactor(peak int64, factor float64) int64 {
	// 浮動小数の誤差（例: 2000*1.1 = 2200.0000000000005）で 1 MB 余計に切り上げないよう微小量を引く。
	v := int64(math.Ceil(float64(peak)*factor - 1e-6))
	return max(v, FloorMB)
}

// P95 は 0 以下を除いた実測の P95（nearest-rank）を返す。有効な実測が無ければ 0。
func P95(samples []int64) int64 {
	return Percentile(samples, 95)
}

// Percentile は 0 以下を除いた実測の p パーセンタイル（nearest-rank, 0 < p <= 100）を返す。
// 有効な実測が無ければ 0。
func Percentile(samples []int64, p float64) int64 {
	valid := positive(samples)
	if len(valid) == 0 {
		return 0
	}
	return percentileSorted(valid, p)
}

// positive は 0 より大きい値だけを昇順に並べたコピーを返す（入力は変更しない）。
func positive(samples []int64) []int64 {
	out := make([]int64, 0, len(samples))
	for _, s := range samples {
		if s > 0 {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// percentileSorted は昇順に並んだ空でない sorted の nearest-rank パーセンタイル。
// 順位 = ceil(p/100 × n)（1 始まり）。
func percentileSorted(sorted []int64, p float64) int64 {
	n := len(sorted)
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[n-1]
	}
	// p/100*n の誤差で順位が 1 つずれないよう微小量を引いてから切り上げる。
	rank := int(math.Ceil(p/100*float64(n) - 1e-9))
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return sorted[rank-1]
}
