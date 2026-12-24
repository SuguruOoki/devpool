//go:build !darwin

package snapshot

import "os"

// StatOf は Lstat の結果から比較用の値を取り出す（darwin 以外は ctime・inode を使わない）。
func StatOf(fi os.FileInfo) FileStat {
	return FileStat{Size: fi.Size(), MtimeNs: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode())}
}
