//go:build darwin && cgo

package snapshot

/*
#include <sys/attr.h>
#include <sys/clonefile.h>
#include <errno.h>
#include <stdlib.h>

static int dp_clonefile(const char *src, const char *dst) {
	if (clonefile(src, dst, CLONE_NOFOLLOW) != 0) {
		return errno;
	}
	return 0;
}
*/
import "C"

import (
	"syscall"
	"unsafe"
)

// clonefile は APFS の clonefile(2) で src を dst に複製する（copy-on-write）。
// CLONE_NOFOLLOW を付けるので、src がシンボリックリンクならリンク自体を複製する。
// 呼び出し側は dst が通常ファイルかを Lstat で確かめること。
func clonefile(src, dst string) error {
	csrc := C.CString(src)
	defer C.free(unsafe.Pointer(csrc))
	cdst := C.CString(dst)
	defer C.free(unsafe.Pointer(cdst))
	if rc := C.dp_clonefile(csrc, cdst); rc != 0 {
		return syscall.Errno(rc)
	}
	return nil
}

// cloneSupported は clonefile を試す価値があるか。
const cloneSupported = true
