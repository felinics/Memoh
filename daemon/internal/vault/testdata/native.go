// Go build overlay for signed client tests only. Separate processes share a
// private directory of ciphertexts and a per-test key, never the OS vault.
package vault

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func testItem(ctx context.Context, key string) (*crypto.Keyring, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	dir := os.Getenv("TEST_VAULT_DIR")
	ring, err := crypto.NewKeyringFromSecret("test", os.Getenv("TEST_VAULT_KEY"), nil)
	if err != nil || !filepath.IsAbs(dir) {
		return nil, "", ErrUnavailable
	}
	// Target already supplies a hexadecimal digest, never the raw origin.
	if key != "" && !filepath.IsLocal(key) {
		return nil, "", ErrInvalid
	}
	return ring, filepath.Join(dir, key), nil
}

func available(ctx context.Context) error {
	_, _, err := testItem(ctx, "")
	return err
}

func put(ctx context.Context, key string, secret []byte) error {
	ring, path, err := testItem(ctx, key)
	if err != nil {
		return err
	}
	sealed, err := ring.Encrypt("test-vault", secret, key)
	if err != nil {
		return ErrInvalid
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrExists
	}
	if err != nil {
		return ErrUnavailable
	}
	return errors.Join(json.MarshalWrite(out, sealed), out.Close())
}

func get(ctx context.Context, key string) ([]byte, error) {
	ring, path, err := testItem(ctx, key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	var sealed crypto.SealedEnvelope
	if json.Unmarshal(data, &sealed) != nil {
		return nil, ErrInvalid
	}
	return ring.Decrypt("test-vault", sealed, key)
}

func remove(ctx context.Context, key string) error {
	_, path, err := testItem(ctx, key)
	if err != nil {
		return err
	}
	if err = os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	}
	return err
}
