// Package seedlib provides shared deterministic credential derivation, fixture seeding,
// database connection management, Dex Mock OIDC rendering, and report formatting helpers
// for development seed CLIs.
package seedlib

import (
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"math/big"
	"strings"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	// Base62Chars is the alphanumeric base62 alphabet used for deterministic dev tokens.
	Base62Chars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	// StructuredRandLen is the random payload length of structured API tokens.
	StructuredRandLen = 32
	// CRC32Base62Len is the fixed base62 width of the trailing CRC32 checksum.
	CRC32Base62Len = 6
	// DisplayPreviewLen is the number of payload characters included in display prefixes.
	DisplayPreviewLen = 6
	// SeedDerivationNamespace prefixes deterministic seed token derivation inputs.
	SeedDerivationNamespace = "memoh-oss-dev-seed-v1:"
)

// StructuredSecret holds a deterministically derived structured token with its display prefix and SHA-256 digest.
type StructuredSecret struct {
	// Plaintext is the full secret token string.
	Plaintext string
	// DisplayPrefix is the non-secret prefix shown in listings.
	DisplayPrefix string
	// SHA256Digest is the SHA-256 hash stored in the database.
	SHA256Digest [sha256.Size]byte
}

// SessionSecret holds a deterministically derived session bearer token and its SHA-256 digest.
type SessionSecret struct {
	// Plaintext is the raw session token string.
	Plaintext string
	// SHA256Digest is the SHA-256 hash stored in the database.
	SHA256Digest [sha256.Size]byte
}

// DeriveDevSessionSecret derives a deterministic session secret for the given logical label.
func DeriveDevSessionSecret(label string) SessionSecret {
	return deriveSessionSecret(SeedDerivationNamespace + "session:" + label)
}

// DeriveDevStructuredSecret derives a deterministic checksummed token with the given prefix and label.
func DeriveDevStructuredSecret(prefix, label string) StructuredSecret {
	return deriveStructuredSecret(prefix, SeedDerivationNamespace+"structured:"+prefix+":"+label)
}

// DeriveDeterministicBase62 derives a deterministic base62 string of length bytes from seed.
func DeriveDeterministicBase62(seed string, length int) string {
	return DeriveDeterministicAlphabet(seed, Base62Chars, length)
}

// DeriveDeterministicAlphabet derives a deterministic string of length bytes drawn from alphabet using SHA-256 counters.
func DeriveDeterministicAlphabet(seed, alphabet string, length int) string {
	out := make([]byte, 0, length)
	var counter uint32
	for len(out) < length {
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], counter)
		counter++
		h := sha256.New()
		_, _ = h.Write([]byte(seed))
		_, _ = h.Write(buf[:])
		for _, b := range h.Sum(nil) {
			if len(out) == length {
				break
			}
			out = append(out, alphabet[int(b)%len(alphabet)])
		}
	}
	return string(out)
}

// FormatBase62CRC32 formats a CRC32 checksum as a zero-padded fixed-width base62 string.
func FormatBase62CRC32(crc uint32) string {
	s := big.NewInt(int64(crc)).Text(len(Base62Chars))
	if len(s) >= CRC32Base62Len {
		return s[len(s)-CRC32Base62Len:]
	}
	return strings.Repeat("0", CRC32Base62Len-len(s)) + s
}

// ResolveCredentialEnv returns the trimmed credential environment or defaults to iampub.EnvLive.
func ResolveCredentialEnv(raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	return iampub.EnvLive
}

// HashEmailWithPepper computes the HMAC-SHA256 digest of email keyed by pepper.
func HashEmailWithPepper(pepper []byte, email string) []byte {
	return crypto.HMACSHA256(pepper, email)
}

func deriveSessionSecret(seedInput string) SessionSecret {
	tok := DeriveDeterministicBase62(seedInput, iampub.SessionTokenLength)
	return SessionSecret{
		Plaintext:    tok,
		SHA256Digest: crypto.SHA256Sum(tok),
	}
}

func deriveStructuredSecret(prefix, seedInput string) StructuredSecret {
	randomPart := DeriveDeterministicBase62(seedInput, StructuredRandLen)
	crc := crc32.ChecksumIEEE([]byte(prefix + "_" + randomPart))
	plaintext := prefix + "_" + randomPart + FormatBase62CRC32(crc)
	displayPrefix := prefix + "_" + randomPart[:DisplayPreviewLen]
	return StructuredSecret{
		Plaintext:     plaintext,
		DisplayPrefix: displayPrefix,
		SHA256Digest:  crypto.SHA256Sum(plaintext),
	}
}
