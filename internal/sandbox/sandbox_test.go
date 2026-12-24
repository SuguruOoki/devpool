package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/snapshot"
)

func TestSwitchWorktreesNoLeftovers(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "common.txt", "c1\n")
	writeFile(t, repo, "package.json", "{}\n")
	commitAll(t, repo, "c1")
	c1 := testGit(t, repo, "rev-parse", "HEAD")
	writeFile(t, repo, "common.txt", "c2\n")
	writeFile(t, repo, "onlyB.txt", "b\n")
	commitAll(t, repo, "c2")
	wtA := filepath.Join(filepath.Dir(repo), "wtA")
	wtB := filepath.Join(filepath.Dir(repo), "wtB")
	testGit(t, repo, "worktree", "add", "-q", "--detach", wtA, c1)
	testGit(t, repo, "worktree", "add", "-q", "-b", "feat-b", wtB, "HEAD")
	writeFile(t, wtA, "onlyA.txt", "a\n")
	writeFile(t, wtA, "onlyA/deep/x.txt", "x\n")

	e := newEnv(t)
	mA := e.capture(wtA)
	mB := e.capture(wtB)
	if mA.ID == mB.ID || mA.Head == mB.Head {
		t.Fatal("worktrees with different bases must produce different manifests")
	}
	opt := SyncOptions{
		Preserve:      []string{"node_modules", ".turbo", "*.tsbuildinfo"},
		CleanOnSwitch: []string{"dist/**", "*.generated.ts"},
	}
	r := e.sync(mA, opt)
	if r.Added != len(mA.Entries) || r.FullResync {
		t.Fatalf("first sync %+v", r)
	}
	e.assertMatchesManifest(mA)

	src := e.sb.SrcDir()
	// ジョブの出力を模す。
	writeFile(t, src, "node_modules/pkg/index.js", "nm\n")
	writeFile(t, src, "dist/out.js", "built from A\n")
	writeFile(t, src, "src.generated.ts", "gen\n")
	writeFile(t, src, "tsconfig.tsbuildinfo", "{}\n")
	writeFile(t, src, ".turbo/cache.json", "{}\n")
	writeFile(t, src, "notes.tmp", "unknown\n")

	r = e.sync(mB, opt)
	e.assertMatchesManifest(mB)
	for _, p := range []string{"onlyA.txt", "onlyA", "dist", "src.generated.ts", "notes.tmp"} {
		if exists(src, p) {
			t.Errorf("%s should be gone after switching to B", p)
		}
	}
	for _, p := range []string{"node_modules/pkg/index.js", "tsconfig.tsbuildinfo", ".turbo/cache.json"} {
		if !exists(src, p) {
			t.Errorf("%s should be kept", p)
		}
	}
	if readFile(t, src, "common.txt") != "c2\n" || readFile(t, src, "onlyB.txt") != "b\n" {
		t.Error("B content not materialized")
	}
	if !r.WorktreeChanged || !r.ManifestChanged || r.Deleted != 2 || r.Updated != 1 || r.Added != 1 || r.StaleRemoved != 3 {
		t.Errorf("switch result %+v", r)
	}
	if r.KeptCount != 0 || len(r.Kept) != 0 {
		t.Errorf("Kept = %v (%d)", r.Kept, r.KeptCount)
	}

	// 同じスナップショットの再同期では生成物を消さない（増分ビルドの出力を活かす）。
	writeFile(t, src, "dist/out.js", "built from B\n")
	r = e.sync(mB, opt)
	if r.Added+r.Updated+r.Deleted+r.Repaired+r.StaleRemoved != 0 || r.ManifestChanged || r.WorktreeChanged {
		t.Errorf("no-op sync %+v", r)
	}
	if !exists(src, "dist/out.js") {
		t.Error("dist removed on same-snapshot sync")
	}

	// cold で A に戻す: node_modules 以外のマニフェスト外はすべて消える。
	writeFile(t, src, "node_modules/.cache/x", "cache\n")
	opt.Cold = true
	opt.ColdCleanup = []string{"node_modules/.cache/**"}
	r = e.sync(mA, opt)
	e.assertMatchesManifest(mA)
	for _, p := range []string{"onlyB.txt", "dist", ".turbo", "tsconfig.tsbuildinfo", "notes.tmp", "node_modules/.cache"} {
		if exists(src, p) {
			t.Errorf("%s should be gone after cold sync", p)
		}
	}
	if !exists(src, "node_modules/pkg/index.js") {
		t.Error("node_modules must survive cold sync")
	}
	st := e.sb.State()
	if st.ManifestID != mA.ID || st.Worktree != mA.Root || !st.LastCold || st.Syncing {
		t.Errorf("state %+v", st)
	}
	sb2, err := Open(e.sb.Dir, "proj")
	if err != nil || sb2.State().ManifestID != mA.ID {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := Open(e.sb.Dir, "another-project"); err == nil {
		t.Fatal("opening a sandbox of another project must fail")
	}
}

func TestSymlinkSafety(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "lib/real.ts", "export const x = 1\n")
	os.Symlink("lib/real.ts", filepath.Join(repo, "inside.ts"))
	os.Symlink("../inside.ts", filepath.Join(repo, "lib/up.ts"))
	os.Symlink("/etc/hosts", filepath.Join(repo, "abs-link"))
	os.Symlink("../outside", filepath.Join(repo, "escape"))
	os.Symlink("lib/../../x", filepath.Join(repo, "mid-dotdot"))
	commitAll(t, repo, "links")

	e := newEnv(t)
	m := e.capture(repo)
	r := e.sync(m, SyncOptions{})
	src := e.sb.SrcDir()
	if l, err := os.Readlink(filepath.Join(src, "inside.ts")); err != nil || l != "lib/real.ts" {
		t.Errorf("inside.ts link = %q %v", l, err)
	}
	if l, err := os.Readlink(filepath.Join(src, "lib/up.ts")); err != nil || l != "../inside.ts" {
		t.Errorf("lib/up.ts link = %q %v", l, err)
	}
	if b, err := os.ReadFile(filepath.Join(src, "lib/up.ts")); err != nil || string(b) != "export const x = 1\n" {
		t.Errorf("reading through links: %q %v", b, err)
	}
	for _, p := range []string{"abs-link", "escape", "mid-dotdot"} {
		if exists(src, p) {
			t.Errorf("%s must not be materialized", p)
		}
		found := false
		for _, s := range r.Skipped {
			found = found || s == p
		}
		if !found {
			t.Errorf("%s not reported as skipped: %v", p, r.Skipped)
		}
	}
	if len(r.Warnings) < 3 {
		t.Errorf("warnings = %v", r.Warnings)
	}
}

func TestSandboxWritesNeverReachSource(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "source\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	m := e.capture(repo)
	e.sync(m, SyncOptions{})
	src := e.sb.SrcDir()
	sbFile := filepath.Join(src, "a.txt")
	objFile := e.store.ObjectPath(m.Entries["a.txt"].Hash)

	if err := os.WriteFile(sbFile, []byte("written by a job\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if readFile(t, repo, "a.txt") != "source\n" {
		t.Fatal("sandbox write changed the source")
	}
	if b, _ := os.ReadFile(objFile); string(b) != "source\n" {
		t.Fatal("sandbox write changed the object store")
	}
	si, _ := os.Stat(sbFile)
	ri, _ := os.Stat(filepath.Join(repo, "a.txt"))
	oi, _ := os.Stat(objFile)
	if os.SameFile(si, ri) || os.SameFile(si, oi) {
		t.Fatal("sandbox file shares an inode")
	}
	for _, fi := range []os.FileInfo{si, oi} {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
			t.Fatalf("unexpected hard link count %d", st.Nlink)
		}
	}
	// 次の同期でマニフェストの内容に戻る。
	r := e.sync(m, SyncOptions{})
	if r.Repaired != 1 || readFile(t, src, "a.txt") != "source\n" {
		t.Fatalf("repair: %+v", r)
	}
}

func TestModeRenameAndTypeTransitions(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "run.sh", "#!/bin/sh\n")
	writeFile(t, repo, "old.txt", "content\n")
	writeFile(t, repo, "x", "file x\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	m1 := e.capture(repo)
	e.sync(m1, SyncOptions{})

	os.Chmod(filepath.Join(repo, "run.sh"), 0o755)
	testGit(t, repo, "mv", "old.txt", "new.txt")
	os.Remove(filepath.Join(repo, "x"))
	writeFile(t, repo, "x/y", "now a dir\n")
	m2 := e.capture(repo)
	r := e.sync(m2, SyncOptions{})
	e.assertMatchesManifest(m2)
	src := e.sb.SrcDir()
	if fi, _ := os.Stat(filepath.Join(src, "run.sh")); fi.Mode().Perm() != 0o755 {
		t.Errorf("run.sh perm %v", fi.Mode().Perm())
	}
	if exists(src, "old.txt") || !exists(src, "new.txt") {
		t.Error("rename not reflected")
	}
	if r.ModeChanged != 1 || r.Deleted != 2 || r.Added != 2 {
		t.Errorf("result %+v", r)
	}
	// ディレクトリ → ファイルに戻す。
	r = e.sync(m1, SyncOptions{})
	e.assertMatchesManifest(m1)
	if fi, err := os.Lstat(filepath.Join(src, "x")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("x should be a file again: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(src, "run.sh")); fi.Mode().Perm() != 0o644 {
		t.Errorf("run.sh perm %v", fi.Mode().Perm())
	}
}

func TestSymlinkedParentIsNotFollowed(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "lib/a.txt", "v1\n")
	writeFile(t, repo, "keep.txt", "k\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	m1 := e.capture(repo)
	e.sync(m1, SyncOptions{})
	src := e.sb.SrcDir()

	outside := t.TempDir()
	writeFile(t, outside, "a.txt", "outside\n")
	hijack := func() {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(src, "lib")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(src, "lib")); err != nil {
			t.Fatal(err)
		}
	}
	// ジョブが lib を外部へのシンボリックリンクに置き換えた後で、新しい内容を同期する。
	hijack()
	writeFile(t, repo, "lib/a.txt", "v2\n")
	m2 := e.capture(repo)
	e.sync(m2, SyncOptions{})
	if readFile(t, outside, "a.txt") != "outside\n" {
		t.Fatal("sync wrote through a symlinked parent")
	}
	if fi, err := os.Lstat(filepath.Join(src, "lib")); err != nil || !fi.IsDir() {
		t.Fatal("lib should be a real directory again")
	}
	if readFile(t, src, "lib/a.txt") != "v2\n" {
		t.Fatal("lib/a.txt not materialized")
	}
	// 削除でも辿らない。
	hijack()
	os.RemoveAll(filepath.Join(repo, "lib"))
	m3 := e.capture(repo)
	e.sync(m3, SyncOptions{Cold: false})
	if readFile(t, outside, "a.txt") != "outside\n" {
		t.Fatal("deletion followed a symlinked parent")
	}
}

func TestInterruptedAndUnknownState(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "aaaa\n")
	writeFile(t, repo, "onlyA.txt", "only in A\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	mA := e.capture(repo)
	e.sync(mA, SyncOptions{})
	src := e.sb.SrcDir()

	// 同期が中断された状態を作る: 印が残り、一時ファイルと書きかけの内容がある。
	st := e.sb.State()
	st.Syncing = true
	st.SyncingTo = mA.ID
	if err := snapshot.WriteJSONAtomic(filepath.Join(e.sb.Dir, stateFileName), st, 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, src, snapshot.TempPrefix+"leftover", "partial")
	writeFile(t, src, "a.txt", "bbbb\n") // 同じサイズの別内容
	r := e.sync(mA, SyncOptions{})
	if !r.FullResync || r.Repaired != 1 {
		t.Fatalf("interrupted resync %+v", r)
	}
	if exists(src, snapshot.TempPrefix+"leftover") || readFile(t, src, "a.txt") != "aaaa\n" {
		t.Fatal("interrupted state not repaired")
	}

	// 前のマニフェストが GC で消えていても、索引から前回のファイルを消せる。
	os.Remove(filepath.Join(e.store.Root, "manifests", mA.ID+".json"))
	os.Remove(filepath.Join(repo, "onlyA.txt"))
	mB := e.capture(repo)
	r = e.sync(mB, SyncOptions{})
	if !r.FullResync || exists(src, "onlyA.txt") || r.Deleted != 1 {
		t.Fatalf("unknown previous manifest: %+v", r)
	}
	e.assertMatchesManifest(mB)
}

func TestBusy(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a\n")
	e := newEnv(t)
	m := e.capture(repo)
	unlock, err := snapshot.FileLock(filepath.Join(e.sb.Dir, lockFileName), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := e.sb.Sync(context.Background(), e.store, m, SyncOptions{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}
}

func TestDepsFingerprint(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, ".gitignore", "node_modules/\n")
	writeFile(t, repo, "package.json", `{"name":"root"}`)
	writeFile(t, repo, "pnpm-lock.yaml", "lockfileVersion: 9\n")
	writeFile(t, repo, "packages/a/package.json", `{"name":"a"}`)
	writeFile(t, repo, "prisma/schema/user.prisma", "model User {}\n")
	writeFile(t, repo, "src/index.ts", "export {}\n")
	writeFile(t, repo, "node_modules/x/package.json", `{"name":"x"}`)
	commitAll(t, repo, "init")
	patterns := []string{"package.json", "**/package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", ".npmrc", "patches/**", ".node-version", "mise.toml", "**/prisma/**/*.prisma"}
	extra := map[string]string{"node": "v22.11.0", "pnpm": "9.12.0"}

	fp := func() (string, []string) {
		t.Helper()
		f, files, err := DepsFingerprint(repo, patterns, extra)
		if err != nil {
			t.Fatal(err)
		}
		return f, files
	}
	fp1, files := fp()
	want := []string{"package.json", "packages/a/package.json", "pnpm-lock.yaml", "prisma/schema/user.prisma"}
	if strings.Join(files, ",") != strings.Join(want, ",") {
		t.Fatalf("files = %v", files)
	}
	writeFile(t, repo, "src/index.ts", "export const changed = 1\n")
	writeFile(t, repo, "node_modules/x/package.json", `{"name":"x","v":2}`)
	if f, _ := fp(); f != fp1 {
		t.Fatal("fingerprint changed on source / node_modules change")
	}
	writeFile(t, repo, "pnpm-lock.yaml", "lockfileVersion: 9\n# changed\n")
	fp2, _ := fp()
	if fp2 == fp1 {
		t.Fatal("fingerprint unchanged after lockfile change")
	}
	writeFile(t, repo, "packages/a/package.json", `{"name":"a","dependencies":{}}`)
	fp3, _ := fp()
	if fp3 == fp2 {
		t.Fatal("fingerprint unchanged after nested package.json change")
	}
	extra["node"] = "v22.12.0"
	if f, _ := fp(); f == fp3 {
		t.Fatal("fingerprint unchanged after node version change")
	}

	// マニフェストからの計算と Sandbox のディスクからの計算が一致する。
	e := newEnv(t)
	m := e.capture(repo)
	e.sync(m, SyncOptions{})
	fromManifest, _ := FingerprintManifest(m, patterns, extra)
	fromDisk, _, err := DepsFingerprint(e.sb.SrcDir(), patterns, extra)
	if err != nil || fromManifest != fromDisk {
		t.Fatalf("manifest fp %s != disk fp %s (%v)", fromManifest, fromDisk, err)
	}
}

type fakeRunner struct {
	calls []string
	dirs  []string
	env   [][]string
	fail  map[string]int
}

func (f *fakeRunner) Run(ctx context.Context, dir string, argv []string, env []string) (int, error) {
	name := strings.Join(argv, " ")
	f.calls = append(f.calls, name)
	f.dirs = append(f.dirs, dir)
	f.env = append(f.env, env)
	if code, ok := f.fail[name]; ok {
		return code, nil
	}
	return 0, nil
}

func TestPrepare(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "package.json", `{"name":"root"}`)
	writeFile(t, repo, "pnpm-lock.yaml", "v1\n")
	writeFile(t, repo, "apps/api/prisma/schema.prisma", "model A {}\n")
	writeFile(t, repo, "src/index.ts", "export {}\n")
	commitAll(t, repo, "init")
	e := newEnv(t)
	steps := []config.PrepareStep{
		{Name: "install", Command: []string{"pnpm", "install", "--frozen-lockfile"}, When: "deps"},
		{Name: "generate", Command: []string{"pnpm", "prisma", "generate"}, Dir: "apps/api", When: "schema", Inputs: []string{"**/prisma/**/*.prisma"}},
		{Name: "check", Command: []string{"true"}, When: "always"},
	}
	opt := SyncOptions{DepsFiles: []string{"package.json", "**/package.json", "pnpm-lock.yaml"}, DepsExtra: map[string]string{"node": "v22"}}
	run := func(fr *fakeRunner) error {
		return e.sb.Prepare(context.Background(), steps, []string{"CI=1"}, fr)
	}

	r := e.sync(e.capture(repo), opt)
	if !r.NeedsPrepare || r.DepsFingerprint == "" {
		t.Fatalf("first sync should need prepare: %+v", r)
	}
	fr := &fakeRunner{}
	if err := run(fr); err != nil {
		t.Fatal(err)
	}
	if strings.Join(fr.calls, "|") != "pnpm install --frozen-lockfile|pnpm prisma generate|true" {
		t.Fatalf("first prepare calls %v", fr.calls)
	}
	if fr.dirs[0] != e.sb.SrcDir() || fr.dirs[1] != filepath.Join(e.sb.SrcDir(), "apps/api") || fr.env[0][0] != "CI=1" {
		t.Fatalf("dirs %v env %v", fr.dirs, fr.env)
	}
	if e.sb.State().DepsFingerprint != r.DepsFingerprint || e.sb.NeedsPrepare(r.DepsFingerprint) {
		t.Fatal("fingerprint not recorded after success")
	}

	// ソースだけの変更: always だけ。
	writeFile(t, repo, "src/index.ts", "export const a = 1\n")
	r = e.sync(e.capture(repo), opt)
	if r.NeedsPrepare {
		t.Fatal("source change must not require deps prepare")
	}
	fr = &fakeRunner{}
	if err := run(fr); err != nil || strings.Join(fr.calls, "|") != "true" {
		t.Fatalf("calls %v err %v", fr.calls, err)
	}

	// スキーマの変更: generate + always。
	writeFile(t, repo, "apps/api/prisma/schema.prisma", "model A { id Int }\n")
	e.sync(e.capture(repo), opt)
	fr = &fakeRunner{}
	if err := run(fr); err != nil || strings.Join(fr.calls, "|") != "pnpm prisma generate|true" {
		t.Fatalf("calls %v err %v", fr.calls, err)
	}

	// lockfile の変更で install が失敗: 指紋は記録されず、次回また実行される。
	before := e.sb.State().DepsFingerprint
	writeFile(t, repo, "pnpm-lock.yaml", "v2\n")
	r = e.sync(e.capture(repo), opt)
	if !r.NeedsPrepare {
		t.Fatal("lockfile change must require prepare")
	}
	fr = &fakeRunner{fail: map[string]int{"pnpm install --frozen-lockfile": 1}}
	err := run(fr)
	if err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Fatalf("expected failure, got %v", err)
	}
	if len(fr.calls) != 1 {
		t.Fatalf("steps after failure must not run: %v", fr.calls)
	}
	if e.sb.State().DepsFingerprint != before || !e.sb.NeedsPrepare(r.DepsFingerprint) {
		t.Fatal("fingerprint recorded despite failure")
	}
	// 再オープンしても（daemon 再起動相当）再実行される。
	sb2, err := Open(e.sb.Dir, "proj")
	if err != nil {
		t.Fatal(err)
	}
	fr = &fakeRunner{}
	if err := sb2.Prepare(context.Background(), steps, nil, fr); err != nil {
		t.Fatal(err)
	}
	if strings.Join(fr.calls, "|") != "pnpm install --frozen-lockfile|pnpm prisma generate|true" {
		t.Fatalf("retry calls %v", fr.calls)
	}
	if sb2.State().DepsFingerprint != r.DepsFingerprint {
		t.Fatal("fingerprint not recorded after retry")
	}
	// 不正な dir は拒否する。
	bad := []config.PrepareStep{{Name: "bad", Command: []string{"x"}, Dir: "../outside", When: "always"}}
	if err := sb2.Prepare(context.Background(), bad, nil, &fakeRunner{}); err == nil {
		t.Fatal("dir outside sandbox must be rejected")
	}
}

// 前回のジョブの生成物（未知の未追跡パス）は、同じスナップショットでも既定では消える。
// 未知のディレクトリの中にある Preserve 対象（node_modules・*.tsbuildinfo）は残す。
// KeepUnknown のときは残して報告する。
func TestUnknownArtifactsRemovedByDefault(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a\n")
	commitAll(t, repo, "c1")
	e := newEnv(t)
	m := e.capture(repo)
	opt := SyncOptions{
		Preserve:      []string{"node_modules", "*.tsbuildinfo"},
		CleanOnSwitch: []string{"dist/**"},
	}
	e.sync(m, opt)
	src := e.sb.SrcDir()
	writeFile(t, src, "out/generated.txt", "STALE\n")
	writeFile(t, src, "out/deep/x.txt", "x\n")
	writeFile(t, src, "pkg/node_modules/dep/index.js", "nm\n")
	writeFile(t, src, "pkg/tsconfig.tsbuildinfo", "{}\n")
	writeFile(t, src, "pkg/junk.log", "junk\n")
	writeFile(t, src, "dist/out.js", "built\n")
	writeFile(t, src, "notes.tmp", "unknown\n")

	r := e.sync(m, opt)
	e.assertMatchesManifest(m)
	for _, p := range []string{"out", "pkg/junk.log", "notes.tmp"} {
		if exists(src, p) {
			t.Errorf("%s should be removed", p)
		}
	}
	for _, p := range []string{"pkg/node_modules/dep/index.js", "pkg/tsconfig.tsbuildinfo", "dist/out.js"} {
		if !exists(src, p) {
			t.Errorf("%s should be kept", p)
		}
	}
	if r.KeptCount != 0 || r.StaleRemoved == 0 {
		t.Errorf("result %+v", r)
	}

	opt.KeepUnknown = true
	writeFile(t, src, "notes.tmp", "unknown\n")
	r = e.sync(m, opt)
	if !exists(src, "notes.tmp") || r.KeptCount != 2 || strings.Join(r.Kept, ",") != "notes.tmp,pkg/" {
		t.Errorf("KeepUnknown: kept=%v (%d) exists=%v", r.Kept, r.KeptCount, exists(src, "notes.tmp"))
	}
}

func TestDirMayHoldKept(t *testing.T) {
	opt := SyncOptions{Preserve: []string{"packages/*/dist"}, CleanOnSwitch: []string{"build/**"}}
	cases := map[string]bool{"packages": true, "packages/a": true, "out": false, "build": true, "build/x": true, "buildx": false}
	for rel, want := range cases {
		if got := dirMayHoldKept(rel, opt); got != want {
			t.Errorf("dirMayHoldKept(%q) = %v, want %v", rel, got, want)
		}
	}
	if !dirMayHoldKept("anything", SyncOptions{Preserve: []string{"*.tsbuildinfo"}}) {
		t.Error("pattern without '/' must allow descent")
	}
}

func TestPrepareRejectsExternalWorkingDirectory(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "package.json", "{}")
	commitAll(t, repo, "init")
	e := newEnv(t)
	e.sync(e.capture(repo), SyncOptions{})
	if err := os.Symlink(repo, filepath.Join(e.sb.SrcDir(), "link")); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	steps := []config.PrepareStep{{Name: "install", Dir: "link", When: "always", Command: []string{"pnpm", "install"}}}
	err := e.sb.Prepare(context.Background(), steps, nil, runner)
	if err == nil || !strings.Contains(err.Error(), "outside sandbox") || len(runner.calls) > 0 {
		t.Fatalf("unexpected calls %v, err %v", runner.calls, err)
	}
}
