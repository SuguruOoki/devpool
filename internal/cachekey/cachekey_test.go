package cachekey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyNoBoundaryCollision(t *testing.T) {
	a := Key(Part{Name: "ab", Value: "c"})
	b := Key(Part{Name: "a", Value: "bc"})
	if a == b {
		t.Fatalf("(ab,c) and (a,bc) collided: %s", a)
	}
	// 部品の境界も曖昧にならない。
	c := Key(Part{Name: "a", Value: "b"}, Part{Name: "c", Value: "d"})
	d := Key(Part{Name: "a", Value: "b2:c1:d"})
	if c == d {
		t.Fatal("multi-part key collided with single crafted part")
	}
	if Key() == Key(Part{}) {
		t.Fatal("empty key collided with one empty part")
	}
}

func TestKeyOrderIndependent(t *testing.T) {
	x := Key(Part{"kind", "lint"}, Part{"snapshot", "abc"}, Part{"node", "22"})
	y := Key(Part{"node", "22"}, Part{"kind", "lint"}, Part{"snapshot", "abc"})
	if x != y {
		t.Fatal("key depends on part order")
	}
	if len(x) != 64 {
		t.Fatalf("unexpected key length %d", len(x))
	}
	if x == Key(Part{"kind", "lint"}, Part{"snapshot", "abd"}, Part{"node", "22"}) {
		t.Fatal("different value produced same key")
	}
	enc := string(Encode(Part{"b", "2"}, Part{"a", "1"}))
	if !strings.Contains(enc, "1:a1:1\n1:b1:2\n") {
		t.Fatalf("unexpected canonical encoding %q", enc)
	}
}

func TestEnvFingerprint(t *testing.T) {
	env := []string{"PATH=/bin", "TOKEN=secret-value", "EMPTY=", "TOKEN=secret-2"}
	fp := EnvFingerprint(env, []string{"TOKEN", "EMPTY", "MISSING"})
	if strings.Contains(fp, "secret") {
		t.Fatal("fingerprint leaks value")
	}
	// 最後の値を使う。
	if fp != EnvFingerprint([]string{"TOKEN=secret-2", "EMPTY="}, []string{"TOKEN", "EMPTY", "MISSING"}) {
		t.Fatal("last duplicate should win")
	}
	// 未設定と空文字は区別する。
	if EnvFingerprint([]string{"EMPTY="}, []string{"EMPTY"}) == EnvFingerprint(nil, []string{"EMPTY"}) {
		t.Fatal("unset and empty must differ")
	}
	// 選ばれていない変数は影響しない。
	if EnvFingerprint([]string{"A=1", "B=2"}, []string{"A"}) != EnvFingerprint([]string{"A=1", "B=3"}, []string{"A"}) {
		t.Fatal("unselected variable changed fingerprint")
	}
}

func TestToolVersionsAndFileHash(t *testing.T) {
	a := ToolVersions(map[string]string{"node": "v22.1.0", "pnpm": "9.0.0"})
	b := ToolVersions(map[string]string{"pnpm": "9.0.0", "node": "v22.1.0"})
	c := ToolVersions(map[string]string{"node": "v22.2.0", "pnpm": "9.0.0"})
	if a != b || a == c {
		t.Fatalf("ToolVersions not canonical: %v %v %v", a, b, c)
	}
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := FileHash(p)
	if err != nil {
		t.Fatal(err)
	}
	if h != BytesHash([]byte("hello")) || h != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("unexpected hash %s", h)
	}
}
