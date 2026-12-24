package snapshot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCaptureWorkingState(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a1\n")
	writeFile(t, repo, "b.txt", "b1\n")
	writeFile(t, repo, ".gitignore", "*.log\nbuild/\n")
	writeFile(t, repo, ".env.example", "KEY=\n")
	writeFile(t, repo, "src/keep.ts", "export {}\n")
	commitAll(t, repo, "init")

	writeFile(t, repo, "a.txt", "a2-unstaged\n")    // unstaged
	writeFile(t, repo, "b.txt", "b2-staged\n")      // staged
	testGit(t, repo, "add", "b.txt")                //
	writeFile(t, repo, "b.txt", "b3-after-stage\n") // staged + さらに unstaged
	writeFile(t, repo, "c.txt", "untracked\n")      // 未追跡
	writeFile(t, repo, "debug.log", "ignored\n")    // 無視
	writeFile(t, repo, "build/out.js", "ignored\n") // 無視
	writeFile(t, repo, ".env", "SECRET=1\n")        // 未追跡の秘密
	writeFile(t, repo, ".env.local", "SECRET=2\n")  // 未追跡の秘密
	writeFile(t, repo, "certs/server.pem", "PEM\n") // 未追跡の秘密
	writeFile(t, repo, "node_modules/x/index.js", "nm\n")
	writeFile(t, repo, "dir with space/ファイル\t名.txt", "special\n")
	writeFile(t, repo, "new\nline.txt", "newline\n")

	s := newStore(t)
	m, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"a.txt":                      "a2-unstaged\n",
		"b.txt":                      "b3-after-stage\n",
		"c.txt":                      "untracked\n",
		".gitignore":                 "*.log\nbuild/\n",
		".env.example":               "KEY=\n",
		"src/keep.ts":                "export {}\n",
		"dir with space/ファイル\t名.txt": "special\n",
		"new\nline.txt":              "newline\n",
	}
	for p, content := range want {
		e, ok := m.Entries[p]
		if !ok {
			t.Errorf("missing %q", p)
			continue
		}
		if got := readObject(t, s, e.Hash); got != content {
			t.Errorf("%q: object content %q, want %q", p, got, content)
		}
		if e.Mode != ModeRegular || e.Size != int64(len(content)) {
			t.Errorf("%q: entry %+v", p, e)
		}
	}
	for _, p := range []string{"debug.log", "build/out.js", ".env", ".env.local", "certs/server.pem", "node_modules/x/index.js"} {
		if _, ok := m.Entries[p]; ok {
			t.Errorf("%q must be excluded", p)
		}
	}
	if len(m.Entries) != len(want) {
		t.Errorf("entries = %v", m.Paths())
	}
	// node_modules は gitignore されていないので ls-files に出るが ExcludeAlways で除外される。
	if !contains(m.Excluded, "node_modules/x/index.js") || !contains(m.Excluded, ".env") {
		t.Errorf("Excluded = %v", m.Excluded)
	}
	// オブジェクトは読み取り専用。
	fi, err := os.Stat(s.ObjectPath(m.Entries["a.txt"].Hash))
	if err != nil || fi.Mode().Perm() != 0o444 {
		t.Errorf("object perm %v %v", fi.Mode(), err)
	}
	// マニフェストを読み直せる。
	l, err := s.Load(m.ID)
	if err != nil || l.ID != m.ID || len(l.Entries) != len(m.Entries) || l.Root != m.Root {
		t.Fatalf("Load: %v %+v", err, l)
	}
	if _, err := s.Load(strings.Repeat("0", 64)); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load missing: %v", err)
	}
	if _, err := s.Load("../x"); err == nil {
		t.Error("Load accepted invalid id")
	}
}

func TestTrackedSecretIncludedButProjectExcludeWins(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, ".env", "TRACKED=1\n") // 追跡済みの .env（コミットの一部）
	writeFile(t, repo, "fixtures/big.bin", "x")
	commitAll(t, repo, "init")
	s := newStore(t)
	opt := testOptions()
	m, err := s.Capture(context.Background(), repo, opt)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Entries[".env"]; !ok {
		t.Error("tracked .env must be included")
	}
	opt.Exclude = []string{"fixtures/**"}
	m2, err := s.Capture(context.Background(), repo, opt)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m2.Entries["fixtures/big.bin"]; ok {
		t.Error("project Exclude must apply to tracked files")
	}
}

func TestCaptureDeleteRenameMode(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "del.txt", "to be deleted\n")
	writeFile(t, repo, "old.txt", "renamed content\n")
	writeFile(t, repo, "mv-old.txt", "moved without git\n")
	writeFile(t, repo, "staged-del.txt", "x\n")
	writeFile(t, repo, "run.sh", "#!/bin/sh\necho hi\n")
	commitAll(t, repo, "init")
	s := newStore(t)
	before, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}

	os.Remove(filepath.Join(repo, "del.txt"))      // 未 stage の削除
	testGit(t, repo, "rm", "-q", "staged-del.txt") // stage 済みの削除
	testGit(t, repo, "mv", "old.txt", "new.txt")   // stage 済みの名前の変更
	os.Rename(filepath.Join(repo, "mv-old.txt"), filepath.Join(repo, "mv-new.txt"))
	os.Chmod(filepath.Join(repo, "run.sh"), 0o755)

	after, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"del.txt", "staged-del.txt", "old.txt", "mv-old.txt"} {
		if _, ok := after.Entries[p]; ok {
			t.Errorf("%s should be absent", p)
		}
	}
	for _, p := range []string{"new.txt", "mv-new.txt"} {
		if _, ok := after.Entries[p]; !ok {
			t.Errorf("%s should be present", p)
		}
	}
	if after.Entries["run.sh"].Mode != ModeExecutable || before.Entries["run.sh"].Mode != ModeRegular {
		t.Errorf("mode: before %v after %v", before.Entries["run.sh"].Mode, after.Entries["run.sh"].Mode)
	}
	c := Diff(before, after)
	if !equal(c.Deleted, []string{"del.txt", "mv-old.txt", "old.txt", "staged-del.txt"}) {
		t.Errorf("Deleted = %v", c.Deleted)
	}
	if !equal(c.Added, []string{"mv-new.txt", "new.txt"}) {
		t.Errorf("Added = %v", c.Added)
	}
	if !equal(c.ModeChanged, []string{"run.sh"}) || len(c.Modified) != 0 {
		t.Errorf("ModeChanged = %v Modified = %v", c.ModeChanged, c.Modified)
	}
	renames := map[string]string{}
	for _, r := range c.Renamed {
		renames[r.From] = r.To
	}
	if renames["old.txt"] != "new.txt" || renames["mv-old.txt"] != "mv-new.txt" {
		t.Errorf("Renamed = %v", c.Renamed)
	}
	if before.ID == after.ID {
		t.Error("ID must change")
	}
}

func TestCaptureSymlinksAndSubmodule(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "lib/real.ts", "export const x = 1\n")
	commitAll(t, repo, "init")
	os.Symlink("lib/real.ts", filepath.Join(repo, "inside.ts"))
	os.Symlink("/etc/hosts", filepath.Join(repo, "abs-link"))
	os.Symlink("../../outside", filepath.Join(repo, "lib/escape"))
	head := testGit(t, repo, "rev-parse", "HEAD")
	// サブモジュール（gitlink）を index に直接登録する。
	testGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendor/sub")

	s := newStore(t)
	m, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if e := m.Entries["inside.ts"]; e.Mode != ModeSymlink || e.LinkTarget != "lib/real.ts" || e.Hash != HashString("lib/real.ts") {
		t.Errorf("inside.ts = %+v", e)
	}
	// スナップショットには参照先の文字列として記録する（実体化の可否は sandbox が判断する）。
	if e := m.Entries["abs-link"]; e.LinkTarget != "/etc/hosts" {
		t.Errorf("abs-link = %+v", e)
	}
	if e := m.Entries["lib/escape"]; e.LinkTarget != "../../outside" {
		t.Errorf("lib/escape = %+v", e)
	}
	if _, ok := m.Entries["vendor/sub"]; ok || !contains(m.Skipped, "vendor/sub") {
		t.Errorf("submodule must be skipped: skipped=%v", m.Skipped)
	}
	if len(m.Warnings) == 0 || !strings.Contains(strings.Join(m.Warnings, "\n"), "submodule") {
		t.Errorf("warnings = %v", m.Warnings)
	}
}

func TestIDDependsOnlyOnContent(t *testing.T) {
	r1 := newRepo(t)
	r2 := newRepo(t)
	for _, r := range []string{r1, r2} {
		writeFile(t, r, "a.txt", "same\n")
		writeFile(t, r, "d/b.txt", "same b\n")
	}
	commitAll(t, r1, "one")
	time.Sleep(10 * time.Millisecond)
	commitAll(t, r2, "two (different commit)")
	s := newStore(t)
	m1, err := s.Capture(context.Background(), r1, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	m2, err := s.Capture(context.Background(), r2, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if m1.ID != m2.ID {
		t.Fatalf("identical content produced different IDs: %s %s", m1.ID, m2.ID)
	}
	if m1.Head == m2.Head {
		t.Fatal("test setup: heads should differ")
	}
	writeFile(t, r2, "a.txt", "different\n")
	m3, err := s.Capture(context.Background(), r2, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if m3.ID == m1.ID {
		t.Fatal("different content produced the same ID")
	}
}

func TestSourceEditAfterCaptureDoesNotChangeSnapshot(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "original\n")
	commitAll(t, repo, "init")
	s := newStore(t)
	m, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	// 同じ inode のまま書き換える（エディタの上書き保存）。
	f, err := os.OpenFile(filepath.Join(repo, "a.txt"), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("edited!!\n")
	f.Close()
	l, err := s.Load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := readObject(t, s, l.Entries["a.txt"].Hash); got != "original\n" {
		t.Fatalf("stored snapshot changed: %q", got)
	}
	// オブジェクトはソースと別の inode。
	si, _ := os.Stat(filepath.Join(repo, "a.txt"))
	oi, _ := os.Stat(s.ObjectPath(l.Entries["a.txt"].Hash))
	if os.SameFile(si, oi) {
		t.Fatal("object shares inode with source")
	}
}

func TestCaptureDoesNotWriteToGitDir(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a\n")
	writeFile(t, repo, "b.txt", "b\n")
	commitAll(t, repo, "init")
	wt := filepath.Join(filepath.Dir(repo), "wt")
	testGit(t, repo, "worktree", "add", "-q", "-b", "feature", wt)
	writeFile(t, wt, "a.txt", "changed in worktree\n")
	writeFile(t, wt, "untracked.txt", "u\n")
	os.Remove(filepath.Join(wt, "b.txt"))

	// git status 自体が index を書き換えないよう、GIT_OPTIONAL_LOCKS=0（testGit が付ける）で比較する。
	status := func(dir string) string {
		t.Helper()
		return testGitOptionalLocks(t, dir, "status", "--porcelain=v1", "-uall")
	}
	commonDir := filepath.Join(repo, ".git")
	statusBefore := status(wt)
	gitDirBefore := treeDigest(t, commonDir) // .git/worktrees/wt も含む
	wtGitFileBefore := treeDigest(t, filepath.Join(wt, ".git"))
	wtBefore := treeDigest(t, wt)

	s := newStore(t)
	for i := 0; i < 2; i++ { // 2 回目は stat キャッシュ経由
		if _, err := s.Capture(context.Background(), wt, testOptions()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Capture(context.Background(), repo, testOptions()); err != nil {
			t.Fatal(err)
		}
	}

	if d := diffDigest(gitDirBefore, treeDigest(t, commonDir)); len(d) > 0 {
		t.Fatalf(".git changed:\n%s", strings.Join(d, "\n"))
	}
	if d := diffDigest(wtGitFileBefore, treeDigest(t, filepath.Join(wt, ".git"))); len(d) > 0 {
		t.Fatalf("worktree .git file changed: %v", d)
	}
	if d := diffDigest(wtBefore, treeDigest(t, wt)); len(d) > 0 {
		t.Fatalf("worktree changed: %v", d)
	}
	if after := status(wt); after != statusBefore {
		t.Fatalf("git status changed:\n%s\n---\n%s", statusBefore, after)
	}
}

// testGitOptionalLocks は fsmonitor を無効にして git を実行する（GIT_OPTIONAL_LOCKS=0 は testGit が付ける）。
func testGitOptionalLocks(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return testGit(t, dir, append([]string{"-c", "core.fsmonitor=false"}, args...)...)
}

func TestStatCacheReuse(t *testing.T) {
	old := racyWindow
	racyWindow = 0
	t.Cleanup(func() { racyWindow = old })
	repo := newRepo(t)
	for i := 0; i < 5; i++ {
		writeFile(t, repo, filepath.Join("d", string(rune('a'+i))+".txt"), strings.Repeat("x", i+1))
	}
	commitAll(t, repo, "init")
	time.Sleep(5 * time.Millisecond)
	s := newStore(t)
	m1, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if m1.HashedFiles != 5 || m1.ReusedFiles != 0 {
		t.Fatalf("first capture hashed=%d reused=%d", m1.HashedFiles, m1.ReusedFiles)
	}
	m2, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if m2.HashedFiles != 0 || m2.ReusedFiles != 5 || m2.ID != m1.ID {
		t.Fatalf("second capture hashed=%d reused=%d", m2.HashedFiles, m2.ReusedFiles)
	}
	// 同じサイズで内容を変えても（mtime・ctime が変わるので）検出する。
	writeFile(t, repo, "d/a.txt", "y")
	m3, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if m3.HashedFiles != 1 || m3.ID == m1.ID || readObject(t, s, m3.Entries["d/a.txt"].Hash) != "y" {
		t.Fatalf("third capture hashed=%d", m3.HashedFiles)
	}
}

func TestCaptureUnstable(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "hot.txt", "v0000000")
	for i := 0; i < 20; i++ {
		writeFile(t, repo, filepath.Join("pad", string(rune('a'+i))+".txt"), "pad")
	}
	commitAll(t, repo, "init")
	s := newStore(t)

	var stop atomic.Bool
	var wg sync.WaitGroup
	versions := sync.Map{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			content := []byte("v" + pad7(i))
			versions.Store(string(content), true)
			_ = os.WriteFile(filepath.Join(repo, "hot.txt"), content, 0o644)
			time.Sleep(200 * time.Microsecond)
		}
	}()
	versions.Store("v0000000", true)
	m, err := s.Capture(context.Background(), repo, Options{MaxRetries: 2, ExcludeAlways: []string{".git"}})
	stop.Store(true)
	wg.Wait()
	switch {
	case errors.Is(err, ErrUnstable):
		// 期待どおり: 再試行しても変わり続けた。
		t.Logf("got expected error: %v", err)
	case err == nil:
		// 偶然安定した瞬間を捉えた場合は、取り込んだ内容が実際に書かれた版のどれかであること。
		got := readObject(t, s, m.Entries["hot.txt"].Hash)
		if _, ok := versions.Load(got); !ok {
			t.Fatalf("captured content %q was never written", got)
		}
		t.Logf("capture succeeded after %d attempts", m.Attempts)
	default:
		t.Fatal(err)
	}
	// 書き込みが止まれば成功する。
	m, err = s.Capture(context.Background(), repo, Options{MaxRetries: 2})
	if err != nil {
		t.Fatal(err)
	}
	disk, _ := os.ReadFile(filepath.Join(repo, "hot.txt"))
	if readObject(t, s, m.Entries["hot.txt"].Hash) != string(disk) {
		t.Fatal("stable capture does not match disk")
	}
}

func pad7(i int) string {
	s := strings.Repeat("0", 7) + itoa(i)
	return s[len(s)-7:]
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestMaxFileBytes(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "small.txt", "ok")
	writeFile(t, repo, "big.bin", strings.Repeat("z", 2048))
	s := newStore(t)
	_, err := s.Capture(context.Background(), repo, Options{MaxFileBytes: 1024})
	if !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "big.bin") {
		t.Fatalf("err = %v", err)
	}
}

func TestGC(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "shared.txt", "shared\n")
	writeFile(t, repo, "v.txt", "version A\n")
	commitAll(t, repo, "init")
	s := newStore(t)
	a, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, repo, "v.txt", "version B\n")
	b, err := s.Capture(context.Background(), repo, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	future := gcNow(time.Now().Add(time.Hour))
	keep := map[string]bool{b.ID: true}

	// 若いものは消さない。
	n, _, err := s.GC(keep, 24*time.Hour)
	if err != nil || n != 0 {
		t.Fatalf("young GC removed %d (%v)", n, err)
	}
	// DryRun は数えるだけ。
	n, freed, err := s.GC(keep, time.Minute, future, DryRun())
	if err != nil || n != 1 || freed < int64(len("version A\n")) {
		t.Fatalf("dry run: n=%d freed=%d err=%v", n, freed, err)
	}
	if _, err := s.Load(a.ID); err != nil {
		t.Fatal("dry run removed manifest")
	}
	n, _, err = s.GC(keep, time.Minute, future)
	if err != nil || n != 1 {
		t.Fatalf("GC: n=%d err=%v", n, err)
	}
	if _, err := s.Load(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("manifest A should be gone: %v", err)
	}
	if s.HasObject(a.Entries["v.txt"].Hash) {
		t.Fatal("object only referenced by A should be gone")
	}
	for p, e := range b.Entries {
		if !s.HasObject(e.Hash) {
			t.Fatalf("object for %s (kept manifest) removed", p)
		}
	}
	// 共有ロック中は GC できない。
	unlock, err := s.ReadLock()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GC(keep, time.Minute, future); !errors.Is(err, ErrBusy) {
		t.Fatalf("GC under read lock: %v", err)
	}
	unlock()
}

func TestMatch(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{".env", ".env", true},
		{".env", "apps/web/.env", true},
		{".env.*", ".env.local", true},
		{".env.*", ".env", false},
		{"*.pem", "certs/a.pem", true},
		{"node_modules", "node_modules/x/index.js", true},
		{"node_modules", "packages/a/node_modules/x.js", true},
		{"node_modules", "src/node_modules_like.ts", false},
		{"dist/**", "dist/a/b.js", true},
		{"dist/**", "dist", true},
		{"dist/**", "packages/a/dist/b.js", false},
		{"packages/*/dist", "packages/a/dist/x.js", true},
		{"**/package.json", "package.json", true},
		{"**/package.json", "packages/a/package.json", true},
		{"**/prisma/**/*.prisma", "apps/api/prisma/schema/user.prisma", true},
		{"**/prisma/**/*.prisma", "prisma/schema.prisma", true},
		{"**/prisma/**/*.prisma", "prisma/schema.sql", false},
		{"patches/**", "patches/foo.patch", true},
		{"/pnpm-lock.yaml", "pnpm-lock.yaml", true},
		{"./mise.toml", "mise.toml", true},
		{"build/", "build/x", true},
		{"[", "a", false},
	}
	for _, c := range cases {
		if got := Match(c.pat, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pat, c.path, got, c.want)
		}
	}
	if LiteralPrefix("node_modules/.cache/**") != "node_modules/.cache" || LiteralPrefix("*.tsbuildinfo") != "" || LiteralPrefix("a/b/c") != "a/b/c" {
		t.Error("LiteralPrefix")
	}
}

func TestDiffTypeChange(t *testing.T) {
	a := &Manifest{Entries: map[string]Entry{
		"x": {Hash: HashString("t"), Mode: ModeSymlink, LinkTarget: "t"},
		"y": {Hash: "h1", Mode: ModeRegular},
	}}
	b := &Manifest{Entries: map[string]Entry{
		"x": {Hash: HashString("t"), Mode: ModeRegular},
		"y": {Hash: "h1", Mode: ModeExecutable},
	}}
	c := Diff(a, b)
	if !equal(c.Modified, []string{"x"}) || !equal(c.ModeChanged, []string{"y"}) {
		t.Fatalf("Diff = %+v", c)
	}
	if all := Diff(nil, b); len(all.Added) != 2 {
		t.Fatalf("Diff(nil) = %+v", all)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
