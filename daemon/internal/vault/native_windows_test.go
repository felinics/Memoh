package vault

import (
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"github.com/danieljoos/wincred"
	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// Only use a fresh test target with synthetic data. Never enumerate the vault
// or access a real pairing, even on a developer's interactive desktop.
func TestWindowsExclusivePairing(t *testing.T) {
	target := Target{key: "test-" + rand.Text()}
	ctx := t.Context()
	if _, err := target.Load(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatal("test target is not empty", err)
	}
	type result struct {
		token string
		err   error
	}
	attempts := make(chan result, 2)
	for range cap(attempts) {
		token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
		if err != nil {
			t.Fatal(err)
		}
		go func() { attempts <- result{token, target.Store(ctx, token)} }()
	}
	winner, other := <-attempts, <-attempts
	if winner.err != nil {
		winner, other = other, winner
	}
	if winner.err != nil {
		t.Fatal("neither setup succeeded", winner.err, other.err)
	}
	defer func() {
		if err := target.Remove(ctx); err != nil && !errors.Is(err, ErrNotFound) {
			t.Error("test credential cleanup", err)
		}
	}()
	if !errors.Is(other.err, ErrExists) {
		t.Fatal("expected exactly one winner", other.err)
	}
	if got, err := target.Load(ctx); err != nil || got != winner.token {
		t.Fatal("lost original pairing", err)
	}
	if err := target.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Load(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatal("entry remained after unpairing", err)
	}
}

func TestWindowsRejectsMisplacedCredentials(t *testing.T) {
	const key = "sample"
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*wincred.GenericCredential)
	}{
		{"other target", func(c *wincred.GenericCredential) { c.TargetName += "-other" }},
		{"other application", func(c *wincred.GenericCredential) { c.UserName = "other" }},
		{"session only", func(c *wincred.GenericCredential) { c.Persist = wincred.PersistSession }},
		{"roaming", func(c *wincred.GenericCredential) { c.Persist = wincred.PersistEnterprise }},
		{"copied blob", func(c *wincred.GenericCredential) { c.CredentialBlob = []byte("other\n" + token) }},
		{"truncated", func(c *wincred.GenericCredential) { c.CredentialBlob = []byte(key + "\nmc_wk_invalid") }},
		{"oversized", func(c *wincred.GenericCredential) { c.CredentialBlob = make([]byte, 4096) }},
	} {
		entry := wincred.NewGenericCredential(credentialService + ":" + key)
		entry.UserName = credentialService
		entry.CredentialBlob = []byte(key + "\n" + token)
		tc.change(entry)
		if _, ok := windowsToken(key, entry); ok {
			t.Error("accepted", tc.name)
		}
	}
}

func TestWindowsNativeMetadataInspectionAndMatch(t *testing.T) {
	first, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2nce")
	if err != nil {
		t.Fatal(err)
	}

	makeNative := func(targetName, userName string, credType, persist, high, low uint32) *nativeCredential {
		tPtr, ptrErr := windows.UTF16PtrFromString(targetName)
		if ptrErr != nil {
			t.Fatal(ptrErr)
		}
		uPtr, ptrErr := windows.UTF16PtrFromString(userName)
		if ptrErr != nil {
			t.Fatal(ptrErr)
		}
		// Use a non-zero synthetic blob address to verify metadata inspection never dereferences it.
		return &nativeCredential{
			Type:               credType,
			TargetName:         tPtr,
			LastWritten:        windows.Filetime{HighDateTime: high, LowDateTime: low},
			CredentialBlobSize: 64,
			CredentialBlob:     uintptr(0xdeadbeef),
			Persist:            persist,
			UserName:           uPtr,
		}
	}

	firstCred := makeNative(credentialService+":"+first.key, credentialService, credTypeGeneric, credPersistLocalMachine, 10, 20)
	probeCred := makeNative(credentialService+":probe-123", credentialService, credTypeGeneric, credPersistLocalMachine, 1, 2)
	nonHexCred := makeNative(credentialService+":"+strings.ToUpper(first.key), credentialService, credTypeGeneric, credPersistLocalMachine, 1, 2)
	nonGeneric := makeNative(credentialService+":"+second.key, credentialService, 2, credPersistLocalMachine, 1, 2)

	inv, err := collectNativeInventory([]*nativeCredential{nil, firstCred, probeCred, nonHexCred, nonGeneric})
	if err != nil || inv.Count() != 1 {
		t.Fatalf("collectNativeInventory = (%d, %v); want (1, nil)", inv.Count(), err)
	}
	ver, ok := inv.Lookup(first)
	if !ok || ver == (Version{}) {
		t.Fatalf("Lookup(first) = (%+v, %t); want non-empty, true", ver, ok)
	}
	if _, ok = inv.Lookup(second); ok {
		t.Fatal("non-generic credential was included in inventory")
	}

	if err = matchNativeCredential(firstCred, credentialService+":"+first.key, ver); err != nil {
		t.Fatalf("matchNativeCredential(unchanged) = %v; want nil", err)
	}
	updated := makeNative(credentialService+":"+first.key, credentialService, credTypeGeneric, credPersistLocalMachine, 10, 21)
	if err = matchNativeCredential(updated, credentialService+":"+first.key, ver); !errors.Is(err, ErrChanged) {
		t.Fatalf("matchNativeCredential(changed LastWritten) = %v; want ErrChanged", err)
	}

	for _, tc := range []struct {
		name string
		cred *nativeCredential
	}{
		{"wrong persist", makeNative(credentialService+":"+second.key, credentialService, credTypeGeneric, uint32(wincred.PersistSession), 1, 2)},
		{"wrong username", makeNative(credentialService+":"+second.key, "other-app", credTypeGeneric, credPersistLocalMachine, 1, 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, invErr := collectNativeInventory([]*nativeCredential{tc.cred}); !errors.Is(invErr, ErrUnavailable) {
				t.Fatalf("collectNativeInventory(%s) = %v; want ErrUnavailable", tc.name, invErr)
			}
			if matchErr := matchNativeCredential(tc.cred, credentialService+":"+second.key, ver); !errors.Is(matchErr, ErrChanged) {
				t.Fatalf("matchNativeCredential(%s) = %v; want ErrChanged", tc.name, matchErr)
			}
		})
	}
}
