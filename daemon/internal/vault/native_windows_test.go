package vault

import (
	"crypto/rand"
	"errors"
	"testing"

	"github.com/danieljoos/wincred"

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
