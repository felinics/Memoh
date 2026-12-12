package notiftest

import (
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// NewTestCursorSealer returns a deterministic AEAD pagination Sealer for notifications unit tests.
func NewTestCursorSealer() *pagination.Sealer {
	kr, err := crypto.NewKeyringFromSecret("v1", "notif-unit-test-pagination-cursor-key-32b!", nil)
	if err != nil {
		panic(err)
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		panic(err)
	}
	return sealer
}
