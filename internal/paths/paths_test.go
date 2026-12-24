package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDedicatedHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DEVPOOL_HOME", "")
	if ValidateHome() != nil || Resolve().Bin != filepath.Join(home, ".devpool", "bin") {
		t.Fatal("default home")
	}
	child := filepath.Join(home, "local")
	t.Setenv("DEVPOOL_HOME", child)
	if err := ValidateHome(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "linked")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"relative", "/", "//", home, home + "/", home + "/a/../b", link, os.TempDir()} {
		t.Setenv("DEVPOOL_HOME", bad)
		if ValidateHome() == nil {
			t.Fatal("unsafe home accepted", bad)
		}
	}
	t.Setenv("HOME", "")
	t.Setenv("DEVPOOL_HOME", "")
	if ValidateHome() == nil {
		t.Fatal("accepted empty HOME")
	}
}
