package snapshot

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// FileStat は変更検出に使う lstat の値。
type FileStat struct {
	Size    int64  `json:"s"`
	MtimeNs int64  `json:"m"`
	CtimeNs int64  `json:"c"`
	Ino     uint64 `json:"i"`
	Mode    uint32 `json:"o"` // st_mode（種別ビットを含む）
}

// ErrNotRegular は複製元が通常ファイルでなかった（複製中に置き換えられた）ことを表す。
var ErrNotRegular = errors.New("snapshot: not a regular file")

// TempPrefix は devpool が作る一時ファイルの接頭辞。中断時に残ったものは掃除してよい。
const TempPrefix = ".devpool-tmp-"

// TempName は dir の中の一時ファイル名を返す（ファイルは作らない）。
func TempName(dir string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return filepath.Join(dir, TempPrefix+hex.EncodeToString(b[:]))
}

// CloneOrCopy は通常ファイル src を dst（存在してはならない）に複製する。
// まず APFS の clonefile(2) を試し、別ボリューム（EXDEV）や非対応（ENOTSUP）なら
// バイト単位のコピーに切り替える。ハードリンクは決して使わない。
// dst が通常ファイルにならなかった場合（src がシンボリックリンク等に置き換わった）は
// dst を消して ErrNotRegular を返す。cloned は clonefile が使えたか。
func CloneOrCopy(src, dst string) (cloned bool, err error) {
	if cloneSupported {
		err := clonefile(src, dst)
		if err == nil {
			fi, lerr := os.Lstat(dst)
			if lerr != nil {
				return true, lerr
			}
			if !fi.Mode().IsRegular() {
				// clonefile はディレクトリも中身ごと複製する（src が途中でディレクトリに置き換わった場合）。
				// Remove では空でないディレクトリが残るので RemoveAll で消す（dst は自分で作った一時名）。
				_ = os.RemoveAll(dst)
				return true, fmt.Errorf("%s: %w", src, ErrNotRegular)
			}
			return true, nil
		}
		var errno syscall.Errno
		if errors.As(err, &errno) {
			switch errno {
			case syscall.ENOTSUP, syscall.EXDEV, syscall.EPERM, syscall.EINVAL, syscall.ENOSYS:
				// コピーに切り替える。
			case syscall.ENOENT:
				return false, &fs.PathError{Op: "clonefile", Path: src, Err: fs.ErrNotExist}
			default:
				return false, &fs.PathError{Op: "clonefile", Path: src, Err: err}
			}
		} else {
			return false, err
		}
	}
	return false, copyFile(src, dst)
}

// copyFile は src をシンボリックリンクを辿らずに開き、dst に新規作成してコピーする。
func copyFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%s: %w", src, ErrNotRegular)
		}
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: %w", src, ErrNotRegular)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// HashFile は path（シンボリックリンクを辿らない）の内容の sha256 とサイズを返す。
func HashFile(path string) (string, int64, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", 0, fmt.Errorf("%s: %w", path, ErrNotRegular)
		}
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !fi.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%s: %w", path, ErrNotRegular)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// HashString は文字列の sha256（シンボリックリンクの参照先の比較に使う）。
func HashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// WriteJSONAtomic は v を JSON にして path に原子的に書く（一時ファイル + rename）。
func WriteJSONAtomic(path string, v any, perm os.FileMode) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, b, perm)
}

// WriteFileAtomic は b を path に原子的に書く。
func WriteFileAtomic(path string, b []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := TempName(dir)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// flock は path のファイルロックを取る。shared なら共有ロック、wait=false なら取れなければ即座に失敗する。
func flock(path string, shared, wait bool) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if shared {
		how = syscall.LOCK_SH
	}
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if err == syscall.EINTR {
			continue
		}
		break
	}
	if err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// PathWithin は p が dir と同じか、その配下にあるか。シンボリックリンクは解決してから比べる
// （存在しない末尾の要素は、存在する祖先を解決した上で付け足す）。
func PathWithin(p, dir string) bool {
	rp, rd := resolvePath(p), resolvePath(dir)
	if rp == "" || rd == "" {
		return false
	}
	return rp == rd || strings.HasPrefix(rp, strings.TrimSuffix(rd, string(filepath.Separator))+string(filepath.Separator))
}

// resolvePath は p を絶対パスにし、存在する最も深い祖先までシンボリックリンクを解決する。
func resolvePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	rest := ""
	for cur := abs; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// ErrBusy はロックが他で保持されていることを表す。
var ErrBusy = errors.New("snapshot: resource is busy")

// FileLock は path の排他（shared=false）または共有ロックを取る。sandbox など他パッケージ用。
func FileLock(path string, shared, wait bool) (func(), error) { return flock(path, shared, wait) }
