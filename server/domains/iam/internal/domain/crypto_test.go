package domain_test

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestTOTPCryptoKeyringRotationAndLegacyFallback(t *testing.T) {
	t.Parallel()

	keyV1 := "0123456789abcdef0123456789abcdef-secret-v1"
	keyV2 := "fedcba9876543210fedcba9876543210-secret-v2"
	userID := public.NewUserID()
	secret, otpauthURI, err := domain.GenerateTOTPSecret("Memoh", "alice@example.com")
	if err != nil || secret == "" || otpauthURI == "" {
		t.Fatalf("GenerateTOTPSecret failed: secret=%q uri=%q err=%v", secret, otpauthURI, err)
	}

	krV1, err := crypto.NewKeyringFromSecret("v1", keyV1, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(v1): %v", err)
	}

	// Nil keyring fails closed on encrypt and decrypt without legacy keys.
	if _, encErr := domain.EncryptTOTPSecret(nil, userID, secret); encErr == nil {
		t.Fatal("expected nil keyring EncryptTOTPSecret to fail")
	}
	if _, decErr := domain.DecryptTOTPSecret(nil, userID, []byte("anything")); decErr == nil {
		t.Fatal("expected nil keyring DecryptTOTPSecret without legacy keys to fail")
	}

	// 1. Keyring round-trip emits versioned SealedEnvelope JSON.
	ctV1, err := domain.EncryptTOTPSecret(krV1, userID, secret)
	if err != nil {
		t.Fatalf("EncryptTOTPSecret(v1) failed: %v", err)
	}
	var envV1 crypto.SealedEnvelope
	if unmarshalErr := json.Unmarshal(ctV1, &envV1); unmarshalErr != nil || envV1.V != 1 || envV1.Kid != "v1" || envV1.CT == "" {
		t.Fatalf("expected SealedEnvelope JSON with v=1 kid=v1, got env=%+v err=%v", envV1, unmarshalErr)
	}
	decrypted, err := domain.DecryptTOTPSecret(krV1, userID, ctV1)
	if err != nil || secret != decrypted {
		t.Fatalf("DecryptTOTPSecret(v1) = (%q, %v), want %q", decrypted, err, secret)
	}

	// Wrong user AAD must fail decryption.
	if _, decErr := domain.DecryptTOTPSecret(krV1, public.NewUserID(), ctV1); decErr == nil {
		t.Fatal("expected wrong user AAD to fail decryption")
	}

	// 2. Key rotation: v2 keyring with previous={"v1": keyV1} decrypts v1 rows and seals new rows under v2.
	krV2, err := crypto.NewKeyringFromSecret("v2", keyV2, map[string]string{"v1": keyV1})
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(v2): %v", err)
	}
	rotatedDecrypted, err := domain.DecryptTOTPSecret(krV2, userID, ctV1)
	if err != nil || rotatedDecrypted != secret {
		t.Fatalf("DecryptTOTPSecret(v2 reading v1) = (%q, %v), want %q", rotatedDecrypted, err, secret)
	}
	ctV2, err := domain.EncryptTOTPSecret(krV2, userID, secret)
	if err != nil {
		t.Fatalf("EncryptTOTPSecret(v2) failed: %v", err)
	}
	var envV2 crypto.SealedEnvelope
	if unmarshalErr := json.Unmarshal(ctV2, &envV2); unmarshalErr != nil || envV2.Kid != "v2" {
		t.Fatalf("expected rotated SealedEnvelope kid=v2, got env=%+v err=%v", envV2, unmarshalErr)
	}
	if decV2, decErr := domain.DecryptTOTPSecret(krV2, userID, ctV2); decErr != nil || decV2 != secret {
		t.Fatalf("DecryptTOTPSecret(v2) = (%q, %v), want %q", decV2, decErr, secret)
	}

	// Dropping v1 from previous keys rejects v1 envelopes without falling through to legacy decrypt.
	krV2Only, err := crypto.NewKeyringFromSecret("v2", keyV2, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(v2-only): %v", err)
	}
	if _, decErr := domain.DecryptTOTPSecret(krV2Only, userID, ctV1, keyV2, keyV1); decErr == nil {
		t.Fatal("expected retired v1 SealedEnvelope to fail decryption when v1 is removed from keyring")
	}

	// 3. Read-only legacy raw-ciphertext compatibility (both pre-keyring HKDF-SHA-384 and legacy SHA-256)
	// remains functional even after rotating primary key to v2!
	idBytes := userID.UUID()
	legacyHKDFDerived, err := hkdf.Key(sha512.New384, []byte(keyV1), nil, "memoh.iam.totp.v1", 32)
	if err != nil {
		t.Fatal(err)
	}
	hkdfBlock, err := aes.NewCipher(legacyHKDFDerived)
	if err != nil {
		t.Fatal(err)
	}
	hkdfGCM, err := cipher.NewGCMWithRandomNonce(hkdfBlock)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G407 -- cipher.NewGCMWithRandomNonce generates a fresh random nonce internally when nonce is nil.
	legacyHKDFCT := hkdfGCM.Seal(nil, nil, []byte(secret), idBytes[:])
	if legacyOut, decErr := domain.DecryptTOTPSecret(krV2, userID, legacyHKDFCT, keyV2, keyV1); decErr != nil || legacyOut != secret {
		t.Fatalf("legacy HKDF raw ciphertext decrypt failed: err=%v got=%q want=%q", decErr, legacyOut, secret)
	}
	if _, decErr := domain.DecryptTOTPSecret(krV2, public.NewUserID(), legacyHKDFCT, keyV2, keyV1); decErr == nil {
		t.Fatal("expected wrong user AAD to fail legacy HKDF decryption")
	}

	legacySum := sha256.Sum256([]byte(keyV1))
	block, err := aes.NewCipher(legacySum[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, randErr := rand.Read(nonce); randErr != nil {
		t.Fatal(randErr)
	}
	legacySHA256CT := gcm.Seal(nonce, nonce, []byte(secret), idBytes[:])
	if legacyOut, decErr := domain.DecryptTOTPSecret(krV2, userID, legacySHA256CT, keyV2, keyV1); decErr != nil || legacyOut != secret {
		t.Fatalf("legacy SHA-256 raw ciphertext decrypt failed: err=%v got=%q want=%q", decErr, legacyOut, secret)
	}
	if _, decErr := domain.DecryptTOTPSecret(krV2, public.NewUserID(), legacySHA256CT, keyV2, keyV1); decErr == nil {
		t.Fatal("expected wrong user AAD to fail legacy SHA-256 decryption")
	}

	// TOTP step generation and matching + recovery code HMAC.
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	code, err := totp.GenerateCode(secret, now)
	if err != nil {
		t.Fatalf("totp.GenerateCode failed: %v", err)
	}
	step := now.Unix() / domain.TOTPPeriodSeconds
	matchedStep, ok := domain.MatchTOTPStep(secret, code, now)
	if !ok || matchedStep != step {
		t.Fatalf("MatchTOTPStep = (%d, %v), want (%d, true)", matchedStep, ok, step)
	}

	codes, err := domain.GenerateRecoveryCodes(4)
	if err != nil || len(codes) != 4 {
		t.Fatalf("GenerateRecoveryCodes failed: len=%d err=%v", len(codes), err)
	}
	norm, valid := domain.NormalizeRecoveryCode(codes[0].Formatted)
	if !valid || norm != codes[0].Normalized {
		t.Fatalf("NormalizeRecoveryCode failed: norm=%q valid=%v", norm, valid)
	}
	h1 := domain.RecoveryCodeHMAC([]byte("pepper"), userID, norm)
	h2 := domain.RecoveryCodeHMAC([]byte("pepper"), userID, norm)
	if !bytes.Equal(h1, h2) {
		t.Fatal("expected deterministic recovery code HMAC")
	}

	// IntersectPermissions preserves order and deduplicates.
	got := domain.IntersectPermissions(
		[]authctx.Permission{public.PermTeamRead, public.PermTeamWrite, public.PermTeamRead},
		[]string{string(public.PermTeamWrite), string(public.PermMemberRead)},
	)
	if len(got) != 1 || got[0] != public.PermTeamWrite {
		t.Fatalf("IntersectPermissions = %v, want [%s]", got, public.PermTeamWrite)
	}
}
