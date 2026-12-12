package crypto

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const hkdfExtractSalt = "kernel.crypto.hkdf.v1"

// DeriveSubkey derives a deterministic, domain-separated 32-byte key from masterSecret
// using HKDF-SHA256 (RFC 5869) with a distinct info domain string.
// Both masterSecret and domain must be non-empty.
func DeriveSubkey(masterSecret, domain string) ([]byte, error) {
	if strings.TrimSpace(masterSecret) == "" {
		return nil, errors.New("crypto: master secret must not be empty")
	}
	trimmedDomain := strings.TrimSpace(domain)
	if trimmedDomain == "" {
		return nil, errors.New("crypto: key derivation domain must not be empty")
	}
	key, err := hkdf.Key(sha256.New, []byte(masterSecret), []byte(hkdfExtractSalt), trimmedDomain, sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("crypto: derive HKDF-SHA256 subkey: %w", err)
	}
	return key, nil
}

// DeriveSubkeyString derives a deterministic, domain-separated 43-character URL-safe base64
// secret string (256 bits of entropy) from masterSecret and domain using HKDF-SHA256.
func DeriveSubkeyString(masterSecret, domain string) (string, error) {
	raw, err := DeriveSubkey(masterSecret, domain)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
