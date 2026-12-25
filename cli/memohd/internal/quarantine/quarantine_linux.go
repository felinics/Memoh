package quarantine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// SQLite resolves symlinks, including /proc/self/fd, before opening its
// files. Only accept a path where another user cannot replace a component.
// A sticky parent protects entries owned by the current user or root.
func statePath(dir string, _ os.FileInfo) string {
	path := "/"
	for part := range strings.SplitSeq(strings.TrimPrefix(dir, "/"), "/") {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return ""
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (st.Uid != 0 && int(st.Uid) != os.Geteuid()) || (info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return ""
		}
		path = filepath.Join(path, part)
	}
	return dir
}

func noExtraACL(path string, dir bool) bool {
	_, err := unix.Lgetxattr(path, "system.posix_acl_access", nil)
	if !errors.Is(err, unix.ENODATA) {
		return false
	}
	if dir {
		_, err = unix.Lgetxattr(path, "system.posix_acl_default", nil)
		return errors.Is(err, unix.ENODATA)
	}
	return true
}
