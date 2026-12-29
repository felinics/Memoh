package vault

import (
	"bytes"
	"context"
	"errors"
	"runtime"

	"github.com/danieljoos/wincred"
	"golang.org/x/sys/windows"
)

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
