package crypto_test

import (
	"encoding/hex"
	"regexp"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

var reSingleWordBoundary = regexp.MustCompile(`^[0-9A-Za-z_]+$`)

func TestRandomBase62AndDigits(t *testing.T) {
	t.Parallel()

	if _, err := crypto.RandomBase62(0); err == nil {
		t.Fatal("expected error for RandomBase62(0)")
	}
	if _, err := crypto.RandomDigits(0); err == nil {
		t.Fatal("expected error for RandomDigits(0)")
	}

	seen := make(map[byte]bool)
	for range 64 {
		s, err := crypto.RandomBase62(48)
		if err != nil {
			t.Fatalf("RandomBase62(48) failed: %v", err)
		}
		if len(s) != 48 {
			t.Fatalf("len(RandomBase62(48)) = %d, want 48", len(s))
		}
		for i := range len(s) {
			b := s[i]
			isAlphaNum := (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
			if !isAlphaNum {
				t.Fatalf("unexpected non-base62 char %q in %q", b, s)
			}
			seen[b] = true
		}
	}
	// 64 * 48 = 3072 uniform draws across 62 symbols should cover nearly the full alphabet.
	if len(seen) < 55 {
		t.Fatalf("expected broad Base62 alphabet coverage across 3072 draws, got only %d distinct chars", len(seen))
	}

	digitFreq := make(map[byte]int, 10)
	for range 500 {
		otp, err := crypto.RandomDigits(6)
		if err != nil {
			t.Fatalf("RandomDigits(6) failed: %v", err)
		}
		if len(otp) != 6 {
			t.Fatalf("len(RandomDigits(6)) = %d, want 6 (%q)", len(otp), otp)
		}
		for i := range len(otp) {
			if otp[i] < '0' || otp[i] > '9' {
				t.Fatalf("non-digit %q in OTP %q", otp[i], otp)
			}
			digitFreq[otp[i]]++
		}
	}
	for d := byte('0'); d <= '9'; d++ {
		if digitFreq[d] < 150 {
			t.Fatalf("unexpectedly skewed digit frequency for %q: %d across 3000 draws", d, digitFreq[d])
		}
	}
}

func TestStructuredTokenFormatMutationAndWordBoundary(t *testing.T) {
	t.Parallel()

	for _, badPrefix := range []string{"", "_pat", "pat_", "org__pat", "org-pat", "org pat"} {
		if _, _, _, err := crypto.GenerateStructuredToken(badPrefix, 0); err == nil {
			t.Fatalf("expected invalid prefix %q to fail", badPrefix)
		}
	}
	if _, _, _, err := crypto.GenerateStructuredToken("org_pat", 12); err == nil {
		t.Fatal("expected randomLen < 16 to fail")
	}

	plaintext, displayPrefix, sum, err := crypto.GenerateStructuredToken("org_pat", 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken failed: %v", err)
	}
	if !reSingleWordBoundary.MatchString(plaintext) {
		t.Fatalf("token %q violates double-click word-boundary rule ([0-9A-Za-z_]+)", plaintext)
	}
	if !strings.HasPrefix(plaintext, displayPrefix) || len(displayPrefix) != len("org_pat_")+6 {
		t.Fatalf("unexpected displayPrefix %q for token %q", displayPrefix, plaintext)
	}
	if gotHex := hex.EncodeToString(sum[:]); gotHex != crypto.SHA256Hex(plaintext) {
		t.Fatalf("sha256 mismatch: %s vs %s", gotHex, crypto.SHA256Hex(plaintext))
	}

	gotPrefix, ok := crypto.VerifyStructuredTokenCRC32(plaintext)
	if !ok || gotPrefix != "org_pat" {
		t.Fatalf("VerifyStructuredTokenCRC32(%q) = (%q, %v), want (org_pat, true)", plaintext, gotPrefix, ok)
	}

	// Mutating ANY single character across the entire token must fail offline CRC32 or syntax check 100% of the time.
	rawBytes := []byte(plaintext)
	for idx, orig := range rawBytes {
		replacement := byte('A')
		if orig == 'A' {
			replacement = 'B'
		}
		mutated := make([]byte, len(rawBytes))
		copy(mutated, rawBytes)
		mutated[idx] = replacement

		if pfx, valid := crypto.VerifyStructuredTokenCRC32(string(mutated)); valid && pfx == "org_pat" {
			t.Fatalf("single-char mutation at index %d (%q -> %q) unexpectedly passed CRC32 check", idx, plaintext, string(mutated))
		}
	}

	for _, malformed := range []string{
		"",
		"nounderscore",
		"_abcd12345678901234567890",
		"pat_short12345",
		"pat_12345678901234567890-123456",
	} {
		if _, valid := crypto.VerifyStructuredTokenCRC32(malformed); valid {
			t.Fatalf("expected malformed token %q to fail verification", malformed)
		}
	}
}

func TestHashingAndConstantTimeHelpers(t *testing.T) {
	t.Parallel()

	pepper := []byte("pepper-secret-key-32-bytes-long!")
	mac1 := crypto.HMACSHA256(pepper, "email:alice@example.com")
	mac2 := crypto.HMACSHA256(pepper, "email:alice@example.com")
	macOther := crypto.HMACSHA256(pepper, "email:bob@example.com")

	if len(mac1) != 32 {
		t.Fatalf("len(HMACSHA256) = %d, want 32", len(mac1))
	}
	if !crypto.ConstantTimeEqual(mac1, mac2) {
		t.Fatal("expected identical HMAC digests to compare equal")
	}
	if crypto.ConstantTimeEqual(mac1, macOther) {
		t.Fatal("expected distinct HMAC digests to compare unequal")
	}
	if crypto.ConstantTimeEqual(mac1, mac1[:16]) {
		t.Fatal("expected different-length slices to compare unequal")
	}

	macBytes := crypto.HMACSHA256Bytes(pepper, []byte("email:alice@example.com"))
	if !crypto.ConstantTimeEqual(mac1, macBytes) {
		t.Fatal("expected HMACSHA256Bytes to match HMACSHA256 for identical payload")
	}

	// Verify RFC 4231 Test Case 2 (key = "Jefe", data = "what do ya want for nothing?")
	// and binary payload support including NUL and high bytes.
	rfcMac := crypto.HMACSHA256Bytes([]byte("Jefe"), []byte("what do ya want for nothing?"))
	const wantRFCHex = "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
	if gotHex := hex.EncodeToString(rfcMac); gotHex != wantRFCHex {
		t.Fatalf("RFC 4231 HMACSHA256Bytes = %s, want %s", gotHex, wantRFCHex)
	}

	binA := crypto.HMACSHA256Bytes(pepper, []byte{0x00, 0x01, 0xfe, 0xff})
	binB := crypto.HMACSHA256Bytes(pepper, []byte{0x00, 0x01, 0xfe, 0x00})
	if len(binA) != 32 || crypto.ConstantTimeEqual(binA, binB) {
		t.Fatal("expected distinct 32-byte digests for distinct binary payloads")
	}
	if emptyMac := crypto.HMACSHA256Bytes(pepper, nil); len(emptyMac) != 32 {
		t.Fatalf("len(HMACSHA256Bytes(nil)) = %d, want 32", len(emptyMac))
	}
}
