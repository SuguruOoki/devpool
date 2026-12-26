package tune

import (
	"reflect"
	"testing"
)

func trials(v ...[3]float64) []Trial {
	var out []Trial
	for _, x := range v {
		out = append(out, Trial{Workers: int(x[0]), Seconds: x[1], PeakMB: int64(x[2]), OK: true})
	}
	return out
}

func TestChoose(t *testing.T) {
	for name, c := range map[string]struct {
		in   []Trial
		want int
	}{
		"並列化が効く":       {trials([3]float64{1, 29.8, 791}, [3]float64{2, 16.3, 966}, [3]float64{4, 9.4, 1229}, [3]float64{5, 8.5, 1481}, [3]float64{10, 6.5, 2564}), 4},
		"メモリの増加に見合わない": {trials([3]float64{1, 4.28, 2031}, [3]float64{2, 3.38, 2723}), 1},
		"ほとんど速くならない":   {trials([3]float64{1, 10, 1000}, [3]float64{4, 9.5, 900}), 1},
		"ごく小さいテスト":     {trials([3]float64{1, 6.4, 2}, [3]float64{2, 3, 2}), 2},
		"基準がない":        {trials([3]float64{2, 5, 900}), 0},
		"実測なし":         {nil, 0},
	} {
		if _, got, why := Choose(c.in); got != c.want || why == "" {
			t.Errorf("%s: %d（%s）", name, got, why)
		}
	}
	// 1 回でも失敗したワーカー数は選ばない
	in := trials([3]float64{1, 30, 800}, [3]float64{2, 16, 900}, [3]float64{4, 9, 1000}, [3]float64{4, 9, 1000})
	in[3].OK = false
	if r, got, _ := Choose(in); got != 2 || r[2].Usable {
		t.Errorf("%d %+v", got, r)
	}
}

func TestCandidatesAndOrder(t *testing.T) {
	if got := Candidates([]Core{{"Super", 5}, {"Performance", 10}}, 11); !reflect.DeepEqual(got, []int{1, 2, 4, 5}) {
		t.Error(got)
	}
	if got := Candidates(nil, 1); !reflect.DeepEqual(got, []int{1}) {
		t.Error(got)
	}
	if got := Order([]int{1, 2, 4}, 2); !reflect.DeepEqual(got, []int{1, 2, 4, 4, 2, 1}) {
		t.Error(got)
	}
}
