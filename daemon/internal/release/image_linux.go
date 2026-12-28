package release

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

func imagePath(f *os.File, _ os.FileInfo) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(f.Fd()), 10)
}

// The group bits already limit named POSIX ACL entries. Reject extra ACLs
// as well so a sticky parent cannot grant unexpected access.
func protected(path string) bool {
	_, err := syscall.Getxattr(path, "system.posix_acl_access", nil)
	return errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOTSUP)
}
