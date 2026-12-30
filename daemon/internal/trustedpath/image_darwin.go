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
)

// ErrUnsafe indicates a path failed ownership, type, symlink, or ACL checks.
var ErrUnsafe = errors.New("unsafe or changed path")

// ImagePath pins an open local file by volume and file ID so renames cannot
// redirect execution or inspection before it finishes.
func ImagePath(f *os.File, info os.FileInfo) string {
	const local, ignoreOwnership = 0x1000, 0x200000
	var fs syscall.Statfs_t
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || syscall.Fstatfs(int(f.Fd()), &fs) != nil || fs.Flags&(local|ignoreOwnership) != local {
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

// Darwin home directories commonly deny deletion to everyone. Permit only
// empty or deny-only ACLs, never a grant outside the checked mode bits.
func protected(path string) bool {
	name, err := syscall.BytePtrFromString(path)
	if err != nil {
		return false
	}
	const bitmapCount, extendedSecurity, noFollow = 5, 0x400000, 1
	attrs := [6]uint32{bitmapCount, extendedSecurity}
	var out struct {
		Length, Offset, DataLength uint32
		Magic                      uint32
		Owner, Group               [16]byte
		Count, Flags               uint32
		Entries                    [16]struct {
			ID            [16]byte
			Flags, Rights uint32
		}
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST,
		uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&out)), //nolint:gosec // G103: getattrlist reads the name and request, then fills the bounded output header.
		unsafe.Sizeof(out), noFollow, 0)
	if errno != 0 || out.Offset != 8 || uint64(out.Length) != 12+uint64(out.DataLength) {
		return false
	}
	if out.DataLength == 0 {
		return true
	}
	const fileSecMagic, kindMask, deny = 0x012cc16d, 0xf, 2
	if out.Magic != fileSecMagic || out.Count > uint32(len(out.Entries)) || out.DataLength != 44+24*out.Count {
		return false
	}
	for _, entry := range out.Entries[:out.Count] {
		if entry.Flags&kindMask != deny {
			return false
		}
	}
	return true
}
