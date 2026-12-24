package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/snapshot"
)

// TestInterruptedSyncTargetGCed は、同期が途中で失敗し、その同期先のマニフェストが GC で
// 消えた後でも、途中まで実体化されたファイルが次の同期で残らないことを確かめる。
func TestInterruptedSyncTargetGCed(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	mA := e.capture(repo)
	e.sync(mA, SyncOptions{})
	src := e.sb.SrcDir()

	// T: A に 2 ファイル足したもの。後ろのパスのオブジェクトを消して、途中で失敗させる。
	writeFile(t, repo, "onlyT.txt", "materialized before the failure\n")
	writeFile(t, repo, "z-missing.txt", "object removed\n")
	mT := e.capture(repo)
	if err := os.Remove(e.store.ObjectPath(mT.Entries["z-missing.txt"].Hash)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sb.Sync(context.Background(), e.store, mT, SyncOptions{}); !errors.Is(err, ErrObjectMissing) {
		t.Fatalf("expected ErrObjectMissing, got %v", err)
	}
	if !exists(src, "onlyT.txt") {
		t.Fatal("test setup: onlyT.txt should have been materialized before the failure")
	}
	// T のマニフェストは GC で消えた（daemon は現在のマニフェストだけを keep に入れる）。
	if err := os.Remove(filepath.Join(e.store.Root, "manifests", mT.ID+".json")); err != nil {
		t.Fatal(err)
	}

	r := e.sync(mA, SyncOptions{})
	if !r.FullResync {
		t.Errorf("interrupted state must force a full resync: %+v", r)
	}
	if exists(src, "onlyT.txt") {
		t.Fatalf("file from the interrupted target survived: kept=%v", r.Kept)
	}
	e.assertMatchesManifest(mA)
}

// TestSrcReplacedBySymlink は、ジョブが src 自体を外部へのシンボリックリンクに置き換えても、
// 次の同期がリンク先に書き込まず、src を実ディレクトリに戻すことを確かめる。
func TestSrcReplacedBySymlink(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "v1\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	deps := SyncOptions{DepsFiles: []string{"package.json"}}
	writeFile(t, repo, "package.json", "{}\n")
	commitAll(t, repo, "deps")
	e.sync(e.capture(repo), deps)
	if err := e.sb.Prepare(context.Background(), nil, nil, RunnerFunc(func(context.Context, string, []string, []string) (int, error) { return 0, nil })); err != nil {
		t.Fatal(err)
	}
	src := e.sb.SrcDir()

	outside := t.TempDir() // 元の Worktree などを想定
	writeFile(t, outside, "a.txt", "outside\n")
	writeFile(t, outside, "precious.txt", "do not delete\n")
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, src); err != nil {
		t.Fatal(err)
	}

	writeFile(t, repo, "a.txt", "v2\n")
	m2 := e.capture(repo)
	deps.Cold = true
	r := e.sync(m2, deps)
	if readFile(t, outside, "a.txt") != "outside\n" || readFile(t, outside, "precious.txt") != "do not delete\n" {
		t.Fatal("sync wrote through a symlinked src")
	}
	if fi, err := os.Lstat(src); err != nil || !fi.IsDir() {
		t.Fatalf("src must be a real directory again: %v", err)
	}
	if !r.FullResync {
		t.Errorf("replaced src must force a full resync: %+v", r)
	}
	// 依存関係の指紋は変わっていないが、src ごと失われたので準備をやり直す必要がある。
	if !r.NeedsPrepare {
		t.Errorf("replaced src must require prepare again: %+v", r)
	}
	e.assertMatchesManifest(m2)
}

// caseInsensitiveFS は dir のファイルシステムが大文字・小文字を区別しないか。
func caseInsensitiveFS(t *testing.T, dir string) bool {
	t.Helper()
	p := filepath.Join(dir, "casecheck")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(p)
	_, err := os.Lstat(filepath.Join(dir, "CASECHECK"))
	return err == nil
}

// TestColdSyncCaseOnlyDirRename は、大文字・小文字を区別しないファイルシステム（macOS の既定）で、
// ディレクトリ名の大文字・小文字だけが変わったスナップショットへ cold 同期しても、
// マニフェストのファイルを消さないことを確かめる。
func TestColdSyncCaseOnlyDirRename(t *testing.T) {
	e := newEnv(t)
	if !caseInsensitiveFS(t, e.sb.Dir) {
		t.Skip("filesystem is case-sensitive")
	}
	repoA := newRepo(t)
	writeFile(t, repoA, "Components/Button.tsx", "export const A = 1\n")
	commitAll(t, repoA, "A")
	repoB := newRepo(t)
	writeFile(t, repoB, "components/Button.tsx", "export const B = 2\n")
	commitAll(t, repoB, "B")
	mA := e.capture(repoA)
	mB := e.capture(repoB)

	e.sync(mA, SyncOptions{})
	src := e.sb.SrcDir()
	// ジョブの出力がディレクトリに残っている（空にならないので削除後もディレクトリが残る）。
	writeFile(t, src, "Components/__snapshots__/Button.snap", "junk\n")

	r := e.sync(mB, SyncOptions{Cold: true})
	e.assertMatchesManifest(mB)
	if exists(src, "Components/__snapshots__/Button.snap") {
		t.Errorf("cold sync must remove job outputs: %+v", r)
	}
}

// TestSrcDeletedWhileClosed は、daemon の停止中に src が消された場合でも、再度開いた後の
// 同期で全件を実体化し、依存関係の準備をやり直す（node_modules が失われている）ことを確かめる。
func TestSrcDeletedWhileClosed(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "package.json", "{}\n")
	writeFile(t, repo, "a.txt", "a\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	deps := SyncOptions{DepsFiles: []string{"package.json"}}
	m := e.capture(repo)
	if r := e.sync(m, deps); r.FullResync || len(r.Warnings) != 0 {
		t.Fatalf("first sync of a fresh sandbox: %+v", r)
	}
	if err := e.sb.Prepare(context.Background(), nil, nil, RunnerFunc(func(context.Context, string, []string, []string) (int, error) { return 0, nil })); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(e.sb.SrcDir()); err != nil {
		t.Fatal(err)
	}
	sb2, err := Open(e.sb.Dir, "proj")
	if err != nil {
		t.Fatal(err)
	}
	r, err := sb2.Sync(context.Background(), e.store, m, deps)
	if err != nil {
		t.Fatal(err)
	}
	if !r.FullResync || !r.NeedsPrepare || r.Repaired != len(m.Entries) {
		t.Fatalf("sync after src deletion: %+v", r)
	}
	e.sb = sb2
	e.assertMatchesManifest(m)
}

// TestStateConcurrentWithSync は、同期中に別の goroutine から State を読んでもデータ競合に
// ならないことを確かめる（daemon の GC は使用中の Sandbox の State を読む）。-race で意味を持つ。
func TestStateConcurrentWithSync(t *testing.T) {
	repo := newRepo(t)
	for i := 0; i < 20; i++ {
		writeFile(t, repo, filepath.Join("d", string(rune('a'+i))+".txt"), "x")
	}
	commitAll(t, repo, "init")
	e := newEnv(t)
	m1 := e.capture(repo)
	writeFile(t, repo, "d/a.txt", "changed")
	m2 := e.capture(repo)

	stop := make(chan struct{})
	stopOnce := func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}
	t.Cleanup(stopOnce) // 同期が失敗して t.Fatal した場合も読み手を止める
	reads := make(chan int, 1)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				reads <- n
				return
			default:
			}
			st := e.sb.State()
			_ = st.ManifestID + st.Worktree
			n++
			time.Sleep(50 * time.Microsecond)
		}
	}()
	e.sync(m1, SyncOptions{})
	e.sync(m2, SyncOptions{})
	stopOnce()
	if n := <-reads; n == 0 {
		t.Fatal("no concurrent reads")
	}
	if st := e.sb.State(); st.ManifestID != m2.ID || st.Syncing {
		t.Fatalf("state after sync %+v", st)
	}
}

// TestSyncRefusesSandboxInsideWorktree は、Sandbox が取り込み元の Worktree の中にある設定では
// 同期を拒否することを確かめる。
func TestSyncRefusesSandboxInsideWorktree(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a\n")
	commitAll(t, repo, "init")
	store := &snapshot.Store{Root: filepath.Join(t.TempDir(), "snapshots")}
	m, err := store.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	sb, err := Open(filepath.Join(repo, ".sandbox"), "proj")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Sync(context.Background(), store, m, SyncOptions{}); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("err = %v", err)
	}
	if exists(repo, ".sandbox/src/a.txt") {
		t.Fatal("sync wrote into the worktree")
	}
}
