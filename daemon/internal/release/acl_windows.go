package release

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func trustedACL(f *os.File, ancestor bool) bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	self := user.User.Sid
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	return trustedDescriptor(sd, self, ancestor)
}

func trustedDescriptor(sd *windows.SECURITY_DESCRIPTOR, self *windows.SID, ancestor bool) bool {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	if !owner.Equals(self) && (!ancestor || !systemOwner(owner)) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	for i := range uint32(acl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace == nil || !trustedGrant(ace, self, ancestor) {
			return false
		}
	}
	return true
}

func systemOwner(sid *windows.SID) bool {
	// Local System, built-in administrators and Windows TrustedInstaller.
	return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		sid.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
}

func trustedGrant(ace *windows.ACCESS_ALLOWED_ACE, self *windows.SID, ancestor bool) bool {
	if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
		return true
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || uintptr(ace.Header.AceSize) < unsafe.Sizeof(*ace) {
		return false
	}
	// Only shared ancestors may grant creation of siblings. Never grant
	// deletion of children, renames, attribute writes or security changes.
	const read = windows.GENERIC_READ | windows.GENERIC_EXECUTE | windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE
	if ancestor && ace.Mask & ^windows.ACCESS_MASK(read|windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA) == 0 {
		return true
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)) //nolint:gosec // G103: the validated Windows access-allowed ACE embeds a variable-length SID at SidStart.
	return sid.Equals(self) || systemOwner(sid)
}
