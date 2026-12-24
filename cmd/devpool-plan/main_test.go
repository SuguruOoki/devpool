package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
)

func TestSnapshot(t *testing.T) {
	b, err := os.ReadFile("../../examples/snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	if rc := run(nil, bytes.NewReader(b), &out, &diag); rc != 0 || diag.Len() != 0 {
		t.Fatal(rc, diag.String())
	}
	var d struct {
		Start   []int64
		Waiting []struct {
			Reason string
			Need   int `json:"need_mib"`
		}
	}
	if json.Unmarshal(out.Bytes(), &d) != nil || len(d.Start) != 1 || d.Start[0] != 1 || len(d.Waiting) != 1 || d.Waiting[0].Reason != "memory_budget" || d.Waiting[0].Need != 1024 {
		t.Fatal(out.String())
	}
	s := string(b)
	bad := []string{"", s + "{}", s + strings.Repeat(" ", maxInput), strings.Repeat("[", 2048),
		strings.Replace(s, `"used_mib": 2048,`, "", 1),
		strings.Replace(s, `"used_mib": 2048`, `"used_mib": null`, 1),
		strings.Replace(s, `"used_mib"`, `"dummy-secret"`, 1),
		strings.Replace(s, `"memory_mib"`, `"MEMORY_MIB": 1, "memory_mib"`, 1),
		strings.Replace(s, `"max_concurrent": 2`, `"conflicts":[["a","b","c"]]`, 1),
		strings.Replace(s, `"max_concurrent": 2`, `"max_queue":1`, 1),
		strings.Replace(s, "3072", "-100", 1),
		strings.Replace(s, "normal", "dummy-secret", 1),
		strings.Replace(s, "2026", "2025", 1)}
	for i, input := range bad {
		out.Reset()
		diag.Reset()
		if rc := run(nil, strings.NewReader(input), &out, &diag); rc != 2 || out.Len() != 0 || strings.Contains(diag.String(), "dummy-secret") {
			t.Fatal(i, rc, out.String(), diag.String())
		}
	}
	for _, tc := range []struct {
		arg  string
		want int
	}{{"--version", 0}, {"--help", 0}, {"--invalid", 2}} {
		if run([]string{tc.arg}, nil, io.Discard, io.Discard) != tc.want {
			t.Fatal(tc.arg)
		}
	}
}

func TestIdentityNeverEchoed(t *testing.T) {
	s := `{"now":"2026-01-01T00:00:00Z","host":{"observed_at":"2026-01-01T00:00:00Z","physical_mib":8000,"used_mib":2000,"pressure":"warning"},"requests":[{"memory_mib":1,"locks":["dummy-secret"],"share":{"worktree":"a","environment":"b","revision":"c","command":"dummy-secret"}}]}`
	var buf bytes.Buffer
	if run(nil, strings.NewReader(s), &buf, &buf) != 0 || strings.Contains(buf.String(), "dummy-secret") || !strings.Contains(buf.String(), `"reason":"pressure"`) {
		t.Fatal(buf.String())
	}
}
