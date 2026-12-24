package integration

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/core"
)

func TestOutputRetention(t *testing.T) {
	for _, mode := range []string{"memory", "redacted", "off"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			if mode != "memory" {
				write(t, filepath.Join(e.home, "config", "config.yaml"), testConfig+"\nlogs:\n  mode: \""+mode+"\"\n  max_kib: 1\n  retain_jobs: 1\n  retention_hours: 1\n")
			}
			const canary = "dummy-value-never-persist"
			out, rc := e.runEnv("", []string{"DEVPOOL_SESSION=" + canary}, "run", "--quiet", "--async", "--kind", "custom", "--scope", canary, "--", "/bin/sh", "-c", "echo sample-output; printf 'API_'; printf 'KEY="+canary+"\\n'; exit 6")
			if rc != 0 {
				t.Fatal(rc, out)
			}
			id := strings.TrimSpace(strings.Split(out, "\n")[0])
			if out, rc = e.run("", "result", id, "--wait"); rc != 6 {
				t.Fatal(rc, out)
			}
			out, rc = e.run("", "logs", id)
			if rc != 0 || bytes.Contains([]byte(out), []byte(canary)) || strings.Contains(out, "sample-output") != (mode != "off") {
				t.Fatal("bad replay", rc, mode)
			}
			if out, rc = e.run("", "result", id, "--json"); rc != 6 || strings.Contains(out, canary) {
				t.Fatal("bad result", rc)
			}
			if out, rc = e.run("", "down"); rc != 0 {
				t.Fatal(rc, out)
			}
			files := 0
			err := filepath.WalkDir(e.home, func(path string, d os.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() {
					return err
				}
				if strings.HasPrefix(d.Name(), "job-") && strings.HasSuffix(d.Name(), ".log") {
					files++
				}
				b, err := os.ReadFile(path)
				if bytes.Contains(b, []byte(canary)) {
					t.Error("dummy secret persisted in", d.Name())
				}
				return err
			})
			if err != nil || (mode == "redacted") != (files == 1) || files > 1 {
				t.Fatal("storage", files, err)
			}
			out, rc = e.run("", "logs", id)
			if rc != 0 || strings.Contains(out, canary) || strings.Contains(out, "sample-output") != (mode == "redacted") {
				t.Fatal("restart replay", rc, mode, "output bytes", len(out))
			}
			if _, rc = e.run("", "logs", "99999"); rc != core.ExitUsage {
				t.Fatal("missing log reported an incorrect status", rc)
			}
		})
	}
}
