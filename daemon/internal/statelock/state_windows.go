package statelock

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func statePath(dir string, _ os.FileInfo) string { return dir }

// PrivateToUser refuses links and directories shared with other users. Files in a Windows
// user profile normally grant access to the owner, SYSTEM and administrators.
func PrivateToUser(path string, info os.FileInfo) bool {
	if !info.IsDir() && !singleFile(path) {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	for i := range uint32(acl.AceCount) {
		var entry *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &entry) != nil || !privateEntry(entry, owner) {
			return false
		}
	}
	return true
}

func privateEntry(entry *windows.ACCESS_ALLOWED_ACE, owner *windows.SID) bool {
	if entry == nil {
		return false
	}
	switch entry.Header.AceType {
	case windows.ACCESS_DENIED_ACE_TYPE:
		return true
	case windows.ACCESS_ALLOWED_ACE_TYPE:
		const sidStart = unsafe.Offsetof(entry.SidStart)
		if uintptr(entry.Header.AceSize) < sidStart+8 {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&entry.SidStart)) //nolint:gosec // G103: GetAce supplies the inline SID after the fixed access-allowed fields.
		if !sid.IsValid() || int(sidStart)+sid.Len() != int(entry.Header.AceSize) {
			return false
		}
		return sid.Equals(owner) || sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
	default:
		return false
	}
}

func singleFile(path string) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(handle, &info) == nil && info.NumberOfLinks == 1 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}
