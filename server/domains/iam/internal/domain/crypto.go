package domain

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base32"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	// MinTOTPEncryptionKeyBytes is the minimum secret length accepted for TOTP secret encryption.
	MinTOTPEncryptionKeyBytes = 32
	// TOTPPeriodSeconds is the RFC 6238 TOTP time-step duration.
	TOTPPeriodSeconds = 30
	// TOTPCodeDigits is the expected length of a 6-digit TOTP code.
	TOTPCodeDigits = 6
	// DefaultRecoveryCodeCount is the number of single-use recovery codes minted per set.
	DefaultRecoveryCodeCount = 10

	totpKeyringPurpose         = "iam.totp.secret"
	legacyTOTPHKDFInfo         = "memoh.iam.totp.v1"
	recoveryPepperHKDFSalt     = "memoh.iam.recovery_codes.salt.v1"
	recoveryPepperHKDFInfo     = "memoh.iam.recovery_code_pepper.v1"
	recoveryPepperDerivedBytes = 32
	totpAES256KeyBytes         = 32
	recoveryCodeAlphabet       = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	recoveryCodeEntropyBytes   = 10
	recoveryCodeLen            = 16
	recoveryCodeGroupLen       = 4
)

var recoveryEncoding = base32.NewEncoding(recoveryCodeAlphabet).WithPadding(base32.NoPadding)

// RecoveryCodePair holds a display-formatted recovery code and its canonical normalized form.
type RecoveryCodePair struct {
	Formatted  string
	Normalized string
}

// GenerateTOTPSecret creates a fresh RFC 6238 TOTP secret and otpauth URI.
func GenerateTOTPSecret(issuer, accountName string) (string, string, error) {
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: accountName,
		Period:      TOTPPeriodSeconds,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		return "", "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate TOTP secret")
	}
	return key.Secret(), key.URL(), nil
}

// EncryptTOTPSecret encrypts plaintextSecret using keyring under the IAM TOTP purpose,
// binding the ciphertext to userID as AAD and encoding the resulting SealedEnvelope as JSON bytes.
func EncryptTOTPSecret(keyring *crypto.Keyring, userID public.UserID, plaintextSecret string) ([]byte, error) {
	if keyring == nil {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "TOTP encryption key is not configured")
	}
	env, err := keyring.Encrypt(totpKeyringPurpose, []byte(plaintextSecret), userID.UUID().String())
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to encrypt TOTP secret")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to encode encrypted TOTP secret")
	}
	return raw, nil
}

// DecryptTOTPSecret decrypts a TOTP secret sealed by EncryptTOTPSecret using keyring,
// falling back to read-only legacy raw-ciphertext decryption across legacyKeys so
// pre-keyring database rows remain readable during zero-downtime key rotation.
func DecryptTOTPSecret(keyring *crypto.Keyring, userID public.UserID, ciphertext []byte, legacyKeys ...string) (string, error) {
	if keyring == nil && len(legacyKeys) == 0 {
		return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "TOTP encryption key is not configured")
	}
	if len(ciphertext) == 0 {
		return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid encrypted TOTP secret")
	}
	if env, ok := unmarshalTOTPSealedEnvelope(ciphertext); ok {
		if keyring == nil {
			return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "TOTP encryption key is not configured")
		}
		pt, decErr := keyring.Decrypt(totpKeyringPurpose, env, userID.UUID().String())
		if decErr != nil {
			return "", apperr.Wrap(decErr, apperr.KindInternal, public.CodeStoreFailed, "failed to decrypt TOTP secret")
		}
		return string(pt), nil
	}
	return decryptLegacyTOTPSecret(userID, ciphertext, legacyKeys)
}

func unmarshalTOTPSealedEnvelope(ciphertext []byte) (crypto.SealedEnvelope, bool) {
	if len(ciphertext) == 0 || ciphertext[0] != '{' {
		return crypto.SealedEnvelope{}, false
	}
	var env crypto.SealedEnvelope
	if err := json.Unmarshal(ciphertext, &env); err != nil || env.IsZero() {
		return crypto.SealedEnvelope{}, false
	}
	return env, true
}

func decryptLegacyTOTPSecret(userID public.UserID, ciphertext []byte, legacyKeys []string) (string, error) {
	id := userID.UUID()
	for _, keyMaterial := range legacyKeys {
		if len(keyMaterial) < MinTOTPEncryptionKeyBytes {
			continue
		}
		if pt, ok := decryptLegacyTOTPHKDF(keyMaterial, id[:], ciphertext); ok {
			return pt, nil
		}
		if pt, ok := decryptLegacyTOTPSHA256(keyMaterial, id[:], ciphertext); ok {
			return pt, nil
		}
	}
	return "", apperr.New(apperr.KindInternal, public.CodeStoreFailed, "failed to decrypt TOTP secret")
}

func decryptLegacyTOTPHKDF(keyMaterial string, aad, ciphertext []byte) (string, bool) {
	derived, err := hkdf.Key(sha512.New384, []byte(keyMaterial), nil, legacyTOTPHKDFInfo, totpAES256KeyBytes)
	if err != nil {
		return "", false
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return "", false
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil || len(ciphertext) < gcm.NonceSize()+gcm.Overhead() {
		return "", false
	}
	pt, err := gcm.Open(nil, nil, ciphertext, aad)
	if err != nil {
		return "", false
	}
	return string(pt), true
}

func decryptLegacyTOTPSHA256(keyMaterial string, aad, ciphertext []byte) (string, bool) {
	key := sha256.Sum256([]byte(keyMaterial))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", false
	}
	n := gcm.NonceSize()
	if len(ciphertext) < n+gcm.Overhead() {
		return "", false
	}
	pt, err := gcm.Open(nil, ciphertext[:n], ciphertext[n:], aad)
	if err != nil {
		return "", false
	}
	return string(pt), true
}

// MatchTOTPStep validates code against secret at now (+/- 1 step window) and returns the matched step counter.
func MatchTOTPStep(secret, code string, now time.Time) (int64, bool) {
	if len(code) != TOTPCodeDigits {
		return 0, false
	}
	opts := totp.ValidateOpts{Period: TOTPPeriodSeconds, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1}
	step := now.Unix() / TOTPPeriodSeconds
	for _, candidate := range [...]int64{step, step + 1, step - 1} {
		if ok, _ := totp.ValidateCustom(code, secret, time.Unix(candidate*TOTPPeriodSeconds, 0), opts); ok {
			return candidate, true
		}
	}
	return 0, false
}

// GenerateRecoveryCodes generates count distinct single-use recovery codes.
func GenerateRecoveryCodes(count int) ([]RecoveryCodePair, error) {
	if count <= 0 {
		count = DefaultRecoveryCodeCount
	}
	out := make([]RecoveryCodePair, 0, count)
	seen := make(map[string]bool, count)
	for len(out) < count {
		var entropy [recoveryCodeEntropyBytes]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate recovery code")
		}
		code := recoveryEncoding.EncodeToString(entropy[:])
		if seen[code] {
			continue
		}
		seen[code] = true
		formatted := code[:recoveryCodeGroupLen] + "-" +
			code[recoveryCodeGroupLen:2*recoveryCodeGroupLen] + "-" +
			code[2*recoveryCodeGroupLen:3*recoveryCodeGroupLen] + "-" +
			code[3*recoveryCodeGroupLen:]
		out = append(out, RecoveryCodePair{Formatted: formatted, Normalized: code})
	}
	return out, nil
}

// NormalizeRecoveryCode strips hyphens/spaces and uppercases a customer-entered recovery code.
func NormalizeRecoveryCode(raw string) (string, bool) {
	normalized := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(raw, "-", ""), " ", ""))
	if len(normalized) != recoveryCodeLen {
		return "", false
	}
	return normalized, true
}

// RecoveryCodeHMAC binds a normalized recovery code to its owning user via HMAC-SHA256.
func RecoveryCodeHMAC(pepper []byte, user public.UserID, normalizedCode string) []byte {
	return crypto.HMACSHA256(pepper, user.UUID().String()+"\x00"+normalizedCode)
}

// DeriveRecoveryCodePepper derives a domain-separated 32-byte HMAC pepper via HKDF-SHA256 from keyMaterial
// when otp_pepper is omitted in deployments without outbound email delivery.
func DeriveRecoveryCodePepper(keyMaterial string) ([]byte, error) {
	trimmed := strings.TrimSpace(keyMaterial)
	if trimmed == "" {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "recovery code pepper is not configured")
	}
	derived, err := hkdf.Key(sha256.New, []byte(trimmed), []byte(recoveryPepperHKDFSalt), recoveryPepperHKDFInfo, recoveryPepperDerivedBytes)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to derive recovery code pepper")
	}
	return derived, nil
}

// IntersectPermissions returns the ordered subset of perms present in scopes, deduplicated.
func IntersectPermissions(perms []authctx.Permission, scopes []string) []authctx.Permission {
	var out []authctx.Permission
	for _, perm := range perms {
		if slices.Contains(scopes, string(perm)) && !slices.Contains(out, perm) {
			out = append(out, perm)
		}
	}
	return out
}

// CredentialLive reports whether a credential has not been revoked and has not passed expiry or rotation grace.
func CredentialLive(now time.Time, expires, grace, revoked *time.Time) bool {
	return revoked == nil && (expires == nil || expires.After(now)) && (grace == nil || grace.After(now))
}
