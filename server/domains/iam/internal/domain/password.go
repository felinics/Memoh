package domain

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Password policy defaults and OWASP Argon2id baseline parameters.
const (
	DefaultPasswordMinLength = 12
	MinPasswordMinLength     = 8
	DefaultPasswordMaxLength = 128
	MaxPasswordMaxLength     = 1024

	argon2MemoryKiB     = 64 * 1024 // 64 MiB (OWASP recommended minimum for Argon2id)
	argon2Time          = 3
	argon2Threads       = 1
	argon2SaltBytes     = 16
	argon2KeyBytes      = 32
	argon2PHCParts      = 6
	maxArgon2MemoryKiB  = 512 * 1024
	maxArgon2Time       = 16
	maxArgon2Threads    = 8
	minArgon2SaltBytes  = 8
	minArgon2KeyBytes   = 16
	maxArgon2KeyBytes   = 128
	argon2AlgorithmName = "argon2id"
)

var dummyPasswordHash = sync.OnceValue(func() string {
	var salt [argon2SaltBytes]byte
	if _, err := rand.Read(salt[:]); err != nil {
		// Deterministic non-secret fallback solely to keep constant-time verification operational if rand fails.
		for i := range salt {
			salt[i] = byte(i + 1)
		}
	}
	sum := argon2.IDKey([]byte("memoh-dummy-password-verification"), salt[:], argon2Time, argon2MemoryKiB, argon2Threads, argon2KeyBytes)
	return encodeArgon2idPHC(argon2.Version, argon2MemoryKiB, argon2Time, argon2Threads, salt[:], sum)
})

type parsedArgon2idHash struct {
	memory     uint32
	iterations uint32
	threads    uint8
	salt       []byte
	sum        []byte
}

// ValidatePassword enforces UTF-8 validity, rejects NUL and control characters, and checks configured length bounds.
// Leading and trailing spaces are preserved per NIST SP 800-63B passphrase guidance.
func ValidatePassword(password string, minLen, maxLen int) error {
	return ValidatePasswordForField("password", password, minLen, maxLen)
}

// ValidatePasswordForField enforces password policy rules and attributes any FieldViolation to field.
func ValidatePasswordForField(field, password string, minLen, maxLen int) error {
	minBound, maxBound := resolvePasswordBounds(minLen, maxLen)
	if !utf8.ValidString(password) {
		return apperr.FieldError(public.CodeWeakPassword, "password must be valid UTF-8", field, apperr.ViolationInvalidCharacters, "password must be valid UTF-8")
	}
	if strings.ContainsFunc(password, func(r rune) bool { return r == 0 || unicode.IsControl(r) }) {
		return apperr.FieldError(public.CodeWeakPassword, "password must not contain control characters", field, apperr.ViolationInvalidCharacters, "password must not contain control characters")
	}
	params := map[string]string{
		paramMin: strconv.Itoa(minBound),
		paramMax: strconv.Itoa(maxBound),
	}
	msg := fmt.Sprintf("password must be between %d and %d characters", minBound, maxBound)
	if len(password) > maxBound*utf8.UTFMax {
		return apperr.FieldErrorWithParams(public.CodeWeakPassword, msg, field, apperr.ViolationMaxLength, msg, params)
	}
	count := utf8.RuneCountInString(password)
	if count < minBound {
		vcode := apperr.ViolationMinLength
		if count == 0 {
			vcode = apperr.ViolationRequired
		}
		return apperr.FieldErrorWithParams(public.CodeWeakPassword, msg, field, vcode, msg, params)
	}
	if count > maxBound {
		return apperr.FieldErrorWithParams(public.CodeWeakPassword, msg, field, apperr.ViolationMaxLength, msg, params)
	}
	return nil
}

// HashPassword validates password against policy bounds and returns a standard Argon2id PHC string
// using OWASP parameters (m=64MiB, t=3, p=1) and a fresh 16-byte cryptographic salt.
func HashPassword(password string, minLen, maxLen int) (string, error) {
	if err := ValidatePassword(password, minLen, maxLen); err != nil {
		return "", err
	}
	var salt [argon2SaltBytes]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate password salt")
	}
	sum := argon2.IDKey([]byte(password), salt[:], argon2Time, argon2MemoryKiB, argon2Threads, argon2KeyBytes)
	return encodeArgon2idPHC(argon2.Version, argon2MemoryKiB, argon2Time, argon2Threads, salt[:], sum), nil
}

// VerifyPassword compares plaintext password against an Argon2id PHC hash in constant time.
// Never panics on malformed hashes and rejects out-of-bounds parameter sets.
func VerifyPassword(password, encodedHash string) bool {
	if password == "" || !utf8.ValidString(password) || len(password) > MaxPasswordMaxLength*utf8.UTFMax {
		return false
	}
	parsed, ok := parseArgon2idPHC(encodedHash)
	if !ok {
		return false
	}
	// #nosec G115 -- parseArgon2idPHC bounds len(parsed.sum) to [minArgon2KeyBytes, maxArgon2KeyBytes].
	keyLen := uint32(len(parsed.sum))
	computed := argon2.IDKey([]byte(password), parsed.salt, parsed.iterations, parsed.memory, parsed.threads, keyLen)
	return subtle.ConstantTimeCompare(computed, parsed.sum) == 1
}

// VerifyDummyPassword performs a full OWASP Argon2id verification against a precomputed dummy hash
// so login attempts for unknown emails or passwordless accounts match the timing profile of real checks.
func VerifyDummyPassword(password string) {
	candidate := password
	if candidate == "" || !utf8.ValidString(candidate) || len(candidate) > MaxPasswordMaxLength*utf8.UTFMax {
		candidate = "memoh-dummy-password-fallback"
	}
	_ = VerifyPassword(candidate, dummyPasswordHash())
}

func resolvePasswordBounds(minLen, maxLen int) (int, int) {
	if minLen <= 0 {
		minLen = DefaultPasswordMinLength
	}
	if maxLen <= 0 {
		maxLen = DefaultPasswordMaxLength
	}
	if maxLen < minLen {
		maxLen = minLen
	}
	return minLen, maxLen
}

func encodeArgon2idPHC(version int, memory, iterations uint32, threads uint8, salt, sum []byte) string {
	return fmt.Sprintf(
		"$%s$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2AlgorithmName,
		version,
		memory,
		iterations,
		threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum),
	)
}

func parseArgon2idPHC(encoded string) (parsedArgon2idHash, bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) != argon2PHCParts || parts[0] != "" || parts[1] != argon2AlgorithmName {
		return parsedArgon2idHash{}, false
	}
	if !strings.HasPrefix(parts[2], "v=") {
		return parsedArgon2idHash{}, false
	}
	ver, err := strconv.Atoi(strings.TrimPrefix(parts[2], "v="))
	if err != nil || ver != argon2.Version {
		return parsedArgon2idHash{}, false
	}
	parsed, ok := parseArgon2Params(parts[3])
	if !ok {
		return parsedArgon2idHash{}, false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < minArgon2SaltBytes {
		return parsedArgon2idHash{}, false
	}
	sum, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(sum) < minArgon2KeyBytes || len(sum) > maxArgon2KeyBytes {
		return parsedArgon2idHash{}, false
	}
	parsed.salt = salt
	parsed.sum = sum
	return parsed, true
}

func parseArgon2Params(raw string) (parsedArgon2idHash, bool) {
	values := make(map[string]uint32, 3)
	for kv := range strings.SplitSeq(raw, ",") {
		k, v, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			return parsedArgon2idHash{}, false
		}
		if _, dup := values[k]; dup {
			return parsedArgon2idHash{}, false
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 {
			return parsedArgon2idHash{}, false
		}
		values[k] = uint32(n)
	}
	m, okM := values["m"]
	t, okT := values["t"]
	p, okP := values["p"]
	if len(values) != 3 || !okM || !okT || !okP || m > maxArgon2MemoryKiB || t > maxArgon2Time || p > maxArgon2Threads {
		return parsedArgon2idHash{}, false
	}
	// #nosec G115 -- p is explicitly bounded to [1, maxArgon2Threads].
	return parsedArgon2idHash{memory: m, iterations: t, threads: uint8(p)}, true
}
