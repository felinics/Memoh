package crypto_test

import (
	"bytes"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestDeriveSubkeyDomainSeparationAndValidation(t *testing.T) {
	t.Parallel()

	const master = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

	k1, err := crypto.DeriveSubkey(master, "domain.one.v1")
	if err != nil {
		t.Fatalf("DeriveSubkey(domain.one.v1): %v", err)
	}
	k1Again, err := crypto.DeriveSubkey(master, "domain.one.v1")
	if err != nil {
		t.Fatalf("DeriveSubkey(domain.one.v1) second call: %v", err)
	}
	k2, err := crypto.DeriveSubkey(master, "domain.two.v1")
	if err != nil {
		t.Fatalf("DeriveSubkey(domain.two.v1): %v", err)
	}
	kOtherMaster, err := crypto.DeriveSubkey(master+"-rotated", "domain.one.v1")
	if err != nil {
		t.Fatalf("DeriveSubkey(other master): %v", err)
	}

	if len(k1) != 32 || len(k2) != 32 {
		t.Fatalf("derived key lengths = (%d, %d), want (32, 32)", len(k1), len(k2))
	}
	if !bytes.Equal(k1, k1Again) {
		t.Fatal("DeriveSubkey must be deterministic for identical master and domain")
	}
	if bytes.Equal(k1, k2) {
		t.Fatal("DeriveSubkey must separate distinct domains")
	}
	if bytes.Equal(k1, kOtherMaster) {
		t.Fatal("DeriveSubkey must separate distinct master secrets")
	}
	if bytes.Equal(k1, []byte(master)[:32]) {
		t.Fatal("DeriveSubkey must never expose raw master secret bytes")
	}

	s1, err := crypto.DeriveSubkeyString(master, "domain.one.v1")
	if err != nil {
		t.Fatalf("DeriveSubkeyString(domain.one.v1): %v", err)
	}
	s2, err := crypto.DeriveSubkeyString(master, "domain.two.v1")
	if err != nil {
		t.Fatalf("DeriveSubkeyString(domain.two.v1): %v", err)
	}
	if len(s1) != 43 || s1 == s2 || s1 == master {
		t.Fatalf("unexpected derived strings: len=%d equal=%v", len(s1), s1 == s2)
	}
	if config.IsWeakDevSecret(s1) {
		t.Fatalf("derived subkey string %q unexpectedly flagged as weak", s1)
	}

	if _, err := crypto.DeriveSubkey("   ", "domain.one.v1"); err == nil {
		t.Fatal("expected error for empty master secret")
	}
	if _, err := crypto.DeriveSubkey(master, "  "); err == nil {
		t.Fatal("expected error for empty domain")
	}
	if _, err := crypto.DeriveSubkeyString("", "domain.one.v1"); err == nil {
		t.Fatal("expected error from DeriveSubkeyString for empty master secret")
	}
}
