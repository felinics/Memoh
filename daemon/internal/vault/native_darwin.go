package vault

import (
	"context"
	"runtime"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

const (
	itemMissing   = -25300
	duplicateItem = -25299
)

var security = sync.OnceValues(loadSecurity)

// The signed client is built without cgo. Foundation objects used here bridge
// directly to the corresponding Core Foundation types accepted by SecItem.
type keychainAPI struct {
	add, find                         func(objc.ID, *objc.ID) int32
	remove                            func(objc.ID) int32
	class, generic, service, account  objc.ID
	value, returnData, auth, syncAttr objc.ID
	returnRef, ref, matchList         objc.ID
}

func loadSecurity() (*keychainAPI, error) {
	const path = "/System/Library/Frameworks/"
	const flags = purego.RTLD_NOW | purego.RTLD_LOCAL
	if _, err := purego.Dlopen(path+"LocalAuthentication.framework/LocalAuthentication", flags); err != nil {
		return nil, ErrUnavailable
	}
	sec, err := purego.Dlopen(path+"Security.framework/Security", flags)
	if err != nil {
		return nil, ErrUnavailable
	}
	k := new(keychainAPI)
	for name, dst := range map[string]any{"SecItemAdd": &k.add, "SecItemCopyMatching": &k.find, "SecItemDelete": &k.remove} {
		fn, e := purego.Dlsym(sec, name)
		if e != nil {
			return nil, ErrUnavailable
		}
		purego.RegisterFunc(dst, fn)
	}
	// Each exported kSec constant is a global CFStringRef, not a function.
	addr, err := purego.Dlsym(purego.RTLD_DEFAULT, "dlsym")
	if err != nil {
		return nil, ErrUnavailable
	}
	var lookup func(uintptr, string) *objc.ID
	purego.RegisterFunc(&lookup, addr)
	for name, dst := range map[string]*objc.ID{
		"kSecClass": &k.class, "kSecClassGenericPassword": &k.generic,
		"kSecAttrService": &k.service, "kSecAttrAccount": &k.account,
		"kSecValueData": &k.value, "kSecReturnData": &k.returnData,
		"kSecUseAuthenticationContext": &k.auth, "kSecAttrSynchronizable": &k.syncAttr,
		"kSecReturnPersistentRef": &k.returnRef, "kSecValuePersistentRef": &k.ref, "kSecMatchItemList": &k.matchList,
	} {
		ref := lookup(sec, name)
		if ref == nil || *ref == 0 {
			return nil, ErrUnavailable
		}
		*dst = *ref
	}
	return k, nil
}

func class(name string) objc.ID { return objc.ID(objc.GetClass(name)) }
func text(s string) objc.ID {
	return class("NSString").Send(objc.RegisterName("stringWithUTF8String:"), s)
}

func boolean(v bool) objc.ID       { return class("NSNumber").Send(objc.RegisterName("numberWithBool:"), v) }
func field(q, key objc.ID) objc.ID { return q.Send(objc.RegisterName("objectForKey:"), key) }
func set(q, key, value objc.ID)    { q.Send(objc.RegisterName("setObject:forKey:"), value, key) }

func status(code int32) error {
	switch code {
	case 0:
		return nil
	case itemMissing:
		return ErrNotFound
	case duplicateItem:
		return ErrExists
	default:
		return ErrUnavailable
	}
}

// Keep the pool and the non-interactive authentication context local to one
// operation. These calls must not prompt a user on behalf of a LaunchAgent.
func withItem(ctx context.Context, key string, call func(*keychainAPI, objc.ID) error) error {
	if ctx.Err() != nil || key == "" {
		return ErrUnavailable
	}
	k, err := security()
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := class("NSAutoreleasePool").Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	auth := class("LAContext").Send(objc.RegisterName("new"))
	if auth == 0 {
		return ErrUnavailable
	}
	defer auth.Send(objc.RegisterName("release"))
	auth.Send(objc.RegisterName("setInteractionNotAllowed:"), true)
	q := class("NSMutableDictionary").Send(objc.RegisterName("dictionary"))
	set(q, k.class, k.generic)
	set(q, k.service, text(credentialService))
	set(q, k.account, text(key))
	set(q, k.auth, auth)
	set(q, k.syncAttr, boolean(false))
	return call(k, q)
}

func put(ctx context.Context, key string, secret []byte) error {
	return withItem(ctx, key, func(k *keychainAPI, q objc.ID) error {
		data := class("NSData").Send(objc.RegisterName("dataWithBytes:length:"), secret, len(secret))
		if data == 0 {
			return ErrUnavailable
		}
		set(q, k.value, data)
		return status(k.add(q, nil)) // Never update a competing setup's item.
	})
}

func copyData(data objc.ID) ([]byte, error) {
	n := objc.Send[int](data, objc.RegisterName("length"))
	if n < 1 || n > maxSecret {
		return nil, ErrInvalid
	}
	buf := make([]byte, n)
	data.Send(objc.RegisterName("getBytes:length:"), buf, n)
	return buf, nil
}

func get(ctx context.Context, key string) ([]byte, error) {
	var data []byte
	err := withItem(ctx, key, func(k *keychainAPI, q objc.ID) error {
		set(q, k.returnData, boolean(true))
		var item objc.ID
		if err := status(k.find(q, &item)); err != nil {
			return err
		}
		defer item.Send(objc.RegisterName("release"))
		var err error
		data, err = copyData(item)
		return err
	})
	return data, err
}

func remove(ctx context.Context, key string) error {
	return withItem(ctx, key, func(k *keychainAPI, q objc.ID) error {
		// SecItemDelete otherwise removes all matches. Fetch the data and its
		// persistent reference together, then delete only the verified item.
		search := q.Send(objc.RegisterName("mutableCopy"))
		defer search.Send(objc.RegisterName("release"))
		set(search, k.returnData, boolean(true))
		set(search, k.returnRef, boolean(true))
		var item objc.ID
		if err := status(k.find(search, &item)); err != nil {
			return err
		}
		defer item.Send(objc.RegisterName("release"))
		data, err := copyData(field(item, k.value))
		defer clear(data)
		ref := field(item, k.ref)
		if err != nil || !Valid(string(data)) || ref == 0 {
			return ErrInvalid
		}
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		set(q, k.matchList, class("NSArray").Send(objc.RegisterName("arrayWithObject:"), ref))
		return status(k.remove(q))
	})
}
