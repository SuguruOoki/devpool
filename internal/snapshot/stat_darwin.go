//go:build darwin

package snapshot

import (
	"os"
	"syscall"
)

// StatOf は Lstat の結果から比較用の値を取り出す。
func StatOf(fi os.FileInfo) FileStat {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return FileStat{Size: fi.Size(), MtimeNs: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode())}
	}
	return FileStat{
		Size:    st.Size,
		MtimeNs: st.Mtimespec.Nano(),
		CtimeNs: st.Ctimespec.Nano(),
		Ino:     st.Ino,
		Mode:    uint32(st.Mode),
	}
}
