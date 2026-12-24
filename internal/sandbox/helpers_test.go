package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/snapshot"
	"github.com/SuguruOoki/devpool/internal/worktree"
)

// TestMain はテスト対象の git がユーザーの設定（~/.gitconfig、グローバルな ignore）を読まないよう HOME を差し替える。
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "devpool-sandbox-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func testGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=devpool-test", "-c", "user.email=test@example.invalid",
		"-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(worktree.CleanEnv(os.Environ()), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimRight(string(out), "\n")
}

func newRepo(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "init", "-q")
	return dir
}

func writeFile(t testing.TB, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t testing.TB, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func exists(root, rel string) bool {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

func commitAll(t testing.TB, dir, msg string) {
	t.Helper()
	testGit(t, dir, "add", "-A")
	testGit(t, dir, "commit", "-q", "-m", msg)
}

func testOptions() snapshot.Options {
	return snapshot.Options{
		ExcludeUntracked: []string{".env", ".env.*", "*.pem", "*.key"},
		ExcludeAlways:    []string{".git", "node_modules"},
		MaxRetries:       2,
	}
}

type env struct {
	t     *testing.T
	store *snapshot.Store
	sb    *Sandbox
}

func newEnv(t *testing.T) *env {
	t.Helper()
	base := t.TempDir()
	store := &snapshot.Store{Root: filepath.Join(base, "snapshots")}
	sb, err := Open(filepath.Join(base, "sandbox"), "proj")
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, store: store, sb: sb}
}

func (e *env) capture(root string) *snapshot.Manifest {
	e.t.Helper()
	m, err := e.store.Capture(context.Background(), root, testOptions())
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

func (e *env) sync(m *snapshot.Manifest, opt SyncOptions) SyncResult {
	e.t.Helper()
	res, err := e.sb.Sync(context.Background(), e.store, m, opt)
	if err != nil {
		e.t.Fatalf("sync: %v (result %+v)", err, res)
	}
	return res
}

// assertMatchesManifest は src がマニフェストの内容・モードと一致することを確かめる。
func (e *env) assertMatchesManifest(m *snapshot.Manifest) {
	e.t.Helper()
	src := e.sb.SrcDir()
	for p, ent := range m.Entries {
		full := filepath.Join(src, filepath.FromSlash(p))
		fi, err := os.Lstat(full)
		if err != nil {
			if ent.Mode.IsSymlink() {
				continue // 安全でないリンクは実体化しない（個別のテストで確認）
			}
			e.t.Errorf("%s missing in sandbox", p)
			continue
		}
		if ent.Mode.IsSymlink() {
			if l, _ := os.Readlink(full); l != ent.LinkTarget {
				e.t.Errorf("%s: link %q want %q", p, l, ent.LinkTarget)
			}
			continue
		}
		h, _, err := snapshot.HashFile(full)
		if err != nil || h != ent.Hash {
			e.t.Errorf("%s: content mismatch", p)
		}
		if uint32(fi.Mode().Perm()) != ent.Mode.Perm() {
			e.t.Errorf("%s: perm %v want %o", p, fi.Mode().Perm(), ent.Mode.Perm())
		}
	}
}
