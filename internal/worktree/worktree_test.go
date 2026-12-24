package worktree

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
)

// TestMain はテスト対象の git がユーザーの設定（~/.gitconfig など）を読まないよう HOME を差し替える。
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "devpool-worktree-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// testGit はテスト用リポジトリの準備に使う git（ユーザー設定を読まない）。
func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=devpool-test", "-c", "user.email=test@example.invalid",
		"-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(CleanEnv(os.Environ()), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "init", "-q")
	return dir
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "add", name)
	testGit(t, dir, "commit", "-q", "-m", "c "+name)
}

func real(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDetectMainAndLinked(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "a")
	testGit(t, repo, "remote", "add", "origin", "https://"+url.UserPassword("sample", "s3cret").String()+"@example.com/org/repo.git")
	head := testGit(t, repo, "rev-parse", "HEAD")

	// 依頼元のエージェントが GIT_DIR などを設定していても無視する。
	t.Setenv("GIT_DIR", "/nonexistent")
	t.Setenv("GIT_WORK_TREE", "/nonexistent")

	sub := filepath.Join(repo, "sub")
	os.MkdirAll(sub, 0o755)
	info, err := Detect(sub)
	if err != nil {
		t.Fatal(err)
	}
	if info.Root != real(t, repo) {
		t.Errorf("Root = %q, want %q", info.Root, real(t, repo))
	}
	if info.CommonDir != filepath.Join(real(t, repo), ".git") || info.GitDir != info.CommonDir {
		t.Errorf("CommonDir=%q GitDir=%q", info.CommonDir, info.GitDir)
	}
	if info.IsLinkedWorktree {
		t.Error("main worktree reported as linked")
	}
	if info.Head != head || info.Branch != "main" || info.Name != "repo" {
		t.Errorf("unexpected info %+v", info)
	}
	if strings.Contains(info.Remote, "s3cret") || !strings.Contains(info.Remote, "example.com/org/repo.git") {
		t.Errorf("Remote = %q (credentials must be stripped)", info.Remote)
	}

	// linked worktree（detached HEAD）。testGit も GIT_* を取り除くので GIT_DIR の影響を受けない。
	wt := filepath.Join(filepath.Dir(repo), "wt1")
	testGit(t, repo, "worktree", "add", "-q", "--detach", wt, "HEAD")
	li, err := Detect(wt)
	if err != nil {
		t.Fatal(err)
	}
	if !li.IsLinkedWorktree || li.CommonDir != info.CommonDir || li.GitDir == li.CommonDir {
		t.Errorf("linked worktree info %+v", li)
	}
	if li.Branch != "" || li.Head != head || li.Name != "wt1" {
		t.Errorf("detached worktree info %+v", li)
	}
}

func TestDetectUnbornAndNotRepo(t *testing.T) {
	repo := newRepo(t)
	info, err := Detect(repo)
	if err != nil {
		t.Fatal(err)
	}
	if info.Head != "" || info.Branch != "main" || info.Remote != "" {
		t.Errorf("unborn info %+v", info)
	}
	if _, err := Detect(t.TempDir()); err == nil {
		t.Error("expected error outside a repository")
	}
}

func TestMatchProject(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "a")
	info, err := Detect(repo)
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir は /var/folders/...（/private/var へのシンボリックリンク）の下にある。
	// 設定にはシンボリックリンクを含む側のパスを書いても一致すること。
	unresolved := filepath.Join(repo, ".git")
	projects := []config.Project{
		{Name: "other", Match: config.ProjectMatch{GitCommonDirs: []string{"/nonexistent/.git"}}},
		{Name: "byremote", Match: config.ProjectMatch{RemotePatterns: []string{"github.com/acme/web"}}},
		{Name: "bydir", Match: config.ProjectMatch{GitCommonDirs: []string{unresolved + "/"}}},
	}
	p, ok := MatchProject(info, projects)
	if !ok || p.Name != "bydir" {
		t.Fatalf("MatchProject = %v %v", p, ok)
	}
	info2 := Info{CommonDir: "/elsewhere/.git", Remote: "git@github.com:acme/web.git"}
	if p, ok := MatchProject(info2, projects); ok {
		t.Fatalf("scp-style remote should not match https-style pattern, got %s", p.Name)
	}
	info2.Remote = "https://github.com/acme/web.git"
	if p, ok := MatchProject(info2, projects); !ok || p.Name != "byremote" {
		t.Fatalf("remote match failed: %v %v", p, ok)
	}
	if _, ok := MatchProject(Info{CommonDir: "/x"}, projects); ok {
		t.Fatal("unexpected match")
	}
}

func TestCleanEnv(t *testing.T) {
	env := CleanEnv([]string{"PATH=/bin", "GIT_DIR=/x", "GIT_INDEX_FILE=/y", "HOME=/h"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "GIT_DIR") || strings.Contains(joined, "GIT_INDEX_FILE") {
		t.Fatalf("GIT_* not removed: %v", env)
	}
	if !strings.Contains(joined, "GIT_OPTIONAL_LOCKS=0") || !strings.Contains(joined, "PATH=/bin") {
		t.Fatalf("unexpected env %v", env)
	}
}

func TestRouteLinkedAndRemote(t *testing.T) {
	repo := newRepo(t)
	commitFile(t, repo, "a.txt", "a")
	testGit(t, repo, "remote", "add", "origin", "https://"+url.UserPassword("sample", "secret").String()+"@example.invalid/org/repo.git")
	linked := filepath.Join(t.TempDir(), "linked")
	testGit(t, repo, "worktree", "add", "-q", "--detach", linked, "HEAD")
	projects := []config.Project{
		{Name: "remote", Match: config.ProjectMatch{RemotePatterns: []string{"example.invalid/org/repo"}}},
		{Name: "local", Match: config.ProjectMatch{GitCommonDirs: []string{filepath.Join(repo, ".git")}}},
	}
	t.Setenv("GIT_DIR", "/nonexistent")
	info, p, err := Route(linked, projects)
	if err != nil || p == nil || p.Name != "local" || !info.IsLinkedWorktree || info.Root != real(t, linked) ||
		info.Remote != "" || info.Head != "" || info.Branch != "" {
		t.Fatalf("path routing: %+v %v %v", info, p, err)
	}
	info, p, err = Route(linked, projects[:1])
	if err != nil || p == nil || p.Name != "remote" || info.Remote != "https://example.invalid/org/repo.git" {
		t.Fatalf("remote fallback: %+v %v %v", info, p, err)
	}
	testGit(t, repo, "remote", "remove", "origin")
	if info, p, err = Route(linked, projects[:1]); err != nil || p != nil || info.Remote != "" {
		t.Fatal("used stale project after removing origin")
	}
	if _, p, err = Route(t.TempDir(), projects); err == nil || p != nil {
		t.Fatal("matched a path outside git")
	}
}
