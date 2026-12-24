package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/worktree"
)

// TestCaptureDoesNotFollowSymlinkedParent は、追跡済みのディレクトリがエージェントによって
// Worktree の外へのシンボリックリンクに置き換えられても、リンク先（外部）のファイルを
// 取り込まないことを確かめる（git も "lib/a.txt" を削除として扱う）。
func TestCaptureDoesNotFollowSymlinkedParent(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "lib/a.txt", "v1\n")
	writeFile(t, repo, "keep.txt", "k\n")
	commitAll(t, repo, "init")

	outside := filepath.Join(filepath.Dir(repo), "outside")
	writeFile(t, outside, "a.txt", "SECRET OUTSIDE THE WORKTREE\n")
	if err := os.RemoveAll(filepath.Join(repo, "lib")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "lib")); err != nil {
		t.Fatal(err)
	}

	s := newStore(t)
	m, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := m.Entries["lib/a.txt"]; ok {
		t.Fatalf("captured a file through a symlinked parent: %+v (content %q)", e, readObject(t, s, e.Hash))
	}
	// lib 自体は未追跡のシンボリックリンクとして記録される（実体化の可否は sandbox が判断する）。
	if e := m.Entries["lib"]; e.Mode != ModeSymlink || e.LinkTarget != outside {
		t.Fatalf("lib = %+v", e)
	}
	for p, e := range m.Entries {
		if !e.Mode.IsSymlink() && strings.Contains(readObject(t, s, e.Hash), "SECRET") {
			t.Fatalf("%s: outside content leaked into the snapshot", p)
		}
	}
	if _, ok := m.Entries["keep.txt"]; !ok {
		t.Fatal("keep.txt missing")
	}
}

// TestCloneOrCopyDirectorySourceLeavesNothing は、複製元がディレクトリに置き換わっていた場合に
// clonefile が作った複製（中身のあるディレクトリ）を残さないことを確かめる。
func TestCloneOrCopyDirectorySourceLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "srcdir")
	writeFile(t, src, "nested/file.txt", "x")
	dst := filepath.Join(dir, "dst")
	if _, err := CloneOrCopy(src, dst); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("directory source: %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("clone of a directory left behind: %v", err)
	}
}

// treeDigestWithDirs は treeDigest に加えてディレクトリの mtime も含める
// （ロックファイルを作って消しただけでも親ディレクトリの mtime が変わるので検出できる）。
func treeDigestWithDirs(t *testing.T, root string) map[string]string {
	t.Helper()
	out := treeDigest(t, root)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			fi, err := os.Lstat(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			out[rel] = fmt.Sprintf("%v %d", fi.Mode(), fi.ModTime().UnixNano())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestCaptureReadOnlyWithFsmonitorAndUntrackedCache は、リポジトリの設定で fsmonitor と
// untracked cache が有効でも、Capture が .git（ディレクトリの mtime を含む）と Worktree を
// 一切変えず、fsmonitor デーモンも起動しないことを確かめる。
func TestCaptureReadOnlyWithFsmonitorAndUntrackedCache(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a\n")
	writeFile(t, repo, "dir/b.txt", "b\n")
	commitAll(t, repo, "init")
	wt := filepath.Join(filepath.Dir(repo), "wt")
	testGit(t, repo, "worktree", "add", "-q", "-b", "feature", wt)
	writeFile(t, wt, "a.txt", "changed\n")
	writeFile(t, wt, "dir/untracked.txt", "u\n")
	testGit(t, repo, "config", "core.untrackedCache", "true")
	testGit(t, repo, "update-index", "--untracked-cache")
	// fsmonitor は最後に有効にする（以降、テスト側の git は -c core.fsmonitor=false で動かす）。
	testGit(t, repo, "config", "core.fsmonitor", "true")
	t.Cleanup(func() {
		// 万一デーモンが起動していたら（このテストの git が起動したもの）、git 自身の stop で止める。
		for dir, ipc := range map[string]string{
			repo: filepath.Join(repo, ".git", "fsmonitor--daemon.ipc"),
			wt:   filepath.Join(repo, ".git", "worktrees", "wt", "fsmonitor--daemon.ipc"),
		} {
			if _, err := os.Stat(ipc); err == nil {
				cmd := exec.Command("git", "-C", dir, "fsmonitor--daemon", "stop")
				cmd.Env = append(worktree.CleanEnv(os.Environ()), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
				_ = cmd.Run()
			}
		}
	})

	commonDir := filepath.Join(repo, ".git")
	statusBefore := testGitOptionalLocks(t, wt, "status", "--porcelain=v1", "-uall")
	gitBefore := treeDigestWithDirs(t, commonDir)
	wtBefore := treeDigestWithDirs(t, wt)
	repoBefore := treeDigestWithDirs(t, repo)

	s := newStore(t)
	for i := 0; i < 2; i++ {
		for _, dir := range []string{wt, repo, filepath.Join(wt, "dir")} {
			if _, err := s.Capture(context.Background(), dir, testOptions()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if d := diffDigest(gitBefore, treeDigestWithDirs(t, commonDir)); len(d) > 0 {
		t.Fatalf(".git changed:\n%s", strings.Join(d, "\n"))
	}
	if d := diffDigest(wtBefore, treeDigestWithDirs(t, wt)); len(d) > 0 {
		t.Fatalf("linked worktree changed:\n%s", strings.Join(d, "\n"))
	}
	if d := diffDigest(repoBefore, treeDigestWithDirs(t, repo)); len(d) > 0 {
		t.Fatalf("main worktree changed:\n%s", strings.Join(d, "\n"))
	}
	if after := testGitOptionalLocks(t, wt, "status", "--porcelain=v1", "-uall"); after != statusBefore {
		t.Fatalf("git status changed:\n%s\n---\n%s", statusBefore, after)
	}
}

// TestCaptureRefusesStoreInsideSource は、ストアが依頼元の Worktree や .git の中にある設定では
// 何も書かずに取り込みを拒否することを確かめる。
func TestCaptureRefusesStoreInsideSource(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a\n")
	commitAll(t, repo, "init")
	wt := filepath.Join(filepath.Dir(repo), "wt")
	testGit(t, repo, "worktree", "add", "-q", "-b", "feature", wt)
	before := treeDigestWithDirs(t, filepath.Dir(repo))
	cases := []struct{ root, store string }{
		{repo, filepath.Join(repo, ".devpool", "snapshots")},
		{repo, filepath.Join(repo, ".git", "devpool")},
		{wt, filepath.Join(wt, "snapshots")},
		{wt, filepath.Join(repo, ".git", "devpool")}, // linked worktree の common dir（Worktree の外）
	}
	for _, c := range cases {
		s := &Store{Root: c.store}
		if _, err := s.Capture(context.Background(), c.root, testOptions()); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("store %s for %s: err = %v", c.store, c.root, err)
		}
	}
	if d := diffDigest(before, treeDigestWithDirs(t, filepath.Dir(repo))); len(d) > 0 {
		t.Fatalf("refused capture wrote files:\n%s", strings.Join(d, "\n"))
	}
	if !PathWithin(filepath.Join(repo, "x", "y"), repo) || PathWithin(repo+"2", repo) || PathWithin(filepath.Dir(repo), repo) {
		t.Fatal("PathWithin")
	}
}
