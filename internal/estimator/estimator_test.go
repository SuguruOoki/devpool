package estimator

import (
	"slices"
	"testing"
)

// seq は 1*step, 2*step, ..., n*step を返す。
func seq(n int, step int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = int64(i+1) * step
	}
	return out
}

func TestEstimate(t *testing.T) {
	tests := []struct {
		name       string
		samples    []int64
		initial    int64
		minSamples int
		factor     float64
		wantMB     int64
		wantBasis  string
	}{
		{
			name:    "実測なしは初期値",
			samples: nil, initial: 6000, minSamples: 5, factor: 1.15,
			wantMB: 6000, wantBasis: "initial",
		},
		{
			name:    "最小件数未満は初期値（実測が小さくても保守的に初期値）",
			samples: []int64{100, 120, 110, 130}, initial: 6000, minSamples: 5, factor: 1.15,
			wantMB: 6000, wantBasis: "initial",
		},
		{
			name:    "最小件数ちょうどで P95 を使う（n=5 → 5 番目）",
			samples: []int64{1000, 3000, 2000, 5000, 4000}, initial: 6000, minSamples: 5, factor: 1.15,
			wantMB: 5750, wantBasis: "p95(n=5)*1.15",
		},
		{
			name:    "n=20 の P95 は 19 番目（nearest-rank）",
			samples: seq(20, 100), initial: 9999, minSamples: 5, factor: 1.0,
			wantMB: 1900, wantBasis: "p95(n=20)*1",
		},
		{
			name:    "n=100 の P95 は 95 番目に係数を掛けて切り上げ",
			samples: seq(100, 10), initial: 1, minSamples: 10, factor: 1.15,
			wantMB: 1093, wantBasis: "p95(n=100)*1.15", // 950*1.15 = 1092.5 → 1093
		},
		{
			name:    "浮動小数の誤差で余計に切り上げない（2000*1.1=2200）",
			samples: []int64{2000}, initial: 1, minSamples: 1, factor: 1.1,
			wantMB: 2200, wantBasis: "p95(n=1)*1.1",
		},
		{
			name:    "外れ値 1 件は P95 に影響しない（n=21 → 20 番目）",
			samples: append(seq(20, 100), 50000), initial: 1, minSamples: 5, factor: 1.0,
			wantMB: 2000, wantBasis: "p95(n=21)*1",
		},
		{
			name:    "0 以下の実測は無視して件数に数えない",
			samples: []int64{-1, 0, 0, 500, 600}, initial: 3000, minSamples: 3, factor: 1.0,
			wantMB: 3000, wantBasis: "initial",
		},
		{
			name:    "下限（FloorMB）を下回らない",
			samples: []int64{10, 12, 11}, initial: 1, minSamples: 3, factor: 1.15,
			wantMB: FloorMB, wantBasis: "p95(n=3)*1.15",
		},
		{
			name:    "初期値も下限を下回らない",
			samples: nil, initial: 0, minSamples: 3, factor: 1.15,
			wantMB: FloorMB, wantBasis: "initial",
		},
		{
			name:    "係数 0 以下は 1 とみなす",
			samples: []int64{800}, initial: 1, minSamples: 1, factor: 0,
			wantMB: 800, wantBasis: "p95(n=1)*1",
		},
		{
			name:    "minSamples 0 は 1 とみなす（実測 0 件なら初期値）",
			samples: nil, initial: 700, minSamples: 0, factor: 1.15,
			wantMB: 700, wantBasis: "initial",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := slices.Clone(tt.samples)
			mb, basis := Estimate(tt.samples, tt.initial, tt.minSamples, tt.factor)
			if mb != tt.wantMB || basis != tt.wantBasis {
				t.Fatalf("Estimate() = (%d, %q), want (%d, %q)", mb, basis, tt.wantMB, tt.wantBasis)
			}
			if !slices.Equal(before, tt.samples) {
				t.Fatalf("入力の実測を書き換えた: %v → %v", before, tt.samples)
			}
		})
	}
}

func TestPercentile(t *testing.T) {
	tests := []struct {
		samples []int64
		p       float64
		want    int64
	}{
		{nil, 95, 0},
		{[]int64{7}, 95, 7},
		{seq(10, 1), 50, 5},
		{seq(10, 1), 95, 10},
		{seq(10, 1), 90, 9},
		{seq(10, 1), 100, 10},
		{seq(10, 1), 0, 1},
		{[]int64{5, 1, 4, 2, 3}, 40, 2},
	}
	for _, tt := range tests {
		if got := Percentile(tt.samples, tt.p); got != tt.want {
			t.Errorf("Percentile(%v, %v) = %d, want %d", tt.samples, tt.p, got, tt.want)
		}
	}
	if got := P95(seq(20, 1)); got != 19 {
		t.Errorf("P95(1..20) = %d, want 19", got)
	}
}
