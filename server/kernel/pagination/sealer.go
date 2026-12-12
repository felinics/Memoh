package pagination

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const cursorEnvelopeVersion byte = 1

const (
	keyringEnvelopeVer   = 1
	maxCursorKeyIDLen    = 255
	maxEncodedTokenLen   = 4096
	minEnvelopeHeaderLen = 3 // version (1) + kid_len (1) + min kid (1)
)

// Sealer encrypts and authenticates opaque keyset pagination tokens using AES-256-GCM
// backed by a versioned crypto.Keyring under HKDF purpose CursorPurpose ("pagination.cursor.v1").
type Sealer struct {
	keyring *kcrypto.Keyring
}

// NewSealer constructs a Sealer backed by keyring.
// Returns an error if keyring is nil or its active key identifier is empty or exceeds 255 bytes.
func NewSealer(keyring *kcrypto.Keyring) (*Sealer, error) {
	if keyring == nil {
		return nil, errors.New("pagination: sealer requires a non-nil crypto.Keyring")
	}
	kid := keyring.CurrentID()
	if kid == "" || len(kid) > maxCursorKeyIDLen {
		return nil, fmt.Errorf("pagination: keyring active key id length %d out of range [1, %d]", len(kid), maxCursorKeyIDLen)
	}
	return &Sealer{keyring: keyring}, nil
}

// Seal encrypts cur into a compact, unpadded base64url AEAD token bound to scope via AAD.
// Returns an error if s is nil/unconfigured, scope is invalid, or cur violates structural invariants.
func (s *Sealer) Seal(cur Cursor, scope Scope) (string, error) {
	if s == nil || s.keyring == nil {
		return "", sealerUnavailableError()
	}
	if !scope.Valid() {
		return "", errors.New("pagination: Seal requires a valid Scope")
	}
	plaintext, err := marshalCursor(cur)
	if err != nil {
		return "", err
	}
	kid := s.keyring.CurrentID()
	if kid == "" || len(kid) > maxCursorKeyIDLen {
		return "", fmt.Errorf("pagination: keyring active key id length %d out of range [1, %d]", len(kid), maxCursorKeyIDLen)
	}
	aad := buildCursorEnvelopeAAD(cursorEnvelopeVersion, kid, scope)
	env, err := s.keyring.Encrypt(CursorPurpose, plaintext, aad)
	if err != nil {
		return "", fmt.Errorf("pagination: seal cursor: %w", err)
	}
	sealedBytes, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil {
		return "", fmt.Errorf("pagination: decode sealed ciphertext: %w", err)
	}
	if env.Kid == "" || len(env.Kid) > maxCursorKeyIDLen {
		return "", fmt.Errorf("pagination: envelope key id length %d out of range [1, %d]", len(env.Kid), maxCursorKeyIDLen)
	}
	raw := make([]byte, 0, 2+len(env.Kid)+len(sealedBytes))
	raw = append(raw, cursorEnvelopeVersion)
	raw = appendBoundedUint8(raw, len(env.Kid))
	raw = append(raw, env.Kid...)
	raw = append(raw, sealedBytes...)
	if encodedLen := base64.RawURLEncoding.EncodedLen(len(raw)); encodedLen > maxEncodedTokenLen {
		return "", fmt.Errorf("pagination: sealed cursor token length %d exceeds maximum %d", encodedLen, maxEncodedTokenLen)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// Open authenticates and decrypts an opaque page token against scope.
// An empty token returns (nil, nil) after verifying s and scope are valid.
// Malformed, oversized, tampered, unknown-key, or scope-mismatched tokens return
// apperr.KindInvalidInput with CodeInvalidPageToken on field "page_token".
func (s *Sealer) Open(token string, scope Scope) (*Cursor, error) {
	if s == nil || s.keyring == nil {
		return nil, sealerUnavailableError()
	}
	if !scope.Valid() {
		return nil, errors.New("pagination: Open requires a valid Scope")
	}
	if token == "" {
		return nil, nil //nolint:nilnil // Empty page token intentionally represents Page 1 with no cursor.
	}
	if len(token) > maxEncodedTokenLen || strings.ContainsAny(token, "=\r\n\t ") {
		return nil, InvalidPageTokenError()
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) < minEnvelopeHeaderLen {
		return nil, InvalidPageTokenError()
	}
	ver := raw[0]
	if ver != cursorEnvelopeVersion {
		return nil, InvalidPageTokenError()
	}
	kidLen := int(raw[1])
	if kidLen == 0 || len(raw) <= 2+kidLen {
		return nil, InvalidPageTokenError()
	}
	kid := string(raw[2 : 2+kidLen])
	sealed := raw[2+kidLen:]
	env := kcrypto.SealedEnvelope{
		V:   keyringEnvelopeVer,
		Kid: kid,
		CT:  base64.StdEncoding.EncodeToString(sealed),
	}
	aad := buildCursorEnvelopeAAD(ver, kid, scope)
	plaintext, err := s.keyring.Decrypt(CursorPurpose, env, aad)
	if err != nil {
		return nil, InvalidPageTokenError()
	}
	cur, err := unmarshalCursor(plaintext)
	if err != nil {
		return nil, InvalidPageTokenError()
	}
	return cur, nil
}

func buildCursorEnvelopeAAD(version byte, kid string, scope Scope) string {
	var sb strings.Builder
	sb.WriteString("v")
	sb.WriteString(strconv.Itoa(int(version)))
	sb.WriteByte('|')
	writeFramedPart(&sb, kid)
	sb.WriteByte('|')
	sb.WriteString(scope.canonicalAAD())
	return sb.String()
}
