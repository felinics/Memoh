package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

const (
	sealedEnvelopeVersion = 1
	keyringAES256KeyBytes = 32
	keyringHKDFSalt       = "memoh.crypto.keyring.v1"
)

// Sentinel errors returned by Keyring construction, encryption, and decryption.
var (
	// ErrInvalidKeyring indicates invalid or empty Keyring construction arguments or a nil Keyring receiver.
	ErrInvalidKeyring = errors.New("crypto: invalid keyring")
	// ErrInvalidEnvelope indicates a malformed or unsupported SealedEnvelope version or ciphertext encoding.
	ErrInvalidEnvelope = errors.New("crypto: invalid sealed envelope")
	// ErrUnknownKeyID indicates the envelope's kid is not present in the Keyring.
	ErrUnknownKeyID = errors.New("crypto: unknown keyring key id")
	// ErrDecryptFailed indicates AES-256-GCM authentication or decryption failed.
	ErrDecryptFailed = errors.New("crypto: sealed envelope decryption failed")
)

// SealedEnvelope is a versioned, authenticated AES-256-GCM ciphertext container produced by Keyring.Encrypt.
type SealedEnvelope struct {
	// V identifies the sealed envelope schema version (currently 1).
	V int `json:"v"`
	// Kid identifies the Keyring key used to derive the encryption subkey.
	Kid string `json:"kid"`
	// CT holds base64-encoded nonce || AES-256-GCM ciphertext+tag.
	CT string `json:"ct"`
}

type keyringAEADKey struct {
	keyID   string
	purpose string
}

// Keyring is an immutable, versioned AES-256-GCM key ring supporting seamless key rotation
// and per-(kid, purpose) subkey derivation via HKDF-SHA256.
type Keyring struct {
	currentID string
	keys      map[string][]byte
	gcmCache  sync.Map // map[keyringAEADKey]cipher.AEAD
}

// NewKeyring constructs an immutable Keyring with an active signing/encryption key (currentID, currentKey)
// and optional previous key versions for decrypting older envelopes during rotation.
func NewKeyring(currentID string, currentKey []byte, previous map[string][]byte) (*Keyring, error) {
	if err := validateKeyID(currentID); err != nil {
		return nil, fmt.Errorf("%w: currentID: %w", ErrInvalidKeyring, err)
	}
	if len(currentKey) == 0 {
		return nil, fmt.Errorf("%w: currentKey must not be empty", ErrInvalidKeyring)
	}
	keys := make(map[string][]byte, 1+len(previous))
	keys[currentID] = bytes.Clone(currentKey)
	for kid, key := range previous {
		if err := validateKeyID(kid); err != nil {
			return nil, fmt.Errorf("%w: previous key id %q: %w", ErrInvalidKeyring, kid, err)
		}
		if kid == currentID {
			return nil, fmt.Errorf("%w: previous keys must not reuse currentID %q", ErrInvalidKeyring, currentID)
		}
		if len(key) == 0 {
			return nil, fmt.Errorf("%w: previous key %q must not be empty", ErrInvalidKeyring, kid)
		}
		keys[kid] = bytes.Clone(key)
	}
	return &Keyring{
		currentID: currentID,
		keys:      keys,
	}, nil
}

// NewKeyringFromSecret constructs an immutable Keyring from string secret material.
func NewKeyringFromSecret(currentID, secret string, previous map[string]string) (*Keyring, error) {
	var prevBytes map[string][]byte
	if len(previous) > 0 {
		prevBytes = make(map[string][]byte, len(previous))
		for kid, prevSecret := range previous {
			prevBytes[kid] = []byte(prevSecret)
		}
	}
	return NewKeyring(currentID, []byte(secret), prevBytes)
}

// IsZero reports whether the SealedEnvelope has no version, key ID, or ciphertext set.
func (e SealedEnvelope) IsZero() bool {
	return e.V == 0 && e.Kid == "" && e.CT == ""
}

// CurrentID returns the active key identifier used for newly encrypted envelopes.
func (k *Keyring) CurrentID() string {
	if k == nil {
		return ""
	}
	return k.currentID
}

// Encrypt encrypts plaintext under the active key using an HKDF-SHA256 subkey scoped to
// (currentID, purpose) and AES-256-GCM with AAD = purpose + "\x00" + aad.
func (k *Keyring) Encrypt(purpose string, plaintext []byte, aad string) (SealedEnvelope, error) {
	if k == nil {
		return SealedEnvelope{}, ErrInvalidKeyring
	}
	if err := validatePurpose(purpose); err != nil {
		return SealedEnvelope{}, err
	}
	gcm, err := k.deriveGCM(k.currentID, purpose)
	if err != nil {
		return SealedEnvelope{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return SealedEnvelope{}, fmt.Errorf("crypto: generate GCM nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, buildEnvelopeAAD(purpose, aad))
	return SealedEnvelope{
		V:   sealedEnvelopeVersion,
		Kid: k.currentID,
		CT:  base64.StdEncoding.EncodeToString(sealed),
	}, nil
}

// Decrypt validates env, derives the HKDF-SHA256 subkey for (env.Kid, purpose), authenticates
// AAD = purpose + "\x00" + aad, and returns the decrypted plaintext.
func (k *Keyring) Decrypt(purpose string, env SealedEnvelope, aad string) ([]byte, error) {
	if k == nil {
		return nil, ErrInvalidKeyring
	}
	if err := validatePurpose(purpose); err != nil {
		return nil, err
	}
	if env.V != sealedEnvelopeVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrInvalidEnvelope, env.V)
	}
	if strings.TrimSpace(env.Kid) == "" || strings.TrimSpace(env.CT) == "" {
		return nil, fmt.Errorf("%w: kid and ct must be non-empty", ErrInvalidEnvelope)
	}
	gcm, err := k.deriveGCM(env.Kid, purpose)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil {
		return nil, fmt.Errorf("%w: decode base64 ct: %w", ErrInvalidEnvelope, err)
	}
	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize+gcm.Overhead() {
		return nil, fmt.Errorf("%w: ciphertext shorter than nonce and tag", ErrInvalidEnvelope)
	}
	plaintext, err := gcm.Open(nil, raw[:nonceSize], raw[nonceSize:], buildEnvelopeAAD(purpose, aad))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDecryptFailed, err)
	}
	return plaintext, nil
}

func (k *Keyring) deriveGCM(keyID, purpose string) (cipher.AEAD, error) {
	cacheKey := keyringAEADKey{keyID: keyID, purpose: purpose}
	if cached, ok := k.gcmCache.Load(cacheKey); ok {
		if aead, valid := cached.(cipher.AEAD); valid {
			return aead, nil
		}
	}
	rootKey, ok := k.keys[keyID]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKeyID, keyID)
	}
	info := "v1:" + strconv.Itoa(len(keyID)) + ":" + keyID + ":" + purpose
	subkey, err := hkdf.Key(sha256.New, rootKey, []byte(keyringHKDFSalt), info, keyringAES256KeyBytes)
	if err != nil {
		return nil, fmt.Errorf("crypto: derive HKDF-SHA256 subkey: %w", err)
	}
	block, err := aes.NewCipher(subkey)
	if err != nil {
		return nil, fmt.Errorf("crypto: init AES-256 cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: init AES-256-GCM: %w", err)
	}
	actual, _ := k.gcmCache.LoadOrStore(cacheKey, gcm)
	if aead, valid := actual.(cipher.AEAD); valid {
		return aead, nil
	}
	return gcm, nil
}

func buildEnvelopeAAD(purpose, aad string) []byte {
	return []byte(purpose + "\x00" + aad)
}

func validateKeyID(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("key id must not be empty")
	}
	return nil
}

func validatePurpose(purpose string) error {
	if strings.TrimSpace(purpose) == "" {
		return fmt.Errorf("%w: purpose must not be empty", ErrInvalidEnvelope)
	}
	return nil
}
