// Package typeid implements TypeID-style compile-time typed IDs backed by 16-byte UUIDs.
package typeid

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"uuid"
)

const (
	alphabet          = "0123456789abcdefghjkmnpqrstvwxyz"
	uuidByteLen       = 16
	base32SuffixLen   = 26
	invalidBase32Byte = 0xFF
)

var decMap = func() [256]byte {
	var m [256]byte
	for i := range m {
		m[i] = invalidBase32Byte
	}
	for i := range len(alphabet) {
		m[alphabet[i]] = byte(i)
	}
	return m
}()

// Prefix binds a compile-time resource type to its lowercase ASCII prefix (e.g. "tnt", "usr").
type Prefix interface {
	// Prefix returns the lowercase ASCII resource prefix (without trailing underscore).
	Prefix() string
}

// ID is a zero-allocation 16-byte value type serialized externally as "<prefix>_<26-char base32>".
type ID[P Prefix] [uuidByteLen]byte

// NewV7 generates a time-ordered UUIDv7-backed typed ID.
func NewV7[P Prefix]() ID[P] {
	return ID[P](uuid.NewV7())
}

// NewV4 generates a random UUIDv4-backed typed ID for timestamp-sensitive entities.
func NewV4[P Prefix]() ID[P] {
	return ID[P](uuid.NewV4())
}

// FromUUID wraps a raw 16-byte stdlib uuid.UUID into ID[P].
func FromUUID[P Prefix](u uuid.UUID) ID[P] {
	return ID[P](u)
}

// Parse decodes "<prefix>_<26-char crockford base32>" and enforces the expected prefix P.
// For empty-tolerant text unmarshaling this delegates to UnmarshalText; use ParseStrict to reject empty and zero identifiers.
func Parse[P Prefix](s string) (ID[P], error) {
	var id ID[P]
	err := id.UnmarshalText([]byte(s))
	return id, err
}

// ParseStrict decodes a non-empty, non-zero "<prefix>_<26-char crockford base32>" identifier and enforces the expected prefix P.
func ParseStrict[P Prefix](s string) (ID[P], error) {
	var zero ID[P]
	if s == "" {
		return zero, errors.New("typeid: empty identifier")
	}
	id, err := Parse[P](s)
	if err != nil {
		return zero, err
	}
	if id.IsZero() {
		return zero, errors.New("typeid: zero identifier is not allowed")
	}
	return id, nil
}

// ParseAny strictly decodes a non-empty, non-zero "<prefix>_<26-char crockford base32>" identifier with any valid lowercase ASCII prefix.
func ParseAny(s string) (string, uuid.UUID, error) {
	if s == "" {
		return "", uuid.Nil(), errors.New("typeid: empty identifier")
	}
	pfx, suffix, ok := strings.CutLast(s, "_")
	if !ok {
		return "", uuid.Nil(), errors.New("typeid: missing prefix separator '_'")
	}
	if !isValidPrefix(pfx) {
		return "", uuid.Nil(), fmt.Errorf("typeid: invalid prefix %q", pfx)
	}
	if len(suffix) != base32SuffixLen {
		return "", uuid.Nil(), fmt.Errorf("typeid: invalid base32 suffix length %d", len(suffix))
	}
	raw, err := decodeBase32(suffix)
	if err != nil {
		return "", uuid.Nil(), err
	}
	if raw == [uuidByteLen]byte{} {
		return "", uuid.Nil(), errors.New("typeid: zero identifier is not allowed")
	}
	return pfx, uuid.UUID(raw), nil
}

func isValidPrefix(p string) bool {
	if p == "" || len(p) > 63 {
		return false
	}
	if p[0] < 'a' || p[0] > 'z' || p[len(p)-1] < 'a' || p[len(p)-1] > 'z' {
		return false
	}
	for i := range len(p) {
		c := p[i]
		if (c < 'a' || c > 'z') && c != '_' {
			return false
		}
	}
	return true
}

// UUID returns the underlying 16-byte stdlib uuid.UUID for zero-copy pgx/sqlc interop.
func (id ID[P]) UUID() uuid.UUID {
	return uuid.UUID(id)
}

// IsZero reports whether the ID is all zeros.
func (id ID[P]) IsZero() bool {
	return id == ID[P]{}
}

// Prefix returns the type's static string prefix.
func (id ID[P]) Prefix() string {
	var p P
	return p.Prefix()
}

// String formats the ID as "<prefix>_<26-char base32>", or empty string if zero.
func (id ID[P]) String() string {
	if id.IsZero() {
		return ""
	}
	b, _ := id.AppendText(nil)
	return string(b)
}

// AppendText implements encoding.TextAppender.
func (id ID[P]) AppendText(b []byte) ([]byte, error) {
	if id.IsZero() {
		return b, nil
	}
	pfx := id.Prefix()
	b = append(b, pfx...)
	b = append(b, '_')
	var enc [base32SuffixLen]byte
	encodeBase32(&enc, [uuidByteLen]byte(id))
	return append(b, enc[:]...), nil
}

// MarshalText implements encoding.TextMarshaler.
func (id ID[P]) MarshalText() ([]byte, error) {
	return id.AppendText(nil)
}

// UnmarshalText implements encoding.TextUnmarshaler with strict prefix and overflow checks.
func (id *ID[P]) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		*id = ID[P]{}
		return nil
	}
	s := string(text)
	prefix, suffix, ok := strings.CutLast(s, "_")
	if !ok || prefix == "" {
		return errors.New("typeid: missing prefix separator '_'")
	}
	var p P
	wantPrefix := p.Prefix()
	if prefix != wantPrefix {
		return fmt.Errorf("typeid: prefix mismatch: got %q, want %q", prefix, wantPrefix)
	}
	if len(suffix) != base32SuffixLen {
		return fmt.Errorf("typeid: invalid base32 suffix length %d", len(suffix))
	}
	raw, err := decodeBase32(suffix)
	if err != nil {
		return err
	}
	*id = ID[P](raw)
	return nil
}

// Value implements driver.Valuer as standard UUID string for generic database/sql drivers.
func (id ID[P]) Value() (driver.Value, error) {
	if id.IsZero() {
		return nil, nil //nolint:nilnil // driver.Valuer encodes SQL NULL as (nil, nil).
	}
	return uuid.UUID(id).String(), nil
}

// Scan implements sql.Scanner from 16-byte slice or UUID string.
func (id *ID[P]) Scan(src any) error {
	if src == nil {
		*id = ID[P]{}
		return nil
	}
	switch v := src.(type) {
	case []byte:
		if len(v) == uuidByteLen {
			copy(id[:], v)
			return nil
		}
		u, err := uuid.Parse(string(v))
		if err != nil {
			return err
		}
		*id = ID[P](u)
		return nil
	case string:
		u, err := uuid.Parse(v)
		if err != nil {
			return err
		}
		*id = ID[P](u)
		return nil
	default:
		return fmt.Errorf("typeid: unsupported Scan source %T", src)
	}
}

func encodeBase32(dst *[base32SuffixLen]byte, src [uuidByteLen]byte) {
	// 128 bits right-aligned into 26 * 5 = 130 bits (2 leading zero bits).
	dst[0] = alphabet[(src[0]&224)>>5]
	dst[1] = alphabet[src[0]&31]
	dst[2] = alphabet[(src[1]&248)>>3]
	dst[3] = alphabet[((src[1]&7)<<2)|((src[2]&192)>>6)]
	dst[4] = alphabet[(src[2]&62)>>1]
	dst[5] = alphabet[((src[2]&1)<<4)|((src[3]&240)>>4)]
	dst[6] = alphabet[((src[3]&15)<<1)|((src[4]&128)>>7)]
	dst[7] = alphabet[(src[4]&124)>>2]
	dst[8] = alphabet[((src[4]&3)<<3)|((src[5]&224)>>5)]
	dst[9] = alphabet[src[5]&31]
	dst[10] = alphabet[(src[6]&248)>>3]
	dst[11] = alphabet[((src[6]&7)<<2)|((src[7]&192)>>6)]
	dst[12] = alphabet[(src[7]&62)>>1]
	dst[13] = alphabet[((src[7]&1)<<4)|((src[8]&240)>>4)]
	dst[14] = alphabet[((src[8]&15)<<1)|((src[9]&128)>>7)]
	dst[15] = alphabet[(src[9]&124)>>2]
	dst[16] = alphabet[((src[9]&3)<<3)|((src[10]&224)>>5)]
	dst[17] = alphabet[src[10]&31]
	dst[18] = alphabet[(src[11]&248)>>3]
	dst[19] = alphabet[((src[11]&7)<<2)|((src[12]&192)>>6)]
	dst[20] = alphabet[(src[12]&62)>>1]
	dst[21] = alphabet[((src[12]&1)<<4)|((src[13]&240)>>4)]
	dst[22] = alphabet[((src[13]&15)<<1)|((src[14]&128)>>7)]
	dst[23] = alphabet[(src[14]&124)>>2]
	dst[24] = alphabet[((src[14]&3)<<3)|((src[15]&224)>>5)]
	dst[25] = alphabet[src[15]&31]
}

func decodeBase32(s string) ([uuidByteLen]byte, error) {
	var out [uuidByteLen]byte
	if s[0] > '7' {
		return out, errors.New("typeid: base32 overflow in leading character")
	}
	var v [base32SuffixLen]byte
	for i := range base32SuffixLen {
		d := decMap[s[i]]
		if d == invalidBase32Byte {
			return out, fmt.Errorf("typeid: invalid base32 character %q", s[i])
		}
		v[i] = d
	}
	out[0] = (v[0] << 5) | v[1]
	out[1] = (v[2] << 3) | (v[3] >> 2)
	out[2] = (v[3] << 6) | (v[4] << 1) | (v[5] >> 4)
	out[3] = (v[5] << 4) | (v[6] >> 1)
	out[4] = (v[6] << 7) | (v[7] << 2) | (v[8] >> 3)
	out[5] = (v[8] << 5) | v[9]
	out[6] = (v[10] << 3) | (v[11] >> 2)
	out[7] = (v[11] << 6) | (v[12] << 1) | (v[13] >> 4)
	out[8] = (v[13] << 4) | (v[14] >> 1)
	out[9] = (v[14] << 7) | (v[15] << 2) | (v[16] >> 3)
	out[10] = (v[16] << 5) | v[17]
	out[11] = (v[18] << 3) | (v[19] >> 2)
	out[12] = (v[19] << 6) | (v[20] << 1) | (v[21] >> 4)
	out[13] = (v[21] << 4) | (v[22] >> 1)
	out[14] = (v[22] << 7) | (v[23] << 2) | (v[24] >> 3)
	out[15] = (v[24] << 5) | v[25]
	return out, nil
}
