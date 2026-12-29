package release

import (
	"os"
	"syscall"
	"unsafe"
)

// These system DLLs are registered by syscall. GetSecurityInfo returns a
// single LocalFree allocation containing both the owner SID and the DACL.
var (
	securityInfo = syscall.NewLazyDLL("advapi32.dll").NewProc("GetSecurityInfo")
	getACE       = syscall.NewLazyDLL("advapi32.dll").NewProc("GetAce")
)

type aclHeader struct {
	Revision, Reserved byte
	Size, Count, Pad   uint16
}

type allowedACE struct {
	Kind, Flags byte
	Size        uint16
	Mask        uint32
	SIDStart    uint32
}

func trustedACL(f *os.File, ancestor bool) bool {
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	self, err := user.User.Sid.String()
	if err != nil {
		return false
	}
	var owner *syscall.SID
	var acl *aclHeader
	var descriptor syscall.Handle
	const fileObject, ownerAndDACL = 1, 1 | 4
	status, _, _ := securityInfo.Call(f.Fd(), fileObject, ownerAndDACL, uintptr(unsafe.Pointer(&owner)),
		0, uintptr(unsafe.Pointer(&acl)), 0, uintptr(unsafe.Pointer(&descriptor)))
	if status != 0 {
		return false
	}
	defer syscall.LocalFree(descriptor)
	if acl == nil || owner == nil {
		return false
	}
	principal, err := owner.String()
	if err != nil || (principal != self && !(ancestor && systemOwner(principal))) {
		return false
	}
	for i := range acl.Count {
		var ace *allowedACE
		ok, _, _ := getACE.Call(uintptr(unsafe.Pointer(acl)), uintptr(i), uintptr(unsafe.Pointer(&ace)))
		if ok == 0 || ace == nil || !trustedGrant(ace, self, ancestor) {
			return false
		}
	}
	return true
}

func systemOwner(sid string) bool {
	// Local System, built-in administrators and Windows TrustedInstaller.
	return sid == "S-1-5-18" || sid == "S-1-5-32-544" ||
		sid == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
}

func trustedGrant(ace *allowedACE, self string, ancestor bool) bool {
	const allow, deny, inheritOnly = 0, 1, 8
	if ace.Kind == deny || ace.Flags&inheritOnly != 0 {
		return true
	}
	if ace.Kind != allow || uintptr(ace.Size) < unsafe.Sizeof(*ace) {
		return false
	}
	// A shared ancestor may allow traversal or creating siblings, but not
	// deleting children, renaming itself, or changing its security or attributes.
	const readAndCreate = syscall.GENERIC_READ | syscall.GENERIC_EXECUTE | 0x1200af
	if ancestor && ace.Mask & ^uint32(readAndCreate) == 0 {
		return true
	}
	sid, err := (*syscall.SID)(unsafe.Pointer(&ace.SIDStart)).String()
	return err == nil && (sid == self || systemOwner(sid))
}
