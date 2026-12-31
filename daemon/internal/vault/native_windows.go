package vault

import (
	"context"
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	credentialService = "ai.memoh.client.workspace"
	credTypeGeneric   = 1
)

var (
	modAdvapi32    = windows.NewLazySystemDLL("advapi32.dll")
	procCredDelete = modAdvapi32.NewProc("CredDeleteW")
)

// Serialize legacy credential deletions across processes and logon sessions
// for this user without reading or enumerating any credential material.
func withCredentialLock(ctx context.Context, change func() error) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	name, err := windows.UTF16PtrFromString(`Global\` + credentialService + "." + user.User.Sid.String())
	if err != nil {
		return ErrUnavailable
	}
	lock, err := windows.CreateMutexEx(nil, name, 0, windows.SYNCHRONIZE|windows.MUTEX_MODIFY_STATE)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return ErrUnavailable
	}
	defer func() { _ = windows.CloseHandle(lock) }()
	// The thread acquiring the mutex must also release it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	status, err := windows.WaitForSingleObject(lock, 5000)
	if err != nil || (status != windows.WAIT_OBJECT_0 && status != windows.WAIT_ABANDONED) {
		return ErrUnavailable
	}
	defer func() { _ = windows.ReleaseMutex(lock) }()
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	return change()
}

func windowsTargetName(key string) string {
	return credentialService + ":" + key
}

// purgeLegacyKey deletes the exact Windows Credential Manager target via
// CredDeleteW inside the user mutex without calling CredReadW or CredEnumerateW
// and without copying any secret blob into process memory.
func purgeLegacyKey(ctx context.Context, key string) (PurgeResult, error) {
	if !isHex64(key) {
		return PurgeResult{}, ErrInvalid
	}
	var removed bool
	err := withCredentialLock(ctx, func() error {
		var delErr error
		removed, delErr = deleteLegacyCredential(ctx, windowsTargetName(key))
		return delErr
	})
	if err != nil {
		return PurgeResult{}, err
	}
	return PurgeResult{Removed: removed}, nil
}

func deleteLegacyCredential(ctx context.Context, targetName string) (bool, error) {
	if ctx.Err() != nil || procCredDelete.Find() != nil {
		return false, ErrUnavailable
	}
	namePtr, err := windows.UTF16PtrFromString(targetName)
	if err != nil {
		return false, ErrInvalid
	}
	r1, _, callErr := procCredDelete.Call(
		uintptr(unsafe.Pointer(namePtr)), //nolint:gosec // G103: Win32 CredDeleteW ABI takes a UTF-16 target name pointer.
		uintptr(credTypeGeneric),
		0,
	)
	runtime.KeepAlive(namePtr)
	if r1 == 0 {
		if errors.Is(callErr, windows.ERROR_NOT_FOUND) {
			return false, nil
		}
		return false, ErrUnavailable
	}
	return true, nil
}
