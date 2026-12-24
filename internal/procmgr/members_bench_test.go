package procmgr

import (
	"strconv"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// Exclude OS calls and process churn. Only a handful of the user's processes
// belong to this job. Some of them are in a different process group.
func BenchmarkMembersFrom(b *testing.B) {
	for _, n := range []int{128, 480, 960} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			start := time.Unix(1700000000, 0)
			const root = 1000000
			owner := core.Ownership{PID: root, PGID: root, StartTime: start}
			table := make([]core.ProcInfo, n)
			for i := range table {
				pid := root + i
				table[i] = core.ProcInfo{PID: pid, PPID: 1, PGID: pid, StartTime: start.Add(-time.Hour)}
				if i < 8 {
					table[i].StartTime = start
					if i > 0 {
						table[i].PPID = root + (i-1)/2
					}
				}
			}
			tracker := NewTracker()
			tracker.Add(table[:2])
			b.ReportAllocs()
			for b.Loop() {
				if got := MembersFrom(table, owner, tracker); len(got) != 8 {
					b.Fatalf("got %d members, want 8", len(got))
				}
			}
		})
	}
}
