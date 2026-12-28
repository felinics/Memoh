package release

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// ExecutionPath cannot guarantee a stable executable name for an arbitrary
// Windows handle. Only OpenLocal holds the required sharing restrictions.
func ExecutionPath(_ *os.File) (string, error) { return "", errUnsafe }

func trustedParents(path string) bool {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || strings.Contains(path[2:], ":") {
		return false
	}
	root := volume + `\`
	name, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return false
	}
	kind, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetDriveTypeW").Call(uintptr(unsafe.Pointer(name)))
	if kind != 3 { // DRIVE_FIXED; no remote or removable installations.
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

func safeMode(path string, info os.FileInfo, _ bool) bool {
	return secureObject(path, info, false)
}

func secureObject(path string, info os.FileInfo, ancestor bool) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 || strings.Contains(filepath.Base(path), ":") {
		return false
	}
	const readSecurity = 0x20000 | 0x80 // READ_CONTROL | FILE_READ_ATTRIBUTES
	f, err := openHandle(path, readSecurity, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	actual, err := f.Stat()
	return err == nil && os.SameFile(info, actual) && trustedACL(f, ancestor)
}

func openHandle(path string, access, share uint32) (*os.File, error) {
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
		return nil, errUnsafe
	}
	return os.NewFile(uintptr(h), path), nil
}

func openRead(dir *os.Root, name string) (*os.File, error) {
	if name == floorFile {
		// A concurrent reader must not block the atomic floor replacement.
		return openHandle(filepath.Join(dir.Name(), name), syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_DELETE)
	}
	// Deny both write and delete sharing before hashing the first byte.
	return openHandle(filepath.Join(dir.Name(), name), syscall.GENERIC_READ, syscall.FILE_SHARE_READ)
}

func safeFile(f *os.File, _ os.FileInfo, _ bool) bool {
	var data syscall.ByHandleFileInformation
	return syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &data) == nil &&
		data.NumberOfLinks == 1 && data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT == 0 && trustedACL(f, false)
}

// StartCore holds the whole path against renames until CreateProcess has
// mapped the locked image. Do not keep directory handles while the child runs.
func StartCore(core *os.File, argv []string) (*os.Process, error) {
	for path := filepath.Dir(core.Name()); ; path = filepath.Dir(path) {
		dir, err := openHandle(path, 0x80, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE)
		if err != nil {
			return nil, errUnsafe
		}
		defer func() { _ = dir.Close() }()
		if path == filepath.Dir(path) {
			break
		}
	}
	info, err := core.Stat()
	actual, statErr := os.Lstat(core.Name())
	if err != nil || statErr != nil || !os.SameFile(info, actual) || !safeFile(core, info, true) {
		return nil, errUnsafe
	}
	return os.StartProcess(core.Name(), argv, &os.ProcAttr{Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}})
}

// Readers deny write sharing too, so a writer excludes all other lock holders.
func tryLock(dir *os.Root, shared bool) (*os.File, error) {
	path, err := syscall.UTF16PtrFromString(dir.Name())
	if err != nil {
		return nil, err
	}
	access := uint32(syscall.GENERIC_READ)
	if !shared {
		access |= syscall.GENERIC_WRITE
	}
	handle, err := syscall.CreateFile(path, access, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if errors.Is(err, syscall.Errno(32)) { // ERROR_SHARING_VIOLATION
		return nil, errBusy
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), dir.Name())
	info, err := f.Stat()
	if err != nil || !matches(dir, ".", info) {
		_ = f.Close()
		return nil, errUnsafe
	}
	return f, nil
}
