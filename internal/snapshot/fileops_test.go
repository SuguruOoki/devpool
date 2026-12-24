package snapshot

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCloneOrCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	cloned, err := CloneOrCopy(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("clonefile used: %v", cloned)
	if err := os.WriteFile(dst, []byte("changed in dst"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(src); string(b) != "original" {
		t.Fatalf("writing the clone changed the source: %q", b)
	}
	// シンボリックリンクは辿らずに拒否する。
	link := filepath.Join(dir, "link")
	os.Symlink(src, link)
	if _, err := CloneOrCopy(link, filepath.Join(dir, "dst2")); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("symlink source: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "dst2")); err == nil {
		t.Fatal("dst2 should not remain")
	}
	if err := copyFile(link, filepath.Join(dir, "dst3")); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("copyFile symlink source: %v", err)
	}
	if _, err := CloneOrCopy(filepath.Join(dir, "missing"), filepath.Join(dir, "dst4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}
}
