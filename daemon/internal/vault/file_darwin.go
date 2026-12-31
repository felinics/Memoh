//go:build darwin

package vault

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	darwinAttrHeaderSize = 12
	darwinAttrDataOffset = 8
)

type darwinExtendedSecurityAttr struct {
	Length     uint32
	Offset     uint32
	DataLength uint32
	_          [512]byte
}

func directoryOpenFlags(bool) int {
	return unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
}

func secureDirectoryFD(fd int, private bool) bool {
	return os.Getuid() != 0 && os.Geteuid() != 0 && trustedpath.ProtectedFD(fd, private)
}

// secureEntryAt verifies without opening the target file that no extended ACL
// is attached to the legacy credential file.
func secureEntryAt(baseDir, key string) error {
	if os.Getuid() == 0 || os.Geteuid() == 0 {
		return ErrUnavailable
	}
	name, err := syscall.BytePtrFromString(filepath.Join(baseDir, key))
	if err != nil {
		return ErrUnavailable
	}
	attrs := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_EXTENDED_SECURITY,
	}
	var out darwinExtendedSecurityAttr
	_, _, errno := syscall.Syscall6(
		syscall.SYS_GETATTRLIST,
		uintptr(unsafe.Pointer(name)),   //nolint:gosec // G103: getattrlist reads the NUL-terminated path without opening or following symlinks.
		uintptr(unsafe.Pointer(&attrs)), //nolint:gosec // G103: getattrlist reads the attribute request bitmap.
		uintptr(unsafe.Pointer(&out)),   //nolint:gosec // G103: getattrlist fills the bounded extended security header.
		unsafe.Sizeof(out),
		unix.FSOPT_NOFOLLOW,
		0,
	)
	if errno != 0 {
		if errors.Is(errno, syscall.ENOENT) {
			return errNotFound
		}
		return ErrUnavailable
	}
	if out.Offset != darwinAttrDataOffset || out.DataLength != 0 || out.Length != darwinAttrHeaderSize {
		return ErrUnavailable
	}
	return nil
}
