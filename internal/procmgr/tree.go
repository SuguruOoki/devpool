package procmgr

import (
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// ProcessTree は 1 回の観測に限って使う。別の観測まで持ち越すと
// PID の再利用や親の終了を見逃すため、table も変更しない。
type ProcessTree struct {
	table    []core.ProcInfo
	children map[int][]int
}

func NewProcessTree(table []core.ProcInfo) *ProcessTree {
	t := &ProcessTree{table: table, children: make(map[int][]int)}
	for i := range table {
		p := &table[i]
		t.children[p.PPID] = append(t.children[p.PPID], p.PID)
	}
	return t
}

// 起点の PID は今回の一覧で本人確認済みのものだけ。親子関係が循環
// していても各 PID を 1 回だけ辿り、長い親子関係でも再帰しない。
func (t *ProcessTree) descendants(roots ...int) map[int]bool {
	if len(roots) == 0 {
		return nil
	}
	seen := make(map[int]bool)
	for len(roots) > 0 {
		pid := roots[len(roots)-1]
		roots = roots[:len(roots)-1]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		roots = append(roots, t.children[pid]...)
	}
	return seen
}

func (t *ProcessTree) tracked(known map[int]time.Time) map[int]bool {
	var roots []int
	if len(known) > 0 {
		for _, p := range t.table {
			if knownMatch(known, p) {
				roots = append(roots, p.PID)
			}
		}
	}
	return t.descendants(roots...)
}
