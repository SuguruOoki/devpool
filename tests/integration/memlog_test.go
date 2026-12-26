package integration

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// メモリの記録は daemon の再起動をまたいで残り、レポートから参照できる。
func TestMemoryLogSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	count := func() int {
		out, code := e.run("", "memory", "samples", "--since", "1h")
		if code != 0 {
			t.Fatalf("%d %s", code, out)
		}
		return strings.Count(out, `"used_mb"`)
	}
	waitFor(t, 20*time.Second, func() bool { return count() == 1 }, "first sample")
	if out, code := e.run("", "run", "--kind", "lint", "--", "echo", "NOT_IN_REPORT"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	e.run("", "down")
	e.run("", "up")
	waitFor(t, 20*time.Second, func() bool { return count() == 2 }, "sample after restart")
	out, code := e.run("", "memory", "report", "--since", "1h", "--json")
	var r struct {
		Schema   string `json:"schema"`
		Coverage struct{ Samples, Jobs int }
		Changes  []any `json:"config_changes"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || code != 0 {
		t.Fatalf("%v %d %s", err, code, out)
	}
	if r.Coverage.Samples != 2 || r.Coverage.Jobs != 1 || len(r.Changes) != 1 || strings.Contains(out, "NOT_IN_REPORT") {
		t.Fatalf("%s", out)
	}
	for _, bad := range [][]string{{"report", "--since", "x"}, {"report", "--since", "1h", "--until", "2h"}, {"samples", "--since", "8d"}} {
		if out, code := e.run("", append([]string{"memory"}, bad...)...); code != 64 {
			t.Fatalf("%v: %d %s", bad, code, out)
		}
	}
}
