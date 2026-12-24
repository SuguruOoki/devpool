package daemon

import (
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/store"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

func TestServiceRecoverySkipsReusedPID(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	b, err := sysinfo.GetBasic(child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	// Same user, PID and process group, different creation time.
	o := core.Ownership{Role: "job-child", PID: b.PID, PGID: b.PGID, StartTime: b.StartTime.Add(-time.Hour)}
	if err := s.PutOwned("job:10:pid:999", o); err != nil {
		t.Fatal(err)
	}
	d := Daemon{store: s, logger: log.New(io.Discard, "", 0)}
	d.recover()
	if rows, err := s.ListOwned(); err != nil || len(rows) != 0 {
		t.Fatal("stale ownership", err)
	}
	if agentGone(b) {
		t.Fatal("unrelated PID was stopped")
	}
}

func TestServiceSocketOwnership(t *testing.T) {
	base := "p101\nf7\nn*:5173\nTST=LISTEN\nf8\nn127.0.0.1:65400->127.0.0.1:5173\nTST=ESTABLISHED\n"
	for _, tt := range []struct {
		more   string
		active bool
	}{
		{"", false},
		{"p102\nf10\nn127.0.0.1:9229->127.0.0.1:8040\nTST=ESTABLISHED\n", false},
		{"p102\nf11\nn127.0.0.1:5173->127.0.0.1:8041\nTST=CLOSE_WAIT\n", false},
		{"p102\nf12\nn[::1]:5173->[::1]:8042\nTST=ESTABLISHED\n", true},
		{"p102\nf13\nTST=ESTABLISHED\nn127.0.0.1:5173->127.0.0.1:8043\n", true},
	} {
		if l, a := parseSockets(base+tt.more, 5173, 0); !l || a != tt.active {
			t.Fatal("wrong inbound connection", tt, l, a)
		}
	}
	multi := base + "p103\nf3\nn[::1]:5174->[::1]:8345\nTST=ESTABLISHED\nf4\nn*:5174\nTST=LISTEN\n"
	if l, a := parseSockets(multi, 5173, 5174); !l || !a {
		t.Fatal("second Vite app was ignored")
	}
	if l, a := parseSockets(multi, 5173, 0); !l || a {
		t.Fatal("unrelated port counted as activity")
	}
	if l, a := parseSockets(multi, 5173, 5175); l || a {
		t.Fatal("partial Vite startup reported ready")
	}
	if l, a := parseSockets(multi+"p104\nf1\nn*:5175\nTST=LISTEN\n", 5173, 5175); !l || a {
		t.Fatal("unrelated listener counted as activity")
	}
}
func TestServiceAgentIdentity(t *testing.T) {
	if agentGone(sysinfo.Basic{}) {
		t.Fatal("unknown parent is not proof of death")
	}
	b, err := sysinfo.GetBasic(os.Getpid())
	if err != nil || agentGone(b) {
		t.Fatal("current PID", err)
	}
	b.StartTime = b.StartTime.Add(-time.Second)
	if !agentGone(b) {
		t.Fatal("pid reuse ignored")
	}
	c := exec.Command("/bin/sleep", "20")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill() })
	old, err := sysinfo.GetBasic(c.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = c.Wait()
	if !agentGone(old) {
		t.Fatal("dead agent not recognized")
	}
}

func TestServiceManualWatchTag(t *testing.T) {
	r := &run{}
	r.rec.Kind = core.KindPreview
	r.req.Extra = map[string]string{"watch": "1"}
	if !containsStr(runTags(r), "preview:watch") {
		t.Fatal("missing watch exclusion")
	}
	r.req.Extra = nil
	if containsStr(runTags(r), "preview:watch") {
		t.Fatal("unexpected watch exclusion")
	}
}

func TestServiceAuditReason(t *testing.T) {
	for _, tt := range []struct {
		env                      map[string]string
		managed, older, disabled bool
		code, agent              string
	}{
		{nil, true, true, false, "managed", ""},
		{map[string]string{"CODEX_THREAD_ID": "secret"}, false, true, false, "predates_daemon", "codex"},
		{nil, false, false, true, "disabled", ""},
		{nil, false, false, false, "unknown_env", ""},
		{map[string]string{"DEVPOOL_DISABLE": "true"}, false, false, false, "opted_out", ""},
		{map[string]string{"DEVPOOL_SHIM_DEPTH": "1", "CLAUDECODE": "1"}, false, false, false, "nested", "claude"},
		{map[string]string{"PATH": "local"}, false, false, false, "no_agent_marker", ""},
		{map[string]string{"DEVPOOL_AGENT": "secret"}, false, false, false, "unknown_path", "agent"},
		{map[string]string{"ORCA_AGENT_SESSION_ID": "secret"}, false, false, false, "unknown_path", "orca"},
	} {
		a := ServerAudit{Managed: tt.managed}
		a.classify(tt.env, tt.older, !tt.disabled)
		if a.Code != tt.code || a.Agent != tt.agent || a.Reason == "" {
			t.Fatalf("unexpected classification %+v", a)
		}
	}
}
