package filesystem

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const nonblock = 0

// Use the checked directory handles for both names. Resolving strings again
// relative to the project root could follow a newly installed junction.
func renamePinned(from *os.File, src string, to *os.File, dst string, exclusive bool) error {
	name, err := windows.NewNTUnicodeString(src)
	if err != nil {
		return err
	}
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(from.Fd()), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var h windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, windows.SYNCHRONIZE|windows.DELETE|windows.FILE_READ_ATTRIBUTES, &attrs, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return fileError(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fs.ErrPermission
	}
	// FILE_RENAME_INFORMATION carries only the final component, in UTF-16.
	var rename struct {
		replace byte
		root    windows.Handle
		length  uint32
		name    [windows.MAX_PATH]uint16
	}
	target, err := windows.NewNTUnicodeString(dst)
	if err != nil || len(target.Slice()) > len(rename.name) {
		return fs.ErrInvalid
	}
	// Leave ReplaceIfExists clear for Move. The kernel checks for a collision
	// in the rename itself, not in a racy preflight lookup.
	if !exclusive {
		rename.replace = windows.FILE_RENAME_REPLACE_IF_EXISTS
	}
	rename.root = windows.Handle(to.Fd())
	rename.length = uint32(target.Length)
	copy(rename.name[:], target.Slice())
	return fileError(windows.NtSetInformationFile(h, &status, &rename.replace, uint32(unsafe.Sizeof(rename)), windows.FileRenameInformation))
}

func fileError(err error) error {
	if status, ok := errors.AsType[windows.NTStatus](err); ok {
		return status.Errno()
	}
	return err
}

func fileIdentity(file *os.File, _ os.FileInfo) (string, bool) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	runtime.KeepAlive(file)
	if err != nil || info.NumberOfLinks != 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", false
	}
	return fmt.Sprintf("%x:%x:%x:%x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow, info.CreationTime.Nanoseconds()), true
}
