package templates

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// FromFile reads an explicitly selected, trusted template. Its commands are
// configuration, never run while reading the file or previewing registration.
func FromFile(path string) ([]byte, error) {
	errInvalid := errors.New("テンプレートは 1 MiB 以内の通常の .yaml または .yml ファイルを指定してください")
	if ext := filepath.Ext(path); ext != ".yaml" && ext != ".yml" {
		return nil, errInvalid
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return nil, errInvalid
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errInvalid
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(fi, st) {
		return nil, errInvalid
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(b) == 0 || len(b) > 1<<20 {
		return nil, errInvalid
	}
	return b, nil
}
