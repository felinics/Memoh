package statelock

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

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
