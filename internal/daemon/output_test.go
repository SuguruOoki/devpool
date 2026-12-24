package daemon

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/redact"
	"github.com/SuguruOoki/devpool/internal/store"
)

func TestFilteredOutput(t *testing.T) {
	c := config.DefaultsFor(8192).Logs
	b := newOutput(c)
	b.write("stdout", []byte("ordinary\nAuthori"))
	b.write("stderr", []byte("test errors\n"))
	b.write("stdout", []byte("zation: Bearer abcde"))
	b.write("stdout", []byte("fghijklmn\n"))
	b.write("stdout", []byte("-----BEGIN "+"PRIVATE KEY-----\nsecret_line_one\nabc\n-----END "+"PRIVATE KEY-----\n"))
	b.write("stdout", []byte("url=https://"+url.UserPassword("test", "user-value").String()+"@example.invalid/a\n"))
	b.write("stdout", []byte("password=plain\n\x1b[31mhidden\n"))
	b.write("stderr", []byte("ok-last"))
	b.finish()
	v := b.snapshot()
	for _, bad := range []string{"abcdef", "abc", "secret_line_one", "user-value", "plain", "hidden", "PRIVATE KEY"} {
		if bytes.Contains(v, []byte(bad)) {
			t.Fatal("unsafe replay", bad)
		}
	}
	for _, expected := range []string{"ok-last", "ordinary", "test errors", redact.Omitted} {
		if !bytes.Contains(v, []byte(expected)) {
			t.Fatal("missing", expected)
		}
	}
	v[0] = '?'
	if b.snapshot()[0] == '?' {
		t.Fatal("aliasing output")
	}
	c.Mode = "off"
	off := newOutput(c)
	off.write("stdout", []byte("skip"))
	off.finish()
	if off.snapshot() != nil {
		t.Fatal("off retained output")
	}
}

func TestBoundedOutputAndAge(t *testing.T) {
	cfg := config.DefaultsFor(8192)
	cfg.Logs.MaxKiB = 1
	cfg.Logs.RetainJobs = 2
	cfg.Logs.RetentionHours = 1
	d := Daemon{cfg: cfg}
	b := newOutput(cfg.Logs)
	b.write("stdout", bytes.Repeat([]byte("x"), 1<<20))
	b.write("stdout", []byte("unsafe fragment\n"))
	if bytes.Contains(b.snapshot(), []byte("fragment")) {
		t.Fatal("tail leaked")
	}
	for range 5000 {
		b.write("stdout", []byte("test output\n"))
	}
	b.write("stdout", []byte("end\n"))
	b.finish()
	if b.out.Len() > 1024 || b.out.Cap() > 4096 || !bytes.HasSuffix(b.snapshot(), []byte("end\n")) {
		t.Fatal(b.out.Len(), b.out.Cap())
	}
	now := time.Now()
	for i := int64(1); i <= 3; i++ {
		d.keepOutput(i, now, b.snapshot())
	}
	if len(d.outputs) != 2 || d.retained(1, "") != nil || d.retained(2, "") == nil {
		t.Fatal("history limit")
	}
	d.trimOutputs(now.Add(time.Hour), cfg.Logs)
	if len(d.outputs) != 0 {
		t.Fatal("retained expired output")
	}
}

func TestFilteredDiskOptInAndCleanup(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d := Daemon{cfg: config.DefaultsFor(8192), paths: paths.Paths{Logs: dir}, store: s}
	if path := d.persistOutput(1, []byte("test\n")); path != "" {
		t.Fatal("wrote output by default")
	}
	d.cfg.Logs.Mode = "redacted"
	d.cfg.Logs.RetainJobs = 1
	now := time.Now()
	for i := int64(1); i <= 2; i++ {
		rec := store.JobRecord{Project: "dummy", Kind: core.KindCustom, EnqueuedAt: now, FinishedAt: now, State: core.StateSucceeded}
		id, err := s.InsertJob(rec)
		if err != nil || id != i {
			t.Fatal(id, err)
		}
		rec.ID = id
		b := newOutput(d.cfg.Logs)
		const dummy = "abcdefgh"
		b.write("stdout", []byte("pass\nACCESS_TOKEN="+dummy+"\n"))
		b.finish()
		rec.LogPath = d.persistOutput(id, b.snapshot())
		if rec.LogPath == "" || s.UpdateJob(rec) != nil {
			t.Fatal("disk output")
		}
		raw, err := os.ReadFile(rec.LogPath)
		if err != nil || bytes.Contains(raw, []byte(dummy)) || !bytes.Contains(raw, []byte("pass")) {
			t.Fatal("bad persisted data")
		}
		st, err := os.Stat(rec.LogPath)
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("permissions")
		}
		ts := now.Add(time.Duration(i-3) * time.Minute)
		if err = os.Chtimes(rec.LogPath, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(dir, "unmanaged")
	if err := os.WriteFile(other, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, d.logPath(3)); err != nil {
		t.Fatal(err)
	}
	if d.persistOutput(3, []byte("new\n")) != "" || d.retained(3, d.logPath(3)) != nil || d.retained(3, other) != nil {
		t.Fatal("unsafe log path")
	}
	for _, name := range []string{"job-1.log", "job-archive", "job-999.filtered.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(outputHeader+"unowned"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if items := d.cleanupOutputs(true, now.Add(time.Hour), 0); len(items) != 2 {
		t.Fatalf("preview included unrelated files: %v", items)
	}
	link := filepath.Join(dir, "extra-link")
	if err := os.Link(d.logPath(2), link); err != nil {
		t.Fatal(err)
	}
	if got := d.cleanupOutputs(true, now.Add(time.Hour), 0); len(got) != 1 || got[0].Path != d.logPath(1) || d.retained(2, d.logPath(2)) != nil {
		t.Fatal("linked log was trusted", got)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	d.expireOutputs(now)
	if _, err := os.Stat(d.logPath(1)); !os.IsNotExist(err) {
		t.Fatal("did not expire old job")
	}
	if !bytes.Contains(d.retained(2, d.logPath(2)), []byte("pass")) {
		t.Fatal("lost recent output")
	}
	if err := os.WriteFile(d.logPath(2), []byte("unmarked"), 0600); err != nil {
		t.Fatal(err)
	}
	if items := d.cleanupOutputs(false, now.Add(time.Hour), 0); len(items) != 0 {
		t.Fatal("removed unmarked file", items)
	}
	if err := os.WriteFile(d.logPath(2), []byte(outputHeader+"clean\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if items := d.cleanupOutputs(false, now.Add(time.Hour), 0); len(items) != 1 || items[0].Path != d.logPath(2) {
		t.Fatal("manual pruning", items)
	}
	if err := os.WriteFile(d.logPath(2), []byte(outputHeader+"second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.expireOutputs(now.Add(24 * time.Hour))
	if _, err := os.Stat(d.logPath(2)); !os.IsNotExist(err) {
		t.Fatal("did not expire last job")
	}
	if raw, err := os.ReadFile(other); err != nil || string(raw) != "untouched" {
		t.Fatal("unrelated file changed")
	}
	if st, err := os.Lstat(d.logPath(3)); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatal("unowned link changed")
	}
	for _, name := range []string{"job-1.log", "job-archive", "job-999.filtered.log"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != outputHeader+"unowned" {
			t.Fatal("changed unrelated file", name)
		}
	}
}
