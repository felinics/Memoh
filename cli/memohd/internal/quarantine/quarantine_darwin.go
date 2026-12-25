package quarantine

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The volume ID and directory ID name the open directory across renames.
// Refuse volumes that cannot resolve this name or ignore file ownership.
func statePath(_ string, info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	path := fmt.Sprintf("/.vol/%d/%d", stat.Dev, stat.Ino)
	var fs unix.Statfs_t
	if unix.Statfs(path, &fs) != nil || fs.Flags&(unix.MNT_LOCAL|unix.MNT_IGNORE_OWNERSHIP) != unix.MNT_LOCAL {
		return ""
	}
	return path
}

// getattrlist returns a length and an attrreference_t. An empty security
// attribute is the only accepted result. No ACL entries need to be parsed.
func noExtraACL(path string, _ bool) bool {
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		return false
	}
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	var out struct{ Length, Offset, DataLength uint32 }
	// The kernel reads a NUL-terminated path and the attribute request, and
	// writes only the fixed-size header. No pointer escapes the syscall.
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST,
		uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&out)), //nolint:gosec // G103: getattrlist requires addresses of these three buffers.
		unsafe.Sizeof(out), unix.FSOPT_NOFOLLOW, 0)
	return errno == 0 && uintptr(out.Length) == unsafe.Sizeof(out) && out.DataLength == 0
}
