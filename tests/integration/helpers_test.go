// Package integration は devpool の結合テスト。ダミーの Git リポジトリと Worktree、
// 隔離した DEVPOOL_HOME を使う。
package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var devpoolBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "devpool-it-bin-")
	if err != nil {
		panic(err)
	}
	devpoolBin = filepath.Join(dir, "devpool")
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(file), "..", "..")
	args := []string{"build"}
	if os.Getenv("DEVPOOL_TEST_FIXED_MAC") == "1" {
		overlay := filepath.Join(dir, "fixture.json")
		spec, err := json.Marshal(map[string]any{"Replace": map[string]string{
			filepath.Join(root, "internal/sysinfo/readings_darwin.go"): filepath.Join(root, "tests/integration/testdata/mac.go.txt"),
		}})
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(overlay, spec, 0600); err != nil {
			panic(err)
		}
		args = append(args, "-overlay", overlay)
	}
	cmd := exec.Command("go", append(args, "-o", devpoolBin, "./cmd/devpool")...)
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build failed:", err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// env は 1 つのテストの隔離環境。
type env struct {
	t    *testing.T
	home string // DEVPOOL_HOME
	root string // ダミーのリポジトリ群の置き場
}

// baseEnv はテストで起動するプロセスの環境変数（エージェントのマーカーや devpool のジョブ変数は外す）。
func (e *env) baseEnv(extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "DEVPOOL_"), k == "CLAUDECODE", k == "ORCA_AGENT_SESSION_ID", k == "CODEX_THREAD_ID",
			k == "CLAUDE_CODE_SESSION_ID", strings.HasPrefix(k, "CODEX_SANDBOX"), strings.HasPrefix(k, "GIT_"):
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "DEVPOOL_HOME="+e.home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	return append(out, extra...)
}

const testConfig = `resources:
  physical_memory_gb: auto
  emergency_reserve_gb: 3
  desktop_baseline_gb: 6
  heavy_job_concurrency: 1
  typecheck_concurrency: 1
  build_concurrency: 1
  preview_concurrency: 1
  sql_test_workers: 1
  unit_test_workers: 1
  idle_timeout_seconds: 180
  monitor_interval_seconds: 1
estimates_mb:
  typecheck-full: 200
  typecheck-src: 200
  unit-test: 100
  lint: 100
  build: 200
  custom: 50
  lightweight: 50
  e2e: 100
  browser: 100
  preview: 100
  sql-test: 100
pressure:
  use_kernel_level: false
  available_warn_mb: 1
  available_critical_mb: 0
  swapout_warn_pages_per_sec: 1000000000
  escalate_samples: 2
  recovery_stable_seconds: 1
scheduler:
  detach_grace_seconds: 2
`

func newEnv(t *testing.T) *env {
	t.Helper()
	home, err := os.MkdirTemp("", "devpool-it-home-")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "devpool-it-repos-")
	if err != nil {
		t.Fatal(err)
	}
	// macOS の /var → /private/var を解決しておく（git が返すパスと揃える）
	home, _ = filepath.EvalSymlinks(home)
	root, _ = filepath.EvalSymlinks(root)
	e := &env{t: t, home: home, root: root}
	if out, code := e.run("", "init"); code != 0 {
		t.Fatalf("init: %d %s", code, out)
	}
	// テスト用の設定（メモリ不足を起こさないよう予測値を小さくし、カーネルのプレッシャーは使わない）
	cfgPath := filepath.Join(home, "config", "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.run("", "down")
		// The daemon intentionally drops GORACE from its environment.
		// Catch reports redirected to its own stderr before removing the fixture.
		if b, err := os.ReadFile(filepath.Join(home, "share", "logs", "daemon.log")); err == nil {
			if i := bytes.Index(b, []byte("WARNING: DATA RACE")); i >= 0 {
				t.Errorf("daemon race detected: %.3500s", b[i:])
			}
			if bytes.Contains(b, []byte("NEVER_LOG_THIS_LINE")) {
				t.Error("verification child output appeared in daemon log")
			}
		}
		os.RemoveAll(home)
		os.RemoveAll(root)
	})
	return e
}

// run は devpool を実行して結合出力と終了コードを返す。
func (e *env) run(dir string, args ...string) (string, int) {
	return e.runEnv(dir, nil, args...)
}

func (e *env) runEnv(dir string, extra []string, args ...string) (string, int) {
	e.t.Helper()
	return e.runEnvWithin(2*time.Minute, dir, extra, args...)
}

func (e *env) runEnvWithin(limit time.Duration, dir string, extra []string, args ...string) (string, int) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, devpoolBin, args...)
	if dir == "" {
		dir = e.root
	}
	cmd.Dir = dir
	cmd.Env = e.baseEnv(extra...)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	code := 0
	if err != nil {
		if ctx.Err() != nil {
			e.t.Fatalf("test CLI deadline (%s) exceeded: %v", limit, ctx.Err())
		}
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			e.t.Fatalf("devpool %v: %v", args, err)
		}
	}
	return b.String(), code
}

// start は devpool をバックグラウンドで起動する。
func (e *env) start(dir string, extra []string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	e.t.Helper()
	cmd := exec.Command(devpoolBin, args...)
	cmd.Dir = dir
	cmd.Env = e.baseEnv(extra...)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &syncWriter{b: &b}, &syncWriter{b: &b}
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	return cmd, &b
}

type syncWriter struct{ b *bytes.Buffer }

var bufMu = make(chan struct{}, 1)

func (w *syncWriter) Write(p []byte) (int, error) {
	bufMu <- struct{}{}
	defer func() { <-bufMu }()
	return w.b.Write(p)
}

func readBuf(b *bytes.Buffer) string {
	bufMu <- struct{}{}
	defer func() { <-bufMu }()
	return b.String()
}

func exitCode(cmd *exec.Cmd) int {
	err := cmd.Wait()
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

func (e *env) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = e.baseEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// repo はダミーのリポジトリ（メインのチェックアウトと Worktree 群）。
type repo struct {
	name string
	main string
	wts  []string
}

// newRepo はダミーのリポジトリと n 個の Worktree を作り、プロジェクトとして登録する。
func (e *env) newRepo(name string, nWorktrees int, projectYAML string) repo {
	e.t.Helper()
	main := filepath.Join(e.root, name, "main")
	write(e.t, filepath.Join(main, "a.txt"), "base\n")
	write(e.t, filepath.Join(main, "deps.txt"), "deps-v1\n")
	write(e.t, filepath.Join(main, "src", "code.txt"), "code-v1\n")
	write(e.t, filepath.Join(main, ".gitignore"), "node_modules\n.env\n/out\n")
	e.git(main, "init", "-q", "-b", "main")
	e.git(main, "add", "-A")
	e.git(main, "commit", "-qm", "init")
	r := repo{name: name, main: main}
	for i := 1; i <= nWorktrees; i++ {
		wt := filepath.Join(e.root, name, fmt.Sprintf("wt%d", i))
		e.git(main, "worktree", "add", "-q", "-b", fmt.Sprintf("b%d", i), wt)
		r.wts = append(r.wts, wt)
	}
	yaml := strings.ReplaceAll(projectYAML, "{{NAME}}", name)
	yaml = strings.ReplaceAll(yaml, "{{GITDIR}}", filepath.Join(main, ".git"))
	write(e.t, filepath.Join(e.home, "config", "projects", name+".yaml"), yaml)
	return r
}

// treeHash は .git を含むディレクトリの内容（パス・種別・内容・mode）のハッシュ。変更検出に使う。
func treeHash(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	var paths []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	sort.Strings(paths)
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		fmt.Fprintf(h, "%s %o %d\n", strings.TrimPrefix(p, root), fi.Mode(), fi.ModTime().UnixNano())
		if fi.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// processesMatching は引数に marker を含む自分のプロセスの PID。
func processesMatching(marker string) []int {
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, marker) || strings.Contains(line, "ps -axo") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if pid, err := strconv.Atoi(f[0]); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

type jobView struct {
	ID       int64  `json:"id"`
	State    string `json:"state"`
	ExitCode int    `json:"exit_code"`
	Kind     string `json:"kind"`
	Mode     string `json:"mode"`
	Message  string `json:"message"`
}

func (e *env) history() []jobView {
	out, code := e.run("", "history", "--json", "--limit", "200")
	if code != 0 {
		e.t.Fatalf("history: %s", out)
	}
	var v []jobView
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		e.t.Fatalf("history json: %v\n%s", err, out)
	}
	return v
}

func execCommand(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }
