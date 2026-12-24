package integrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ManifestFile はデータディレクトリの中の統合の記録ファイル名。
const ManifestFile = "integrations.json"

// Manifest はグローバル連携（グローバルな変更）で何を変えたかの記録。Revert はこれを使って元に戻す。
type Manifest struct {
	Version int                  `json:"version"`
	Items   map[ItemName]*Record `json:"items"`
}

// Fragment は置き換えた部分の元のテキストと適用後のテキスト。
type Fragment struct {
	Original string `json:"original"`
	Applied  string `json:"applied"`
}

// Record は 1 つの統合の適用記録。秘密情報は入れない（バックアップのパスとハッシュ、置き換えた値だけ）。
type Record struct {
	Item       ItemName  `json:"item"`
	File       string    `json:"file"` // 実際に書き換えたファイル（シンボリックリンクは解決済み）
	AppliedAt  time.Time `json:"applied_at"`
	DevpoolBin string    `json:"devpool_bin,omitempty"`
	// Backup は適用前の内容のバックアップ（<file>.devpool-backup-<timestamp>）。自動では消さない。
	Backup string `json:"backup,omitempty"`
	// Created は devpool がファイル（またはリンク）を新規に作ったか。
	Created        bool   `json:"created,omitempty"`
	Mode           uint32 `json:"mode,omitempty"`
	OriginalSHA256 string `json:"original_sha256,omitempty"`
	AppliedSHA256  string `json:"applied_sha256,omitempty"`
	// Fragments は置き換えた値（command / args など）。ファイルが適用後に変更されていても、この部分だけを正確に戻すために使う。
	Fragments map[string]Fragment `json:"fragments,omitempty"`
	// CreatedKeys は claude-hook で devpool が新設したキー（"hooks" / "hooks.PreToolUse"）。
	CreatedKeys []string `json:"created_keys,omitempty"`
	// HookCommand は claude-hook で追加したコマンド。
	HookCommand string `json:"hook_command,omitempty"`
	// LinkOriginal は pnpm-shim で置き換える前のシンボリックリンクの値（readlink の結果そのもの）。
	LinkOriginal string `json:"link_original,omitempty"`
	// LinkApplied は pnpm-shim で設定したリンク先。
	LinkApplied string `json:"link_applied,omitempty"`
	// RealPnpm は pnpm-shim の適用後にシムが連結すべき本物の pnpm（LinkOriginal を絶対パスにしたもの）。
	RealPnpm string `json:"real_pnpm,omitempty"`
}

func manifestPath(dataDir string) string { return filepath.Join(dataDir, ManifestFile) }

// Serialize the entire read / backup / conditional edit / manifest update
// across CLI processes. Atomic replacement alone loses concurrent records.
// Lock the stable parent directory, not a file that rename will replace.
func lockIntegration(dataDir string) (*os.File, error) {
	if !filepath.IsAbs(dataDir) {
		return nil, errors.New("integrate: data directory must be absolute")
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}
	dir, err := os.OpenFile(dataDir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		dir.Close()
		return nil, err
	}
	// Stop before touching a target if its recovery record is unreadable.
	if _, err = LoadManifest(dataDir); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// LoadManifest は記録を読む。無ければ空の記録を返す。
func LoadManifest(dataDir string) (Manifest, error) {
	m := Manifest{Version: 1, Items: map[ItemName]*Record{}}
	path := manifestPath(dataDir)
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if !st.Mode().IsRegular() || st.Size() > 4<<20 {
		return m, errors.New("integrate: invalid manifest file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	m = Manifest{}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", manifestPath(dataDir), err)
	}
	if m.Version != 1 {
		return m, errors.New("integrate: unsupported manifest version")
	}
	if m.Items == nil {
		m.Items = map[ItemName]*Record{}
	}
	return m, nil
}

func saveManifest(dataDir string, m Manifest) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(manifestPath(dataDir), append(b, '\n'), 0o600, nil)
}

func updateManifest(dataDir string, fn func(*Manifest)) error {
	m, err := LoadManifest(dataDir)
	if err != nil {
		return err
	}
	fn(&m)
	return saveManifest(dataDir, m)
}

// RealPnpm は pnpm-shim の適用記録から、シムが連結すべき本物の pnpm を返す。
// 適用されていなければ ok=false（その場合は shim.ResolveReal で PATH から探す）。
func RealPnpm(dataDir string) (path string, ok bool, err error) {
	m, err := LoadManifest(dataDir)
	if err != nil {
		return "", false, err
	}
	r := m.Items[ItemPnpmShim]
	if r == nil || r.RealPnpm == "" {
		return "", false, nil
	}
	return r.RealPnpm, true, nil
}
