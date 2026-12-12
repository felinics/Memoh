package iamtest

import (
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// NewTestCursorSealer returns a deterministic AEAD pagination Sealer for IAM unit tests.
func NewTestCursorSealer() *pagination.Sealer {
	kr, err := crypto.NewKeyringFromSecret("v1", "iam-unit-test-pagination-cursor-key-32bytes!", nil)
	if err != nil {
		panic(err)
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		panic(err)
	}
	return sealer
}
