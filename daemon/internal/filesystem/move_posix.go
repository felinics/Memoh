//go:build darwin || linux

package filesystem

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const nonblock = unix.O_NONBLOCK | unix.O_NOFOLLOW

func renamePinned(a *os.File, src string, b *os.File, dst string, exclusive bool) error {
	if exclusive {
		return renameExclusive(int(a.Fd()), src, int(b.Fd()), dst)
	}
	return unix.Renameat(int(a.Fd()), src, int(b.Fd()), dst)
}

func fileIdentity(_ *os.File, info os.FileInfo) (string, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return "", false
	}
	return fmt.Sprintf("%x:%x", stat.Dev, stat.Ino), true
}
