package trustedpath

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

// ErrUnsafe indicates a path failed ownership, type, symlink, or ACL checks.
var ErrUnsafe = errors.New("unsafe or changed path")

// ImagePath pins an open file descriptor via /proc/self/fd.
func ImagePath(f *os.File, _ os.FileInfo) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(f.Fd()), 10)
}

// Reject extra POSIX ACL entries so a sticky parent or named entry cannot
// grant unexpected write access beyond the checked mode bits.
func protected(path string) bool {
	_, err := syscall.Getxattr(path, "system.posix_acl_access", nil)
	return errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOTSUP)
}
