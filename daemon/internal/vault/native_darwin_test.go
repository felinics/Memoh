package vault

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ebitengine/purego/objc"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestLocalKeychainQueriesAreNonInteractive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code int32
		want error
	}{
		{0, nil}, {duplicateItem, ErrExists}, {itemMissing, ErrNotFound}, {-25308, ErrUnavailable},
	} {
		got := withItem(t.Context(), "sample", func(k *keychainAPI, q objc.ID) error {
			checkAccount(t, k, q)
			return status(tc.code)
		})
		if !errors.Is(got, tc.want) {
			t.Fatalf("keychain status %d: %v", tc.code, got)
		}
	}
}

func checkAccount(t *testing.T, k *keychainAPI, q objc.ID) string {
	t.Helper()
	service := objc.Send[string](field(q, k.service), objc.RegisterName("UTF8String"))
	account := objc.Send[string](field(q, k.account), objc.RegisterName("UTF8String"))
	if service != credentialService || account == "" || field(q, k.class) != k.generic || field(q, k.syncAttr) != boolean(false) ||
		!objc.Send[bool](field(q, k.auth), objc.RegisterName("interactionNotAllowed")) {
		t.Fatal("wrong service or interactive keychain query")
	}
	return account
}

// Keep the real Foundation objects and LAContext. Replace only SecItem calls,
// so no operating system credentials are read, written or unlocked.
func stubKeychain(t *testing.T) map[string][]byte {
	t.Helper()
	actual, err := security()
	if err != nil {
		t.Fatal(err)
	}
	k := *actual
	items := map[string][]byte{}
	k.add = func(q objc.ID, _ *objc.ID) int32 {
		key := checkAccount(t, &k, q)
		if _, ok := items[key]; ok {
			return duplicateItem
		}
		data, e := copyData(field(q, k.value))
		if e != nil {
			t.Fatal(e)
		}
		items[key] = data
		return 0
	}
	k.find = func(q objc.ID, out *objc.ID) int32 {
		data, ok := items[checkAccount(t, &k, q)]
		if !ok {
			return itemMissing
		}
		if field(q, k.returnData) != boolean(true) {
			t.Fatal("expected a data query")
		}
		value := class("NSData").Send(objc.RegisterName("dataWithBytes:length:"), data, len(data))
		if field(q, k.returnRef) == boolean(true) {
			*out = class("NSMutableDictionary").Send(objc.RegisterName("new"))
			set(*out, k.value, value)
			set(*out, k.ref, class("NSData").Send(objc.RegisterName("dataWithBytes:length:"), []byte("ref"), 3))
		} else {
			*out = value.Send(objc.RegisterName("retain"))
		}
		return 0
	}
	k.remove = func(q objc.ID) int32 {
		list := field(q, k.matchList)
		if objc.Send[int](list, objc.RegisterName("count")) != 1 {
			t.Fatal("unpair must address a single item")
		}
		ref, e := copyData(list.Send(objc.RegisterName("objectAtIndex:"), 0))
		if e != nil || string(ref) != "ref" {
			t.Fatal("unpair lost the verified item reference")
		}
		delete(items, checkAccount(t, &k, q))
		return 0
	}
	original := security
	security = func() (*keychainAPI, error) { return &k, nil }
	t.Cleanup(func() { security = original })
	return items
}

func TestKeychainPairingLifecycle(t *testing.T) {
	items := stubKeychain(t)
	ctx := t.Context()
	if err := CheckAvailable(ctx); err != nil || len(items) != 0 {
		t.Fatal("preflight left a record", err)
	}
	target, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
	if err != nil {
		t.Fatal(err)
	}
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = target.Store(ctx, token); err != nil {
		t.Fatal(err)
	}
	if err = target.Store(ctx, token); !errors.Is(err, ErrExists) {
		t.Fatal("replaced an existing credential", err)
	}
	if got, e := target.Load(ctx); e != nil || got != token {
		t.Fatal("could not reopen pairing", e)
	}
	if err = target.Remove(ctx); err != nil || len(items) != 0 {
		t.Fatal("failed to remove the original credential", err)
	}
	if err = target.Remove(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing credential not distinguished", err)
	}
	for _, data := range [][]byte{[]byte("unrelated"), make([]byte, maxSecret+1)} {
		items[target.key] = data
		if err = target.Remove(ctx); !errors.Is(err, ErrInvalid) || !bytes.Equal(items[target.key], data) {
			t.Fatal("removed an unrelated keychain item", err)
		}
	}
}
