package integrate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// sha256Hex はバイト列のハッシュ。
func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// realTarget はシンボリックリンクを解決した書き込み先を返す。
// 設定ファイルが dotfiles などへのシンボリックリンクの場合、リンクを通常ファイルで置き換えずに実体を書き換えるため。
func realTarget(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return path
}

// readFileState はファイルの内容とモードを読む。無ければ exists=false。
func readFileState(path string) (data []byte, mode fs.FileMode, exists bool, err error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, false, fmt.Errorf("%s: 通常ファイルではない", path)
	}
	data, err = os.ReadFile(path)
	return data, fi.Mode().Perm(), true, err
}

// writeFileAtomic は同じディレクトリの一時ファイルに書いてから rename する。
// expect が nil でなければ、rename の直前にファイルを読み直し、expect と一致しなければ中止して errConcurrent を返す
// （Claude Code などが同時に書き換えた場合に、その変更を上書きしないため）。
// 読み直しから rename までの間（マイクロ秒単位）の書き込みは検知できない。
func writeFileAtomic(path string, data []byte, perm fs.FileMode, expect []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".devpool-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		cleanup()
		return err
	}
	if expect != nil {
		cur, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(cur, expect) {
			cleanup()
			return errConcurrent
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

var errConcurrent = errors.New("ファイルが同時に書き換えられた")

// ErrChangedSincePlan は計画（dry-run）の後に対象が変わったことを示す。もう一度 Plan からやり直す。
var ErrChangedSincePlan = errors.New("計画の後に対象が変更されたため適用しない（もう一度 plan から実行する）")

// backupPath は <file>.devpool-backup-<timestamp> を返す（既にあれば -2, -3 を付ける）。
func backupPath(path string, now time.Time) string {
	base := path + ".devpool-backup-" + now.UTC().Format("20060102T150405Z")
	p := base
	for i := 2; ; i++ {
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			return p
		}
		p = fmt.Sprintf("%s-%d", base, i)
	}
}

// writeBackup は元のバイト列をバックアップとして保存する（0600、上書きしない）。
func writeBackup(path string, data []byte, now time.Time) (string, error) {
	p := backupPath(path, now)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	return p, f.Close()
}
