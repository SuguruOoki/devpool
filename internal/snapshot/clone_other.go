//go:build !darwin || !cgo

package snapshot

import "syscall"

// clonefile は clonefile(2) が無い環境では常に ENOTSUP を返す（呼び出し側がコピーに切り替える）。
func clonefile(src, dst string) error { return syscall.ENOTSUP }

// cloneSupported は clonefile を試す価値があるか。
const cloneSupported = false
