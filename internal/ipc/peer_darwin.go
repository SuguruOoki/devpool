//go:build darwin && cgo

package ipc

/*
#include <unistd.h>
static int dp_same_uid(int fd) {
 uid_t uid;
 gid_t gid;
 return getpeereid(fd, &uid, &gid) == 0 && uid == geteuid();
}
*/
import "C"

import "net"

// Confirm the peer in both directions, even when the long-path fallback
// places the socket in the user's temporary directory.
func SameUser(conn net.Conn) bool {
	c, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	sc, err := c.SyscallConn()
	if err != nil {
		return false
	}
	good := false
	err = sc.Control(func(fd uintptr) { good = C.dp_same_uid(C.int(fd)) != 0 })
	return err == nil && good
}
