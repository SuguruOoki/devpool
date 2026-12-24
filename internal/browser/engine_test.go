package browser

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mkExe(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestResolveExecutablePicksHighestRevision(t *testing.T) {
	pw := t.TempDir()
	home := t.TempDir()
	mkExe(t, filepath.Join(pw, "chromium_headless_shell-1200/chrome-headless-shell-mac-arm64/chrome-headless-shell"))
	mkExe(t, filepath.Join(pw, "chromium_headless_shell-1255/chrome-headless-shell-mac-arm64/chrome-headless-shell"))
	mkExe(t, filepath.Join(pw, "chromium-1200/chrome-mac-arm64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing"))
	opt := ResolveOptions{Home: home, PlaywrightDir: pw}

	p, err := ResolveExecutableWith(EngineHeadlessShell, true, opt)
	if err != nil || !strings.Contains(p, "chromium_headless_shell-1255") {
		t.Fatalf("headless-shell: %q %v", p, err)
	}
	p, err = ResolveExecutableWith(EngineChromium, true, opt)
	if err != nil || !strings.Contains(p, "chromium-1200") {
		t.Fatalf("chromium: %q %v", p, err)
	}
}

func TestResolveExecutableNoSilentFallback(t *testing.T) {
	pw := t.TempDir()
	home := t.TempDir()
	// headless-shell だけがある状態で chromium を要求しても headless-shell に切り替えない
	mkExe(t, filepath.Join(pw, "chromium_headless_shell-1255/chrome-headless-shell-mac-arm64/chrome-headless-shell"))
	_, err := ResolveExecutableWith(EngineChromium, true, ResolveOptions{Home: home, PlaywrightDir: pw})
	if err == nil || !strings.Contains(err.Error(), "chromium") || !strings.Contains(err.Error(), pw) {
		t.Fatalf("expected error naming missing chromium path, got %v", err)
	}
	_, err = ResolveExecutableWith(EngineChromeBeta, true, ResolveOptions{Home: home, PlaywrightDir: pw})
	if err == nil || !strings.Contains(err.Error(), "Google Chrome Beta") {
		t.Fatalf("expected error naming chrome-beta path, got %v", err)
	}
	// 明示指定のパスが無い場合も自動検出に戻らない
	missing := filepath.Join(t.TempDir(), "nope")
	_, err = ResolveExecutableWith(EngineHeadlessShell, true, ResolveOptions{Home: home, PlaywrightDir: pw, Overrides: map[string]string{EngineHeadlessShell: missing}})
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("expected error naming override path, got %v", err)
	}
}

func TestResolveExecutableChromeRequiresOptIn(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "Google Chrome")
	mkExe(t, exe)
	over := map[string]string{EngineChrome: exe}
	if _, err := ResolveExecutable(EngineChrome, true, over); !errors.Is(err, ErrChromeNotAllowed) {
		t.Fatalf("expected ErrChromeNotAllowed, got %v", err)
	}
	p, err := ResolveExecutableWith(EngineChrome, true, ResolveOptions{Overrides: over, AllowChrome: true})
	if err != nil || p != exe {
		t.Fatalf("opt-in chrome: %q %v", p, err)
	}
}

func TestResolveExecutableErrors(t *testing.T) {
	if _, err := ResolveExecutable("firefox", true, nil); err == nil {
		t.Fatal("unknown engine accepted")
	}
	if _, err := ResolveExecutableWith(EngineHeadlessShell, false, ResolveOptions{Home: t.TempDir(), PlaywrightDir: t.TempDir()}); err == nil {
		t.Fatal("headed headless-shell accepted")
	}
	dir := t.TempDir()
	notExec := filepath.Join(dir, "x")
	os.WriteFile(notExec, []byte("x"), 0o600)
	if _, err := ResolveExecutable(EngineChromium, true, map[string]string{EngineChromium: notExec}); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("non-executable accepted: %v", err)
	}
}

func TestBuildArgs(t *testing.T) {
	args, err := BuildArgs(EngineChromium, true, "/tmp/devpool-test/profile-x", nil)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--remote-debugging-pipe", "--user-data-dir=/tmp/devpool-test/profile-x", "--headless=new",
		"--no-first-run", "--disable-extensions", "--use-mock-keychain", "--password-store=basic", "--mute-audio", "--no-service-autorun"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in %v", want, args)
		}
	}
	if args[len(args)-1] != "about:blank" {
		t.Errorf("last arg must be about:blank: %v", args)
	}
	for _, a := range args {
		if bad, _ := ForbiddenFlag(a); bad {
			t.Errorf("forbidden flag present: %s", a)
		}
		if strings.HasPrefix(a, "--remote-debugging-port") {
			t.Errorf("tcp port flag present: %s", a)
		}
	}
	shell, err := BuildArgs(EngineHeadlessShell, true, "/tmp/p/profile-y", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(shell, " "), "--headless") {
		t.Errorf("headless-shell must not get --headless: %v", shell)
	}
	headed, _ := BuildArgs(EngineChromium, false, "/tmp/p/profile-z", nil)
	if strings.Contains(strings.Join(headed, " "), "--headless") {
		t.Errorf("headed must not get --headless: %v", headed)
	}
	for _, bad := range []string{"--no-sandbox", "--single-process", "--disable-web-security", "--disable-site-isolation-trials",
		"--disable-features=Foo,IsolateOrigins", "--disable-features=site-per-process", "--remote-debugging-port=9222",
		"--user-data-dir=/fixture/x/Library/Application Support/Google/Chrome", "--headless=old"} {
		if _, err := BuildArgs(EngineChromium, true, "/tmp/p/profile-a", []string{bad}); err == nil {
			t.Errorf("extra flag %s accepted", bad)
		}
	}
	if _, err := BuildArgs(EngineChromium, true, "/tmp/p/profile-a", []string{"--disable-features=Translate"}); err != nil {
		t.Errorf("harmless flag rejected: %v", err)
	}
}

func TestClassifyArgs(t *testing.T) {
	cases := []struct {
		args     []string
		typ, sub string
	}{
		{[]string{"/x/Google Chrome for Testing", "--remote-debugging-pipe"}, "", ""},
		{[]string{"/x/Helper (Renderer)", "--type=renderer", "--lang=en"}, "renderer", ""},
		{[]string{"/x/Helper (GPU)", "--type=gpu-process"}, "gpu-process", ""},
		{[]string{"/x/Helper", "--type=utility", "--utility-sub-type=network.mojom.NetworkService"}, "utility", "network.mojom.NetworkService"},
		{[]string{"/x/chrome_crashpad_handler", "--monitor-self-annotation=ptype=crashpad-handler"}, "crashpad-handler", ""},
	}
	for _, c := range cases {
		typ, sub := ClassifyArgs(c.args)
		if typ != c.typ || sub != c.sub {
			t.Errorf("ClassifyArgs(%v) = %q,%q want %q,%q", c.args, typ, sub, c.typ, c.sub)
		}
	}
}

func TestBrowserEnvDropsSecrets(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "test-only-token")
	t.Setenv("DATABASE_URL", "postgres://db.example.invalid/sample")
	env := browserEnv([]string{"HOME=/tmp/fakehome", "DEVPOOL_OWNER_TOKEN=forged", "EXTRA=1"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "GITHUB_TOKEN") || strings.Contains(joined, "DATABASE_URL") || strings.Contains(joined, "forged") {
		t.Fatalf("secret leaked into browser env: %v", env)
	}
	if !strings.Contains(joined, "HOME=/tmp/fakehome") || !strings.Contains(joined, "EXTRA=1") {
		t.Fatalf("override missing: %v", env)
	}
}
