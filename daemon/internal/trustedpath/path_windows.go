package trustedpath

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// ErrUnsafe indicates a path failed ownership, type, reparse point, or ACL checks.
var ErrUnsafe = errors.New("unsafe or changed path")

// TrustedDirectory verifies every ancestor directory on a fixed volume has no
// reparse points and only trusted ownership and ACL grants.
func TrustedDirectory(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || strings.Contains(path[2:], ":") {
		return false
	}
	root := volume + `\`
	name, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return false
	}
	if windows.GetDriveType(name) != windows.DRIVE_FIXED {
		return false
	}
	for {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || !secureObject(path, info, true) {
			return false
		}
		if path == root {
			return true
		}
		path = filepath.Dir(path)
	}
}

// TrustedOwnedDirectory checks that dir is owned and maintainable by the
// current user without untrusted write ACLs or reparse points.
func TrustedOwnedDirectory(dir string) bool {
	if !TrustedDirectory(dir) {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	return secureObject(dir, info, false)
}

// TrustedFile checks that path is a regular non-reparse file owned by the
// current user with a single link and trusted ACL.
func TrustedFile(path string, executable bool) bool {
	return trustedFile(path, executable, false)
}

// TrustedSystemOrUserFile accepts regular non-reparse files owned by the
// current user or trusted system principals (such as system-installed Node.js).
func TrustedSystemOrUserFile(path string, executable bool) bool {
	return trustedFile(path, executable, true)
}

func trustedFile(path string, _, allowSystem bool) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	if !TrustedDirectory(filepath.Dir(path)) {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 || strings.Contains(filepath.Base(path), ":") {
		return false
	}
	const readSecurity = 0x20000 | 0x80 // READ_CONTROL | FILE_READ_ATTRIBUTES
	f, err := OpenNoReparse(path, readSecurity, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return false
	}
	var handleInfo syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &handleInfo) != nil ||
		handleInfo.NumberOfLinks != 1 || handleInfo.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	return trustedACL(f, allowSystem)
}

// SafeMode reports whether info at path satisfies user ownership, non-reparse,
// and ACL checks.
func SafeMode(path string, info os.FileInfo, _ bool) bool {
	return secureObject(path, info, false)
}

// SafeFile verifies an already-opened handle is a single-link regular file
// without reparse points and with a user-trusted ACL.
func SafeFile(f *os.File, _ os.FileInfo, _ bool) bool {
	var data syscall.ByHandleFileInformation
	return syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &data) == nil &&
		data.NumberOfLinks == 1 && data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT == 0 && trustedACL(f, false)
}

// OpenNoReparse opens an existing file or directory while refusing reparse points.
func OpenNoReparse(path string, access, share uint32) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name, access, share, nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var data syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(h, &data) != nil || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = syscall.CloseHandle(h)
		return nil, ErrUnsafe
	}
	return os.NewFile(uintptr(h), path), nil
}

// ExecutionPath is unsupported on Windows; callers verify paths directly.
func ExecutionPath(_ *os.File) (string, error) { return "", ErrUnsafe }

func secureObject(path string, info os.FileInfo, ancestor bool) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 || strings.Contains(filepath.Base(path), ":") {
		return false
	}
	const readSecurity = 0x20000 | 0x80 // READ_CONTROL | FILE_READ_ATTRIBUTES
	f, err := OpenNoReparse(path, readSecurity, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return false
	}
	if !info.IsDir() {
		return info.Mode().IsRegular() && SafeFile(f, actual, false)
	}
	return trustedACL(f, ancestor)
}
