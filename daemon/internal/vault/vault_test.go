package vault

import (
	"errors"
	"runtime"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestPairingBindsWorkspaceAndConnector(t *testing.T) {
	t.Parallel()
	const origin = "https://connector.example"
	const id = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	first, err := NewTarget(origin, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		server, workspace string
		valid             bool
	}{
		{"https://other.example", id, true},
		{origin, "wks_01j9bjq7rkf0tbgt3a5c7w2nce", true},
		{origin, "usr_01j9bjq7rkf0tbgt3a5c7w2ncd", false},
		{origin, "wks_00000000000000000000000000", false},
		{"", id, false},
	} {
		other, e := NewTarget(tc.server, tc.workspace)
		if (e == nil) != tc.valid || other == first {
			t.Error("invalid pairing scope")
		}
	}
}

func TestInvalidTargetAndTokenRejectedBeforeStorage(t *testing.T) {
	// Point storage env vars at an invalid path so any premature filesystem
	// access surfaces as ErrUnavailable rather than ErrInvalid.
	t.Setenv("HOME", "relative/home")
	if runtime.GOOS == "linux" {
		t.Setenv("XDG_STATE_HOME", "relative/state")
	}

	ctx := t.Context()
	validToken, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !Valid(validToken) {
		t.Fatal("rejected valid workspace credential token")
	}

	enrollmentToken, _, _, err := crypto.GenerateStructuredToken("mc_enr_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	otherKindToken, _, _, err := crypto.GenerateStructuredToken("org_pat", 0)
	if err != nil {
		t.Fatal(err)
	}
	oversizedToken, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", maxSecret)
	if err != nil {
		t.Fatal(err)
	}

	target, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"empty", ""},
		{"enrollment-code", enrollmentToken},
		{"other-token-kind", otherKindToken},
		{"bad-checksum", "mc_wk_invalid"},
		{"oversized", oversizedToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if Valid(tc.token) {
				t.Fatalf("Valid accepted %s token", tc.name)
			}
			if storeErr := target.Store(ctx, tc.token); !errors.Is(storeErr, ErrInvalid) {
				t.Fatalf("Store(%s) = %v; want ErrInvalid", tc.name, storeErr)
			}
		})
	}

	var emptyTarget Target
	if storeErr := emptyTarget.Store(ctx, validToken); !errors.Is(storeErr, ErrInvalid) {
		t.Fatalf("empty Target.Store = %v; want ErrInvalid", storeErr)
	}
	if _, loadErr := emptyTarget.Load(ctx); !errors.Is(loadErr, ErrInvalid) {
		t.Fatalf("empty Target.Load = %v; want ErrInvalid", loadErr)
	}
	if removeErr := emptyTarget.Remove(ctx); !errors.Is(removeErr, ErrInvalid) {
		t.Fatalf("empty Target.Remove = %v; want ErrInvalid", removeErr)
	}
	if removeErr := emptyTarget.RemoveIfUnchanged(ctx, Version{fingerprint: "v"}); !errors.Is(removeErr, ErrInvalid) {
		t.Fatalf("empty Target.RemoveIfUnchanged = %v; want ErrInvalid", removeErr)
	}
	if removeErr := target.RemoveIfUnchanged(ctx, Version{}); !errors.Is(removeErr, ErrInvalid) {
		t.Fatalf("zero Version Target.RemoveIfUnchanged = %v; want ErrInvalid", removeErr)
	}

	var emptyInv Inventory
	if emptyInv.Count() != 0 {
		t.Fatalf("empty Inventory.Count() = %d; want 0", emptyInv.Count())
	}
	if ver, ok := emptyInv.Lookup(target); ok || ver != (Version{}) {
		t.Fatalf("empty Inventory.Lookup(target) = (%+v, %t); want zero, false", ver, ok)
	}
	if ver, ok := emptyInv.Lookup(emptyTarget); ok || ver != (Version{}) {
		t.Fatalf("empty Inventory.Lookup(empty) = (%+v, %t); want zero, false", ver, ok)
	}
}
