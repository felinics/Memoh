package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestPasswordHashAndVerify(t *testing.T) {
	t.Parallel()

	raw := "correct horse battery staple! "
	hash, err := domain.HashPassword(raw, domain.DefaultPasswordMinLength, domain.DefaultPasswordMaxLength)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=1$") {
		t.Fatalf("unexpected Argon2id PHC prefix: %q", hash)
	}
	if !domain.VerifyPassword(raw, hash) {
		t.Fatal("VerifyPassword returned false for valid password")
	}
	// Leading/trailing spaces are significant per NIST SP 800-63B.
	if domain.VerifyPassword(strings.TrimSpace(raw), hash) {
		t.Fatal("VerifyPassword unexpectedly matched trimmed password")
	}
	if domain.VerifyPassword("wrong-password-1234", hash) {
		t.Fatal("VerifyPassword unexpectedly matched wrong password")
	}

	// Fresh random salts produce distinct hashes for the same input.
	hash2, err := domain.HashPassword(raw, domain.DefaultPasswordMinLength, domain.DefaultPasswordMaxLength)
	if err != nil {
		t.Fatalf("second HashPassword failed: %v", err)
	}
	if hash == hash2 {
		t.Fatal("expected distinct random salts to produce different PHC strings")
	}
	if !domain.VerifyPassword(raw, hash2) {
		t.Fatal("VerifyPassword failed for second salted hash")
	}

	// Dummy hash check exercises constant-time fallback without panicking.
	domain.VerifyDummyPassword(raw)
	domain.VerifyDummyPassword("")
}

func TestValidatePasswordRejectsWeakAndControlInputs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		password string
		minLen   int
		maxLen   int
	}{
		{"too_short", "short123456", 12, 128},
		{"too_long", strings.Repeat("a", 129), 12, 128},
		{"nul_byte", "valid-password\x00with-nul", 12, 128},
		{"newline_control", "valid-password\nwith-lf", 12, 128},
		{"tab_control", "valid-password\twith-tab", 12, 128},
		{"invalid_utf8", "valid-pass\xff\xfe-1234", 12, 128},
	}
	for _, tc := range cases {
		err := domain.ValidatePassword(tc.password, tc.minLen, tc.maxLen)
		if err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
			continue
		}
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != public.CodeWeakPassword {
			t.Errorf("%s: got err=%v, want KindInvalidInput/%s", tc.name, err, public.CodeWeakPassword)
		}
	}

	// Unicode passphrase counted by runes passes cleanly.
	unicodePass := "αβγδεζηθικλμ"
	if err := domain.ValidatePassword(unicodePass, 12, 128); err != nil {
		t.Fatalf("expected 12-rune Unicode passphrase to pass: %v", err)
	}
}

func TestVerifyPasswordRejectsMalformedPHC(t *testing.T) {
	t.Parallel()

	malformed := []string{
		"",
		"not-a-phc",
		"$bcrypt$v=19$m=65536,t=3,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=18$m=65536,t=3,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=99999999,t=3,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=65536,t=0,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=65536,t=3,p=0$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=65536,t=3,p=1$short$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=65536,t=3,p=1$!!!$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	}
	for _, encoded := range malformed {
		if domain.VerifyPassword("correct horse battery staple", encoded) {
			t.Errorf("expected VerifyPassword to reject malformed hash %q", encoded)
		}
	}
}
