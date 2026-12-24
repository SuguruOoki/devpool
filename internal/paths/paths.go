// Package paths は devpool が使うディレクトリを解決する。
// DEVPOOL_HOME で保存先を変更できる。
package paths

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/SuguruOoki/devpool/internal/core"
)

// Paths は devpool の各ディレクトリ。
type Paths struct {
	Config    string // ~/.devpool/config
	Projects  string // ~/.devpool/config/projects
	Data      string // ~/.devpool/share
	Run       string // ~/.devpool/share/run（ソケット・ロック）
	Logs      string // ~/.devpool/share/logs
	Sandboxes string // ~/.devpool/share/sandboxes
	Snapshots string // ~/.devpool/share/snapshots
	Artifacts string // ~/.devpool/share/artifacts（ブラウザ検証の成果物）
	Browser   string // ~/.devpool/share/browser（一時プロファイル）
	Shims     string // ~/.devpool/share/shims
	Cache     string // ~/.devpool/cache
	Bin       string // ~/.devpool/bin
}

// ValidateHome rejects paths that could change when the daemon changes its
// working directory, or make cleanup touch a shared directory.
func ValidateHome() error {
	root := os.Getenv(core.EnvHome)
	home, _ := os.UserHomeDir()
	if root == "" {
		if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
			return errors.New("HOME が不明です。DEVPOOL_HOME に専用の絶対パスを指定してください")
		}
		root = filepath.Join(home, ".devpool")
	}
	bad := errors.New("DEVPOOL_HOME にはホームディレクトリとは別の専用の絶対パスを指定してください")
	if !filepath.IsAbs(root) || filepath.Clean(root) == "/" || filepath.Clean(root) == filepath.Clean(home) {
		return bad
	}
	for _, part := range strings.Split(root, "/") {
		if part == ".." || part == "." {
			return bad
		}
	}
	if info, err := os.Lstat(filepath.Clean(root)); err == nil {
		if !info.IsDir() {
			return bad
		}
		for _, shared := range []string{"/", home, os.TempDir()} {
			if st, err := os.Stat(shared); err == nil && os.SameFile(info, st) {
				return bad
			}
		}
	}
	return nil
}

// Resolve は環境に応じたパスを返す。
func Resolve() Paths {
	root := os.Getenv(core.EnvHome)
	if root == "" {
		home, _ := os.UserHomeDir()
		root = filepath.Join(home, ".devpool")
	}
	cfg := filepath.Join(root, "config")
	data := filepath.Join(root, "share")
	cache := filepath.Join(root, "cache")
	bin := filepath.Join(root, "bin")
	return Paths{
		Config:    cfg,
		Projects:  filepath.Join(cfg, "projects"),
		Data:      data,
		Run:       filepath.Join(data, "run"),
		Logs:      filepath.Join(data, "logs"),
		Sandboxes: filepath.Join(data, "sandboxes"),
		Snapshots: filepath.Join(data, "snapshots"),
		Artifacts: filepath.Join(data, "artifacts"),
		Browser:   filepath.Join(data, "browser"),
		Shims:     filepath.Join(data, "shims"),
		Cache:     cache,
		Bin:       bin,
	}
}

// Socket は CLI と daemon の Unix Domain Socket。
// Unix ドメインソケットのパスは macOS では 104 バイトまで。長すぎる場合はユーザー専用の
// 一時ディレクトリ（$TMPDIR。macOS では 0700 の /var/folders/.../T/）に短い名前で置く。
func (p Paths) Socket() string {
	s := filepath.Join(p.Run, "devpool.sock")
	if len(s) < 100 {
		return s
	}
	sum := sha256.Sum256([]byte(p.Run))
	return filepath.Join(os.TempDir(), "devpool-"+hex.EncodeToString(sum[:6])+".sock")
}

// DaemonLock は daemon の多重起動防止ロック。
func (p Paths) DaemonLock() string { return filepath.Join(p.Run, "daemon.lock") }

// PIDFile は daemon の PID。
func (p Paths) PIDFile() string { return filepath.Join(p.Run, "daemon.pid") }

// StateDB は永続状態（SQLite）。
func (p Paths) StateDB() string { return filepath.Join(p.Data, "state.db") }

// ConfigFile は全体設定。
func (p Paths) ConfigFile() string { return filepath.Join(p.Config, "config.yaml") }

// DaemonLog は daemon 自身のログ。
func (p Paths) DaemonLog() string { return filepath.Join(p.Logs, "daemon.log") }

// EnsureAll は必要なディレクトリを 0700 で作る。
func (p Paths) EnsureAll() error {
	for _, d := range []string{p.Config, p.Projects, p.Data, p.Run, p.Logs, p.Sandboxes, p.Snapshots, p.Artifacts, p.Browser, p.Shims, p.Cache} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}
