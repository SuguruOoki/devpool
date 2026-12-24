package browser

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/SuguruOoki/devpool/internal/config"
)

// エンジン名。
const (
	EngineChromium      = "chromium"       // Playwright の Chrome for Testing
	EngineHeadlessShell = "headless-shell" // Playwright の chrome-headless-shell（ヘッドレス専用）
	EngineChromeBeta    = "chrome-beta"    // chrome-devtools-mcp 用に同梱された Chrome Beta
	EngineChrome        = "chrome"         // 利用者の Google Chrome（明示的な許可が必要）
)

// ErrChromeNotAllowed は利用者の Chrome を明示的な許可なしに使おうとした。
var ErrChromeNotAllowed = errors.New(`browser: engine "chrome" (the user's Google Chrome) is disallowed for automation unless explicitly allowed (AllowChrome)`)

// ResolveOptions は実行ファイルの解決方法。
type ResolveOptions struct {
	// Overrides は engine → 実行ファイルの明示指定（config の browser.executables）。
	// 指定があればそれだけを使い、存在しなければエラーにする（自動検出に戻らない）。
	Overrides map[string]string
	// AllowChrome は利用者の Google Chrome（engine "chrome"）の使用を明示的に許可する。
	// 許可しても既定のプロファイルは使わない（常に一時プロファイル）。
	AllowChrome bool
	// Home はホームディレクトリ（空なら os.UserHomeDir）。テスト用。
	Home string
	// PlaywrightDir は Playwright のブラウザ置き場（空なら PLAYWRIGHT_BROWSERS_PATH か
	// ~/Library/Caches/ms-playwright）。テスト用。
	PlaywrightDir string
}

// ResolveExecutable は engine の実行ファイルを探す。明示的に要求されたエンジンが見つからない場合は、
// 他のエンジンに黙って切り替えず、探したパスを含むエラーを返す。
// engine "chrome" は既定で拒否する（ResolveExecutableWith で AllowChrome を指定する）。
func ResolveExecutable(engine string, headless bool, overrides map[string]string) (string, error) {
	return ResolveExecutableWith(engine, headless, ResolveOptions{Overrides: overrides})
}

// ResolveExecutableWith は解決方法を指定して実行ファイルを探す。
func ResolveExecutableWith(engine string, headless bool, opt ResolveOptions) (string, error) {
	switch engine {
	case EngineChromium, EngineHeadlessShell, EngineChromeBeta, EngineChrome:
	default:
		return "", fmt.Errorf("browser: unknown engine %q (want chromium, headless-shell, chrome-beta or chrome)", engine)
	}
	if engine == EngineChrome && !opt.AllowChrome {
		return "", ErrChromeNotAllowed
	}
	if engine == EngineHeadlessShell && !headless {
		return "", errors.New("browser: engine headless-shell can only run headless")
	}
	home := opt.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if p := strings.TrimSpace(opt.Overrides[engine]); p != "" {
		p = config.ExpandHome(p)
		if err := checkExecutable(p); err != nil {
			return "", fmt.Errorf("browser: executable for engine %q configured as %s: %w", engine, p, err)
		}
		// 別のエンジン名の明示指定で利用者の Google Chrome を指して、AllowChrome の確認をすり抜けさせない
		if engine != EngineChrome && !opt.AllowChrome && isUserChrome(p, home) {
			return "", fmt.Errorf("browser: executable for engine %q configured as %s is the user's Google Chrome: %w", engine, p, ErrChromeNotAllowed)
		}
		return p, nil
	}
	pw := opt.PlaywrightDir
	if pw == "" {
		pw = playwrightDir(home)
	}
	var candidates []string
	switch engine {
	case EngineChromium:
		candidates = revisionCandidates(pw, "chromium-", []string{
			"chrome-mac-arm64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing",
			"chrome-mac/Chromium.app/Contents/MacOS/Chromium",
			"chrome-mac-x64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing",
		})
		if len(candidates) == 0 {
			candidates = []string{filepath.Join(pw, "chromium-*", "chrome-mac-arm64", "Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing")}
		}
	case EngineHeadlessShell:
		candidates = revisionCandidates(pw, "chromium_headless_shell-", []string{
			"chrome-headless-shell-mac-arm64/chrome-headless-shell",
			"chrome-headless-shell-mac-x64/chrome-headless-shell",
			"chrome-mac/headless_shell",
		})
		if len(candidates) == 0 {
			candidates = []string{filepath.Join(pw, "chromium_headless_shell-*", "chrome-headless-shell-mac-arm64", "chrome-headless-shell")}
		}
	case EngineChromeBeta:
		candidates = []string{filepath.Join(home, ".local/share/chrome-devtools/Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta")}
	case EngineChrome:
		candidates = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
	}
	for _, c := range candidates {
		if checkExecutable(c) == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("browser: executable for engine %q not found (looked in: %s); install it or set browser.executables.%s", engine, strings.Join(candidates, ", "), engine)
}

// isUserChrome は p が利用者の Google Chrome.app の中の実行ファイルかを判定する。
// シンボリックリンクは p と Chrome.app の両方で解決して比べる（/var → /private/var のような付け替えも含む）。
func isUserChrome(p, home string) bool {
	cands := []string{p}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		cands = append(cands, r)
	}
	roots := []string{"/Applications/Google Chrome.app"}
	if home != "" {
		roots = append(roots, filepath.Join(home, "Applications", "Google Chrome.app"))
	}
	all := append([]string(nil), roots...)
	for _, r := range roots {
		if rr, err := filepath.EvalSymlinks(r); err == nil {
			all = append(all, rr)
		}
	}
	// macOS の既定のファイルシステムは大文字と小文字を区別しないため、小文字にそろえて比べる
	for _, c := range cands {
		if abs, err := filepath.Abs(c); err == nil {
			c = abs
		}
		lc := strings.ToLower(filepath.Clean(c))
		for _, r := range all {
			lr := strings.ToLower(filepath.Clean(r))
			if lc == lr || strings.HasPrefix(lc, lr+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

func playwrightDir(home string) string {
	if v := os.Getenv("PLAYWRIGHT_BROWSERS_PATH"); v != "" && v != "0" {
		return config.ExpandHome(v)
	}
	return filepath.Join(home, "Library", "Caches", "ms-playwright")
}

// revisionCandidates は prefix<revision> のディレクトリを新しい順に並べ、各候補パスを返す。
func revisionCandidates(dir, prefix string, rels []string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type rev struct {
		n    int
		name string
	}
	var revs []rev
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), prefix))
		if err != nil {
			continue
		}
		revs = append(revs, rev{n, e.Name()})
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i].n > revs[j].n })
	var out []string
	for _, r := range revs {
		for _, rel := range rels {
			out = append(out, filepath.Join(dir, r.name, rel))
		}
	}
	return out
}

func checkExecutable(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("not found: %s", p)
		}
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("is a directory: %s", p)
	}
	if st.Mode()&0o111 == 0 {
		return fmt.Errorf("not executable: %s", p)
	}
	return nil
}

// baseFlags は管理ブラウザに常に付けるフラグ。
var baseFlags = []string{
	"--remote-debugging-pipe",
	"--no-first-run",
	"--no-default-browser-check",
	"--disable-extensions",
	"--disable-component-extensions-with-background-pages",
	"--disable-background-networking",
	"--disable-sync",
	"--disable-default-apps",
	"--metrics-recording-only",
	"--password-store=basic",
	"--use-mock-keychain",
	"--mute-audio",
	"--no-service-autorun",
}

// switchName はフラグの名前（"--" 付き・小文字）と値に分ける。
// Chromium は POSIX で "-" 1 つの接頭辞もスイッチとして受け付ける（例: -no-sandbox は --no-sandbox と同じ）ため、
// 判定の前に "--" にそろえる。小文字化は安全側（大文字を含む名前も禁止の対象にする）。
func switchName(arg string) (name, value string) {
	name, value, _ = strings.Cut(arg, "=")
	if strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "--") {
		name = "-" + name
	}
	return strings.ToLower(name), value
}

// ForbiddenFlag は付けてはならないフラグかを判定する。
// サンドボックスやサイト分離を弱めるもの、TCP のデバッグポートを開くもの、
// devpool が管理する値（プロファイル・ヘッドレス・パイプ）を上書きするものを拒否する。
func ForbiddenFlag(arg string) (bool, string) {
	name, value := switchName(arg)
	switch name {
	case "--no-sandbox", "--single-process", "--disable-web-security", "--disable-site-isolation-trials",
		"--disable-gpu-sandbox", "--no-zygote":
		return true, "weakens sandbox or site isolation"
	case "--remote-debugging-port", "--remote-debugging-address", "--remote-allow-origins":
		return true, "managed browser must not open a TCP debugging port"
	case "--disable-features":
		for _, f := range strings.Split(value, ",") {
			// 機能名には "Feature<Trial" や "Feature:param/value" の形があるため、名前の部分だけを比べる
			f = strings.TrimPrefix(strings.TrimSpace(f), "*")
			if i := strings.IndexAny(f, "<:"); i >= 0 {
				f = f[:i]
			}
			switch strings.ToLower(f) {
			case "isolateorigins", "site-per-process", "siteperprocess":
				return true, "disables site isolation"
			}
		}
	}
	return false, ""
}

// managedFlag は追加フラグで上書きしてはならない、devpool が管理するフラグか。
func managedFlag(arg string) bool {
	name, _ := switchName(arg)
	switch name {
	case "--user-data-dir", "--remote-debugging-pipe", "--headless":
		return true
	}
	return false
}

// BuildArgs はブラウザの起動引数を組み立てる。extra は追加フラグ（検証する）。
// 最後の引数は about:blank（起動時のページ）。
func BuildArgs(engine string, headless bool, profileDir string, extra []string) ([]string, error) {
	if profileDir == "" {
		return nil, errors.New("browser: empty profile dir")
	}
	args := append([]string{}, baseFlags...)
	args = append(args, "--user-data-dir="+profileDir)
	if headless && engine != EngineHeadlessShell {
		args = append(args, "--headless=new")
	}
	for _, a := range extra {
		// フラグ以外（URL など）は起動時のページとして既定のコンテキストに開かれ、どの貸し出しにも属さない。
		// 単独の "--" はそれ以降をスイッチとして扱わせなくする。どちらも受け付けない。
		if !strings.HasPrefix(a, "-") || a == "--" || a == "-" {
			return nil, fmt.Errorf("browser: extra argument %q is not a flag", a)
		}
		if managedFlag(a) {
			return nil, fmt.Errorf("browser: flag %s is managed by devpool and cannot be overridden", a)
		}
		args = append(args, a)
	}
	for _, a := range args {
		if bad, why := ForbiddenFlag(a); bad {
			return nil, fmt.Errorf("browser: forbidden flag %s: %s", a, why)
		}
	}
	return append(args, "about:blank"), nil
}
