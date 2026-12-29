package statelock

import (
	"errors"

	"golang.org/x/sys/unix"
)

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
