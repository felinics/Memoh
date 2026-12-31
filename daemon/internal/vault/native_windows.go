package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unsafe"

	"github.com/danieljoos/wincred"
	"golang.org/x/sys/windows"
)

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = uint32(wincred.PersistLocalMachine)
)

var (
	modAdvapi32       = windows.NewLazySystemDLL("advapi32.dll")
	procCredEnumerate = modAdvapi32.NewProc("CredEnumerateW")
	procCredRead      = modAdvapi32.NewProc("CredReadW")
	procCredDelete    = modAdvapi32.NewProc("CredDeleteW")
	procCredFree      = modAdvapi32.NewProc("CredFree")
)

// nativeCredential matches the Win32 CREDENTIALW layout so metadata inspection
// never copies or dereferences CredentialBlob.
type nativeCredential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        windows.Filetime
	CredentialBlobSize uint32
	CredentialBlob     uintptr
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

// CredWrite replaces existing credentials. Serialize Memoh writers across
// processes and logon sessions for this user, including explicit unpairing.
// This lock cannot stop other programs running as the same Windows user.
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
	// The thread acquiring the mutex must also release it. An abandoned
	// lock is safe to acquire: each mutation re-reads the credential first.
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

func put(ctx context.Context, key string, secret []byte) error {
	return withCredentialLock(ctx, func() error {
		name := credentialService + ":" + key
		found, err := wincred.GetGenericCredential(name)
		if found != nil {
			clear(found.CredentialBlob)
			return ErrExists
		}
		if !errors.Is(err, wincred.ErrElementNotFound) || ctx.Err() != nil {
			return ErrUnavailable
		}
		// Persist across logons on this machine only, never in a roaming profile.
		entry := wincred.NewGenericCredential(name)
		entry.Persist = wincred.PersistLocalMachine
		entry.UserName = credentialService
		entry.CredentialBlob = append([]byte(key+"\n"), secret...)
		defer clear(entry.CredentialBlob)
		if entry.Write() != nil {
			return ErrUnavailable
		}
		return nil
	})
}

func readCredential(ctx context.Context, key string) (*wincred.GenericCredential, error) {
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	entry, err := wincred.GetGenericCredential(credentialService + ":" + key)
	if errors.Is(err, wincred.ErrElementNotFound) {
		return nil, ErrNotFound
	}
	if err != nil || entry == nil {
		return nil, ErrUnavailable
	}
	token, ok := windowsToken(key, entry)
	if !ok {
		clear(entry.CredentialBlob)
		return nil, ErrInvalid
	}
	entry.CredentialBlob = token
	return entry, nil
}

// Credential Manager targets can be renamed independently of their blobs.
// Verify the stored target before using or deleting an entry.
func windowsToken(key string, entry *wincred.GenericCredential) ([]byte, bool) {
	token, ok := bytes.CutPrefix(entry.CredentialBlob, []byte(key+"\n"))
	if !ok || entry.Persist != wincred.PersistLocalMachine || entry.UserName != credentialService ||
		entry.TargetName != credentialService+":"+key || !Valid(string(token)) {
		return nil, false
	}
	return token, true
}

func get(ctx context.Context, key string) ([]byte, error) {
	entry, err := readCredential(ctx, key)
	if err != nil {
		return nil, err
	}
	return entry.CredentialBlob, nil
}

func inspect(ctx context.Context) (Inventory, error) {
	var inv Inventory
	err := withCredentialLock(ctx, func() error {
		got, err := enumerateMetadata(ctx)
		if err != nil {
			return err
		}
		inv = got
		return nil
	})
	if err != nil {
		return Inventory{}, err
	}
	return inv, nil
}

func enumerateMetadata(ctx context.Context) (Inventory, error) {
	if ctx.Err() != nil || procCredEnumerate.Find() != nil || procCredFree.Find() != nil {
		return Inventory{}, ErrUnavailable
	}
	filterPtr, err := windows.UTF16PtrFromString(credentialService + ":*")
	if err != nil {
		return Inventory{}, ErrUnavailable
	}
	var (
		count uint32
		raw   **nativeCredential
	)
	r1, _, callErr := procCredEnumerate.Call(
		uintptr(unsafe.Pointer(filterPtr)), //nolint:gosec // G103: Win32 CredEnumerateW ABI takes a UTF-16 filter pointer.
		0,
		uintptr(unsafe.Pointer(&count)), //nolint:gosec // G103: Win32 CredEnumerateW ABI writes the entry count via out pointer.
		uintptr(unsafe.Pointer(&raw)),   //nolint:gosec // G103: Win32 CredEnumerateW ABI returns the allocated credential array pointer.
	)
	runtime.KeepAlive(filterPtr)
	if r1 == 0 {
		if errors.Is(callErr, windows.ERROR_NOT_FOUND) {
			return Inventory{}, nil
		}
		return Inventory{}, ErrUnavailable
	}
	if raw != nil {
		defer func() {
			_, _, _ = procCredFree.Call(uintptr(unsafe.Pointer(raw))) //nolint:gosec // G103: Win32 CredFree releases the native CredEnumerateW buffer.
		}()
	}
	creds := unsafe.Slice(raw, count) //nolint:gosec // G103: Win32 CredEnumerateW allocates a contiguous array of count pointers freed above.
	return collectNativeInventory(creds)
}

func collectNativeInventory(creds []*nativeCredential) (Inventory, error) {
	entries := make(map[string]Version)
	for _, cred := range creds {
		key, ver, ok, err := inspectNativeCredential(cred)
		if err != nil {
			return Inventory{}, err
		}
		if !ok {
			continue
		}
		entries[key] = ver
	}
	if len(entries) == 0 {
		return Inventory{}, nil
	}
	return Inventory{entries: entries}, nil
}

func inspectNativeCredential(cred *nativeCredential) (string, Version, bool, error) {
	if cred == nil || cred.Type != credTypeGeneric {
		return "", Version{}, false, nil
	}
	targetName := windows.UTF16PtrToString(cred.TargetName)
	key, ok := strings.CutPrefix(targetName, credentialService+":")
	if !ok || strings.HasPrefix(key, "probe-") || !isHex64(key) {
		return "", Version{}, false, nil
	}
	userName := windows.UTF16PtrToString(cred.UserName)
	if cred.Persist != credPersistLocalMachine || userName != credentialService {
		return "", Version{}, false, ErrUnavailable
	}
	return key, windowsVersion(targetName, cred.LastWritten, cred.Persist, userName), true, nil
}

func windowsVersion(targetName string, lastWritten windows.Filetime, persist uint32, userName string) Version {
	return Version{
		fingerprint: fmt.Sprintf("wincred:v1:%s:%d:%d:%d:%s",
			targetName, lastWritten.HighDateTime, lastWritten.LowDateTime, persist, userName),
	}
}

func remove(ctx context.Context, key string) error {
	return withCredentialLock(ctx, func() error {
		entry, err := readCredential(ctx, key)
		if err != nil {
			return err
		}
		clear(entry.CredentialBlob)
		if ctx.Err() != nil || entry.Delete() != nil {
			return ErrUnavailable
		}
		return nil
	})
}

func removeIfUnchanged(ctx context.Context, key string, expected Version) error {
	return withCredentialLock(ctx, func() error {
		if procCredRead.Find() != nil || procCredDelete.Find() != nil || procCredFree.Find() != nil {
			return ErrUnavailable
		}
		name := credentialService + ":" + key
		namePtr, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return ErrInvalid
		}
		var cred *nativeCredential
		r1, _, callErr := procCredRead.Call(
			uintptr(unsafe.Pointer(namePtr)), //nolint:gosec // G103: Win32 CredReadW ABI takes a UTF-16 target name pointer.
			uintptr(credTypeGeneric),
			0,
			uintptr(unsafe.Pointer(&cred)), //nolint:gosec // G103: Win32 CredReadW ABI writes the native credential pointer.
		)
		runtime.KeepAlive(namePtr)
		if r1 == 0 {
			if errors.Is(callErr, windows.ERROR_NOT_FOUND) {
				return nil
			}
			return ErrUnavailable
		}
		if cred == nil {
			return ErrUnavailable
		}
		defer func() {
			_, _, _ = procCredFree.Call(uintptr(unsafe.Pointer(cred))) //nolint:gosec // G103: Win32 CredFree releases the native CredReadW buffer.
		}()
		if err = matchNativeCredential(cred, name, expected); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		r1, _, callErr = procCredDelete.Call(
			uintptr(unsafe.Pointer(namePtr)), //nolint:gosec // G103: Win32 CredDeleteW ABI takes a UTF-16 target name pointer.
			uintptr(credTypeGeneric),
			0,
		)
		runtime.KeepAlive(namePtr)
		if r1 == 0 && !errors.Is(callErr, windows.ERROR_NOT_FOUND) {
			return ErrUnavailable
		}
		return nil
	})
}

func matchNativeCredential(cred *nativeCredential, name string, expected Version) error {
	targetName := windows.UTF16PtrToString(cred.TargetName)
	userName := windows.UTF16PtrToString(cred.UserName)
	if windowsVersion(targetName, cred.LastWritten, cred.Persist, userName) != expected {
		return ErrChanged
	}
	if cred.Type != credTypeGeneric || targetName != name || cred.Persist != credPersistLocalMachine || userName != credentialService {
		return ErrInvalid
	}
	return nil
}
