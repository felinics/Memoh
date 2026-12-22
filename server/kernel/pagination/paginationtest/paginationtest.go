// Package paginationtest provides deterministic pagination cursor test helpers.
package paginationtest

import (
	"strings"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const defaultCursorSecret = "paginationtest-default-cursor-secret-32b!"

// NewSealer constructs a deterministic AEAD pagination.Sealer for tests.
// When secret is omitted or blank, a fixed 32+ byte test secret is used;
// passing more than one secret panics.
func NewSealer(secret ...string) *pagination.Sealer {
	if len(secret) > 1 {
		panic("paginationtest: NewSealer accepts at most one secret")
	}
	key := defaultCursorSecret
	if len(secret) == 1 && strings.TrimSpace(secret[0]) != "" {
		key = secret[0]
	}
	kr, err := kcrypto.NewKeyringFromSecret("v1", key, nil)
	if err != nil {
		panic("paginationtest: create cursor keyring: " + err.Error())
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		panic("paginationtest: create cursor sealer: " + err.Error())
	}
	return sealer
}
