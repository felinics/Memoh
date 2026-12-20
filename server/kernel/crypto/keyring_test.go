package crypto_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"testing"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestKeyringEncryptDecryptRotationAndJSONRoundTrip(t *testing.T) {
	t.Parallel()

	keyV1 := []byte("0123456789abcdef0123456789abcdef")
	keyV2 := []byte("fedcba9876543210fedcba9876543210")

	krV1, err := kcrypto.NewKeyring("k1", keyV1, nil)
	if err != nil {
		t.Fatalf("NewKeyring(v1): %v", err)
	}
	if krV1.CurrentID() != "k1" {
		t.Fatalf("CurrentID() = %q, want k1", krV1.CurrentID())
	}

	// Mutating the caller's key slice must not mutate the immutable Keyring.
	keyV1Copy := bytes.Clone(keyV1)
	keyV1[0] ^= 0xFF

	plaintext := []byte(`{"otp":"123456"}`)
	env1, err := krV1.Encrypt("jobs.sealed.v1", plaintext, "tenant:123")
	if err != nil {
		t.Fatalf("Encrypt(v1): %v", err)
	}
	if env1.V != 1 || env1.Kid != "k1" || env1.CT == "" || env1.IsZero() {
		t.Fatalf("unexpected envelope: %+v", env1)
	}

	// Nonces must be freshly generated per Encrypt call.
	env1Again, err := krV1.Encrypt("jobs.sealed.v1", plaintext, "tenant:123")
	if err != nil {
		t.Fatalf("Encrypt(v1 second): %v", err)
	}
	if env1Again.CT == env1.CT {
		t.Fatal("expected distinct random nonces across Encrypt calls")
	}

	// JSON round-trip of SealedEnvelope.
	encoded, err := json.Marshal(env1)
	if err != nil {
		t.Fatalf("json.Marshal(SealedEnvelope): %v", err)
	}
	var decoded kcrypto.SealedEnvelope
	if err = json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(SealedEnvelope): %v", err)
	}

	// Rotate to k2 while retaining k1 in previous: must decrypt k1 envelope and encrypt new ones with k2.
	krV2, err := kcrypto.NewKeyring("k2", keyV2, map[string][]byte{"k1": keyV1Copy})
	if err != nil {
		t.Fatalf("NewKeyring(v2): %v", err)
	}
	got, err := krV2.Decrypt("jobs.sealed.v1", decoded, "tenant:123")
	if err != nil {
		t.Fatalf("Decrypt(k1 envelope on krV2): %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("Decrypt plaintext = %q, want %q", got, plaintext)
	}

	env2, err := krV2.Encrypt("jobs.sealed.v1", []byte(""), "empty-aad")
	if err != nil {
		t.Fatalf("Encrypt(v2 empty plaintext): %v", err)
	}
	if env2.Kid != "k2" {
		t.Fatalf("env2.Kid = %q, want k2", env2.Kid)
	}
	gotEmpty, err := krV2.Decrypt("jobs.sealed.v1", env2, "empty-aad")
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("Decrypt(empty plaintext) = (%q, %v), want empty nil", gotEmpty, err)
	}

	// NewKeyringFromSecret convenience constructor.
	krSecret, err := kcrypto.NewKeyringFromSecret("s2", "secret-v2", map[string]string{"s1": "secret-v1"})
	if err != nil {
		t.Fatalf("NewKeyringFromSecret: %v", err)
	}
	krSecretOld, err := kcrypto.NewKeyringFromSecret("s1", "secret-v1", nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(old): %v", err)
	}
	oldEnv, err := krSecretOld.Encrypt("mail.token", []byte("hello"), "aad-1")
	if err != nil {
		t.Fatalf("Encrypt(old secret): %v", err)
	}
	gotSecret, err := krSecret.Decrypt("mail.token", oldEnv, "aad-1")
	if err != nil || string(gotSecret) != "hello" {
		t.Fatalf("Decrypt(rotated secret) = (%q, %v), want hello", gotSecret, err)
	}
}

func TestKeyringRejectsInvalidInputsAndTampering(t *testing.T) {
	t.Parallel()

	// Constructor rejections.
	if _, err := kcrypto.NewKeyring("", []byte("k"), nil); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("empty currentID err = %v, want ErrInvalidKeyring", err)
	}
	if _, err := kcrypto.NewKeyring("k1", nil, nil); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("empty currentKey err = %v, want ErrInvalidKeyring", err)
	}
	if _, err := kcrypto.NewKeyring("k1", []byte("k"), map[string][]byte{"": []byte("p")}); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("empty previous kid err = %v, want ErrInvalidKeyring", err)
	}
	if _, err := kcrypto.NewKeyring("k1", []byte("k"), map[string][]byte{"k0": nil}); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("empty previous key err = %v, want ErrInvalidKeyring", err)
	}
	if _, err := kcrypto.NewKeyring("k1", []byte("k"), map[string][]byte{"k1": []byte("other")}); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("duplicate currentID in previous err = %v, want ErrInvalidKeyring", err)
	}
	if _, err := kcrypto.NewKeyringFromSecret("k1", "", nil); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("empty secret err = %v, want ErrInvalidKeyring", err)
	}

	var nilKR *kcrypto.Keyring
	if _, err := nilKR.Encrypt("p", []byte("x"), ""); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("nil Keyring.Encrypt err = %v, want ErrInvalidKeyring", err)
	}
	if _, err := nilKR.Decrypt("p", kcrypto.SealedEnvelope{V: 1, Kid: "k1", CT: "abc"}, ""); !errors.Is(err, kcrypto.ErrInvalidKeyring) {
		t.Fatalf("nil Keyring.Decrypt err = %v, want ErrInvalidKeyring", err)
	}

	kr, err := kcrypto.NewKeyringFromSecret("k1", "root-secret-material", nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret: %v", err)
	}
	if _, encErr := kr.Encrypt("", []byte("data"), "aad"); !errors.Is(encErr, kcrypto.ErrInvalidEnvelope) {
		t.Fatalf("empty purpose Encrypt err = %v, want ErrInvalidEnvelope", encErr)
	}

	env, err := kr.Encrypt("purpose.a", []byte("secret-payload"), "aad-a")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// Wrong V.
	badV := env
	badV.V = 2
	if _, decErr := kr.Decrypt("purpose.a", badV, "aad-a"); !errors.Is(decErr, kcrypto.ErrInvalidEnvelope) {
		t.Fatalf("wrong V err = %v, want ErrInvalidEnvelope", decErr)
	}

	// Unknown kid.
	badKid := env
	badKid.Kid = "unknown-kid"
	if _, decErr := kr.Decrypt("purpose.a", badKid, "aad-a"); !errors.Is(decErr, kcrypto.ErrUnknownKeyID) {
		t.Fatalf("unknown kid err = %v, want ErrUnknownKeyID", decErr)
	}

	// Wrong purpose (both HKDF subkey and AAD differ).
	if _, decErr := kr.Decrypt("purpose.b", env, "aad-a"); !errors.Is(decErr, kcrypto.ErrDecryptFailed) {
		t.Fatalf("wrong purpose err = %v, want ErrDecryptFailed", decErr)
	}

	// Wrong AAD.
	if _, decErr := kr.Decrypt("purpose.a", env, "aad-b"); !errors.Is(decErr, kcrypto.ErrDecryptFailed) {
		t.Fatalf("wrong aad err = %v, want ErrDecryptFailed", decErr)
	}

	// Tampered ciphertext byte.
	rawCT, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil {
		t.Fatalf("decode ct: %v", err)
	}
	rawCT[len(rawCT)-1] ^= 0x01
	tampered := env
	tampered.CT = base64.StdEncoding.EncodeToString(rawCT)
	if _, decErr := kr.Decrypt("purpose.a", tampered, "aad-a"); !errors.Is(decErr, kcrypto.ErrDecryptFailed) {
		t.Fatalf("tampered ciphertext err = %v, want ErrDecryptFailed", decErr)
	}

	// Malformed base64 & truncated ciphertext.
	badB64 := env
	badB64.CT = "%%%not-base64%%%"
	if _, decErr := kr.Decrypt("purpose.a", badB64, "aad-a"); !errors.Is(decErr, kcrypto.ErrInvalidEnvelope) {
		t.Fatalf("bad base64 err = %v, want ErrInvalidEnvelope", decErr)
	}
	shortCT := env
	shortCT.CT = base64.StdEncoding.EncodeToString([]byte("short"))
	if _, decErr := kr.Decrypt("purpose.a", shortCT, "aad-a"); !errors.Is(decErr, kcrypto.ErrInvalidEnvelope) {
		t.Fatalf("short ct err = %v, want ErrInvalidEnvelope", decErr)
	}
}
