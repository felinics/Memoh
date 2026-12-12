// Package crypto provides domain-agnostic CSPRNG generators, structured API/secret tokens
// with offline CRC32 Base62 checksums, SHA-256/HMAC-SHA256 helpers, and constant-time comparison.
package crypto

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"math/big"
	"strings"
)

const (
	base62Alphabet             = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	defaultStructuredRandomLen = 32 // 32 Base32 chars = 160-bit CSPRNG entropy.
	minStructuredRandomLen     = 16
	crc32Base62Len             = 6
	displayRandomPreviewLen    = 6
	randTextChunkLen           = 26
	decimalBase                = 10
)

var big62 = big.NewInt(int64(len(base62Alphabet)))

// RandomBase62 generates an unbiased CSPRNG string of length characters over [0-9A-Za-z]
// using Go stdlib crypto/rand.Int.
func RandomBase62(length int) (string, error) {
	if length <= 0 {
		return "", errors.New("crypto: length must be positive")
	}
	out := make([]byte, length)
	for i := range length {
		idx, err := rand.Int(rand.Reader, big62)
		if err != nil {
			return "", fmt.Errorf("crypto: read CSPRNG base62 index: %w", err)
		}
		out[i] = base62Alphabet[idx.Int64()]
	}
	return string(out), nil
}

// RandomDigits generates an unbiased zero-padded numeric string of digits length (e.g. 6-digit OTP "048291")
// using Go stdlib crypto/rand.Int.
func RandomDigits(digits int) (string, error) {
	if digits <= 0 {
		return "", errors.New("crypto: digits must be positive")
	}
	upper := new(big.Int).Exp(big.NewInt(decimalBase), big.NewInt(int64(digits)), nil)
	n, err := rand.Int(rand.Reader, upper)
	if err != nil {
		return "", fmt.Errorf("crypto: read CSPRNG digits: %w", err)
	}
	s := n.String()
	if len(s) >= digits {
		return s, nil
	}
	return strings.Repeat("0", digits-len(s)) + s, nil
}

// GenerateStructuredToken mints a GitHub-style structured opaque token of the form:
//
//	<prefix>_<randomPart><6charCRC32>
//
// Random entropy is sourced directly from Go 1.24+ stdlib crypto/rand.Text() (RFC 4648 Base32 [A-Z2-7],
// a strict alphanumeric subset of Base62 that preserves single-word double-click selection).
// When randomLen <= 0, 32 characters (160-bit entropy) are generated.
func GenerateStructuredToken(prefix string, randomLen int) (string, string, [sha256.Size]byte, error) {
	if !isValidTokenPrefix(prefix) {
		return "", "", [sha256.Size]byte{}, errors.New("crypto: token prefix must be non-empty ASCII alphanumeric or '_' with no leading/trailing/consecutive '_'")
	}
	if randomLen <= 0 {
		randomLen = defaultStructuredRandomLen
	}
	if randomLen < minStructuredRandomLen {
		return "", "", [sha256.Size]byte{}, fmt.Errorf("crypto: randomLen must be >= %d", minStructuredRandomLen)
	}

	var sb strings.Builder
	sb.Grow(randomLen + randTextChunkLen)
	for sb.Len() < randomLen {
		sb.WriteString(rand.Text())
	}
	randomPart := sb.String()[:randomLen]

	crc := crc32.ChecksumIEEE([]byte(prefix + "_" + randomPart))
	crcSuffix := formatCRC32Base62(crc)

	plaintext := prefix + "_" + randomPart + crcSuffix
	displayPrefix := prefix + "_" + randomPart[:displayRandomPreviewLen]
	sha256Sum := SHA256Sum(plaintext)
	return plaintext, displayPrefix, sha256Sum, nil
}

// VerifyStructuredTokenCRC32 performs a pure in-memory, zero-I/O format and IEEE CRC32 checksum
// verification on a candidate structured token, returning (prefix, true) only when valid.
func VerifyStructuredTokenCRC32(raw string) (string, bool) {
	prefix, payload, ok := strings.CutLast(raw, "_")
	if !ok || prefix == "" || payload == "" {
		return "", false
	}
	if !isValidTokenPrefix(prefix) {
		return "", false
	}

	if len(payload) < minStructuredRandomLen+crc32Base62Len {
		return "", false
	}
	for i := range len(payload) {
		if !isBase62Byte(payload[i]) {
			return "", false
		}
	}

	splitIdx := len(payload) - crc32Base62Len
	randomPart := payload[:splitIdx]
	gotCRC := payload[splitIdx:]
	wantCRC := formatCRC32Base62(crc32.ChecksumIEEE([]byte(prefix + "_" + randomPart)))

	if !ConstantTimeEqual([]byte(gotCRC), []byte(wantCRC)) {
		return "", false
	}
	return prefix, true
}

// SHA256Sum returns the raw 32-byte SHA-256 digest of raw.
func SHA256Sum(raw string) [sha256.Size]byte {
	return sha256.Sum256([]byte(raw))
}

// SHA256Hex returns the lowercase hex-encoded SHA-256 digest of raw.
func SHA256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// HMACSHA256 computes HMAC-SHA256(pepper, message) for irreversible PII-free suppression keys and challenge digests.
func HMACSHA256(pepper []byte, message string) []byte {
	return HMACSHA256Bytes(pepper, []byte(message))
}

// HMACSHA256Bytes computes HMAC-SHA256(pepper, message) over raw byte slices for signature verification and digests.
func HMACSHA256Bytes(pepper, message []byte) []byte {
	mac := hmac.New(sha256.New, pepper)
	_, _ = mac.Write(message)
	return mac.Sum(nil)
}

// ConstantTimeEqual compares two byte slices in constant time.
func ConstantTimeEqual(a, b []byte) bool {
	return subtle.ConstantTimeCompare(a, b) == 1
}

func formatCRC32Base62(crc uint32) string {
	s := big.NewInt(int64(crc)).Text(len(base62Alphabet))
	if len(s) >= crc32Base62Len {
		return s[len(s)-crc32Base62Len:]
	}
	return strings.Repeat("0", crc32Base62Len-len(s)) + s
}

func isValidTokenPrefix(prefix string) bool {
	if prefix == "" || prefix[0] == '_' || prefix[len(prefix)-1] == '_' {
		return false
	}
	prevUnderscore := false
	for i := range len(prefix) {
		b := prefix[i]
		if b == '_' {
			if prevUnderscore {
				return false
			}
			prevUnderscore = true
			continue
		}
		prevUnderscore = false
		if !isBase62Byte(b) {
			return false
		}
	}
	return true
}

func isBase62Byte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}
