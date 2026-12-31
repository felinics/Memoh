// Package trustedpath resolves the running executable image and checks file,
// directory, ownership, and ACL invariants across POSIX and Windows.
package trustedpath

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	attrHeaderSize = 12
	attrDataOffset = 8
	fileSecHeader  = 44
	aceSize        = 24
	fileSecMagic   = 0x012cc16d
	aclKindMask    = 0xf
	aclKindDeny    = 2
	maxACLEntries  = 16
)

// ErrUnsafe indicates a path failed ownership, type, symlink, or ACL checks.
var ErrUnsafe = errors.New("unsafe or changed path")

type aclEntry struct {
	ID            [16]byte
	Flags, Rights uint32
}

type extendedSecurityAttr struct {
	Length, Offset, DataLength uint32
	Magic                      uint32
	Owner, Group               [16]byte
	Count, Flags               uint32
	Entries                    [maxACLEntries]aclEntry
}

// ImagePath pins an open local file by volume and file ID so renames cannot
// redirect execution or inspection before it finishes.
func ImagePath(f *os.File, info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !localOwnedFS(int(f.Fd())) {
		return ""
	}
	return fmt.Sprintf("/.vol/%d/%d", stat.Dev, stat.Ino)
}

// Executable resolves the kernel's file ID back to the installed image path.
// Never use argv[0] to recover an installation path.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil || !strings.HasPrefix(exe, "/.vol/") {
		return exe, err
	}
	f, err := os.Open(exe) //nolint:gosec // G304: the OS supplied the running image's volume and file ID.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	// F_GETPATH requires MAXPATHLEN bytes.
	var buf [1024]byte
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))) //nolint:gosec // G103: fcntl writes the path into this fixed buffer.
	end := bytes.IndexByte(buf[:], 0)
	if errno != 0 || end <= 0 {
		return "", ErrUnsafe
	}
	path := string(buf[:end])
	info, err := os.Lstat(path)
	if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() || ImagePath(f, info) != exe {
		return "", ErrUnsafe
	}
	return path, nil
}

// ProtectedFD checks that an open descriptor resides on a local filesystem with
// ownership enabled and has no unexpected extended ACL entries. When private is
// true, no extended ACL attribute may be present; otherwise only empty or
// deny-only ACLs are allowed.
func ProtectedFD(fd int, private bool) bool {
	if fd < 0 || !localOwnedFS(fd) {
		return false
	}
	attrs := extendedSecurityAttrs()
	var out extendedSecurityAttr
	_, _, errno := syscall.Syscall6(syscall.SYS_FGETATTRLIST,
		uintptr(fd), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&out)), //nolint:gosec // G103: fgetattrlist reads the attribute request and fills the bounded output buffer.
		unsafe.Sizeof(out), 0, 0)
	return errno == 0 && validExtendedSecurity(out, private)
}

// Darwin home directories commonly deny deletion to everyone. Permit only
// empty or deny-only ACLs, never a grant outside the checked mode bits.
func protected(path string) bool {
	name, err := syscall.BytePtrFromString(path)
	if err != nil {
		return false
	}
	attrs := extendedSecurityAttrs()
	var out extendedSecurityAttr
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST,
		uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&out)), //nolint:gosec // G103: getattrlist reads the name and request, then fills the bounded output header.
		unsafe.Sizeof(out), unix.FSOPT_NOFOLLOW, 0)
	return errno == 0 && validExtendedSecurity(out, false)
}

func extendedSecurityAttrs() unix.Attrlist {
	return unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_EXTENDED_SECURITY,
	}
}

func localOwnedFS(fd int) bool {
	var fs unix.Statfs_t
	return unix.Fstatfs(fd, &fs) == nil && fs.Flags&(unix.MNT_LOCAL|unix.MNT_IGNORE_OWNERSHIP) == unix.MNT_LOCAL
}

func validExtendedSecurity(out extendedSecurityAttr, private bool) bool {
	if out.Offset != attrDataOffset || uint64(out.Length) != attrHeaderSize+uint64(out.DataLength) {
		return false
	}
	if out.DataLength == 0 {
		return true
	}
	if private {
		return false
	}
	if out.Magic != fileSecMagic || out.Count > uint32(len(out.Entries)) || out.DataLength != fileSecHeader+aceSize*out.Count {
		return false
	}
	for _, entry := range out.Entries[:out.Count] {
		if entry.Flags&aclKindMask != aclKindDeny {
			return false
		}
	}
	return true
}
