package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestJobsAndOwned(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.UnixMilli(time.Now().UnixMilli())
	id, err := s.InsertJob(JobRecord{Project: "p", Kind: core.KindTypecheckFull, Mode: core.ModeInPlace, State: core.StateQueued, EnqueuedAt: now})
	if err != nil || id != 1 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	r, ok, err := s.GetJob(id)
	if err != nil || !ok || r.Kind != core.KindTypecheckFull || !r.EnqueuedAt.Equal(now) {
		t.Fatalf("get %+v %v %v", r, ok, err)
	}
	for i, peak := range []int64{100, 200, 300} {
		_ = i
		r.PeakMB = peak
		r.State = core.StateSucceeded
		nid, _ := s.InsertJob(r)
		r.ID = nid
	}
	samples, err := s.PeakSamples("p", core.KindTypecheckFull, core.ModeInPlace, false, 10)
	if err != nil || len(samples) != 3 {
		t.Fatalf("samples %v %v", samples, err)
	}
	o := core.Ownership{PID: 123, PGID: 123, StartTime: time.UnixMicro(time.Now().UnixMicro()), Token: "t", Role: "job"}
	if err := s.PutOwned("job:1", o); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListOwned()
	if err != nil || len(list) != 1 || !list[0].Owner.StartTime.Equal(o.StartTime) {
		t.Fatalf("owned %+v %v", list, err)
	}
	if err := s.DeleteOwned("job:1"); err != nil {
		t.Fatal(err)
	}
	unfinished, _ := s.UnfinishedJobs()
	if len(unfinished) != 1 {
		t.Fatalf("unfinished %d", len(unfinished))
	}
}

func TestServiceForgetJobBoundary(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for key, role := range map[string]string{"job:1": "job", "job:1:pid:5": "job-child", "job:10": "job", "job:10:pid:7": "job-child", "job:1:pid:9": "other"} {
		if err := s.PutOwned(key, core.Ownership{PID: 99, Role: role, StartTime: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ForgetJobTree(1); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListOwned()
	if err != nil || len(rows) != 3 {
		t.Fatal(err, rows)
	}
	for _, r := range rows {
		if r.Ref == "job:1" || r.Ref == "job:1:pid:5" {
			t.Fatal("child row leaked")
		}
	}
}
