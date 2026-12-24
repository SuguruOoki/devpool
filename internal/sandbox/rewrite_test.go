package sandbox

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestRewritePaths(t *testing.T) {
	sb, wt := "/fixture/me/.devpool/share/sandboxes/p/0/src", "/fixture/me/work/p/wt1"
	cases := []struct{ in, want string }{
		{sb + "/apps/web/a.ts(3,5): error TS2322", wt + "/apps/web/a.ts(3,5): error TS2322"},
		{"at " + sb + "/x.ts:1:2 and '" + sb + "/y.ts'", "at " + wt + "/x.ts:1:2 and '" + wt + "/y.ts'"},
		{"file://" + sb + "/z.ts", "file://" + wt + "/z.ts"},
		{"cwd=" + sb, "cwd=" + wt},
		{sb + "2/other.ts", sb + "2/other.ts"},                 // 要素の途中は置き換えない
		{"/private" + sb + "/a.ts", "/private" + sb + "/a.ts"}, // 前に要素が続く場合も置き換えない
		{"no paths here", "no paths here"},
	}
	for _, c := range cases {
		if got := string(RewritePaths([]byte(c.in), sb+"/", wt)); got != c.want {
			t.Errorf("RewritePaths(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
	if got := string(RewritePaths([]byte(sb+"/a"), "relative/src", wt)); got != sb+"/a" {
		t.Errorf("relative sandbox path must not rewrite: %q", got)
	}
}

func TestRewriteWriterChunks(t *testing.T) {
	sb, wt := "/tmp/devpool-test/sb/src", "/work/tree"
	input := "line1 " + sb + "/a.ts:1\nerr in " + sb + "/b.ts\n" + sb + "x/not.ts\npartial " + sb
	want := string(RewritePaths([]byte(input), sb, wt))
	for chunk := 1; chunk <= 7; chunk++ {
		var out bytes.Buffer
		w := NewRewriteWriter(&out, sb, wt)
		for i := 0; i < len(input); i += chunk {
			end := i + chunk
			if end > len(input) {
				end = len(input)
			}
			if n, err := w.Write([]byte(input[i:end])); err != nil || n != end-i {
				t.Fatal(n, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("chunk=%d\n got %q\nwant %q", chunk, out.String(), want)
		}
	}
	if !strings.HasSuffix(want, "partial "+wt) || !strings.Contains(want, sb+"x/not.ts") {
		t.Fatalf("unexpected want %q", want)
	}
}

func TestRewriteWriterLongLine(t *testing.T) {
	sb, wt := "/tmp/devpool-test/sb/src", "/w"
	// 改行の無い長い行の中で、書き出しの切れ目をまたぐ位置にパスを置く。
	for _, off := range []int{0, 1, 5, len(sb) - 1, len(sb), len(sb) + 1} {
		filler := strings.Repeat("x", maxPartialLine-off) + " "
		input := filler + sb + "/a.ts " + strings.Repeat("y", 100) + " " + sb
		var out bytes.Buffer
		w := NewRewriteWriter(&out, sb, wt)
		w.Write([]byte(input[:len(filler)+3]))
		w.Write([]byte(input[len(filler)+3:]))
		w.Close()
		want := string(RewritePaths([]byte(input), sb, wt))
		if out.String() != want {
			t.Fatalf("off=%d: mismatch (got len %d want len %d)", off, out.Len(), len(want))
		}
	}
}

func TestRewriteWriterResolvesSymlinkedSandbox(t *testing.T) {
	// t.TempDir は /var/folders/...（/private/var へのリンク）の下。ツールが実パスを出しても置き換える。
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if real == dir {
		t.Skip("temp dir has no symlink component")
	}
	var out bytes.Buffer
	w := NewRewriteWriter(&out, dir, "/wt")
	w.Write([]byte(real + "/a.ts and " + dir + "/b.ts\n"))
	w.Close()
	if out.String() != "/wt/a.ts and /wt/b.ts\n" {
		t.Fatalf("got %q", out.String())
	}
}
