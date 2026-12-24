package procmgr

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestProcessTreeMembership(t *testing.T) {
	start := time.Unix(1700000000, 0)
	old := start.Add(-time.Hour)
	const root = 1000000
	proc := func(id, parent, group int, at time.Time) core.ProcInfo {
		return core.ProcInfo{PID: id, PPID: parent, PGID: group, StartTime: at}
	}
	// Unordered, different process groups, a disconnected cycle, a reused
	// PID and a tracked child whose original parent has already exited.
	table := []core.ProcInfo{
		proc(root+2, root+1, root+2, start),
		proc(root+1, root, root+1, start),
		proc(root, 1, root, start),
		proc(root+3, 1, root, start),
		proc(root+4, 1, root, old),
		proc(root+5, root+3, root+5, start),
		proc(root+6, 1, root+6, start),
		proc(root+7, root+6, root+7, start),
		proc(root+8, root+6, root+8, old),
		proc(root+9, 1, root+9, start),
		proc(root+10, root+9, root+10, start),
		proc(root+11, root+12, root+11, start),
		proc(root+12, root+11, root+12, start),
		proc(os.Getpid(), root, root, start),
	}
	owner := core.Ownership{PID: root, PGID: root, StartTime: start}
	tracked := NewTracker()
	tracked.Add([]core.ProcInfo{table[6], proc(root+9, 1, root+9, old)})
	tree := NewProcessTree(table)
	check := func(o core.Ownership, tracker *Tracker, want ...int) {
		t.Helper()
		var got []int
		for _, member := range tree.Members(o, tracker) {
			got = append(got, member.PID-root)
		}
		if !slices.Equal(got, want) {
			t.Errorf("got PID offsets %v, want %v", got, want)
		}
	}
	check(owner, tracked, 2, 1, 0, 3, 6, 7)
	check(owner, nil, 2, 1, 0, 3)
	// The same tree can be queried by another job without carrying ownership.
	check(core.Ownership{PID: root + 11, PGID: root + 11, StartTime: start}, nil, 11, 12)
	check(core.Ownership{PID: root + 9, PGID: root + 9, StartTime: start}, nil, 9, 10)
	check(core.Ownership{PID: root, PGID: root + 1, StartTime: start}, tracked, 6, 7)
	check(core.Ownership{PID: root, StartTime: start.Add(-time.Second)}, tracked, 6, 7)
	check(core.Ownership{PID: root}, tracked)
	check(core.Ownership{PID: 1, StartTime: start}, tracked)
	// A later observation no longer contains the leader. Its PGID or a
	// dangling PPID must not grant ownership.
	tree = NewProcessTree(append(slices.Clone(table[:2]), table[3:]...))
	check(owner, tracked, 6, 7)
	check(owner, nil)
}

func TestProcessTreeDeepChain(t *testing.T) {
	start := time.Unix(1700000000, 0)
	const root = 1000000
	table := make([]core.ProcInfo, 10000)
	for i := range table {
		table[i] = core.ProcInfo{PID: root + i, PPID: root + i - 1, PGID: root + i, StartTime: start}
	}
	slices.Reverse(table)
	got := MembersFrom(table, core.Ownership{PID: root, PGID: root, StartTime: start})
	if len(got) != len(table) || got[0].PID != table[0].PID || got[len(got)-1].PID != root {
		t.Fatal("incomplete or reordered process tree")
	}
}
