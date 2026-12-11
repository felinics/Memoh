package pagination

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"
	"uuid"
)

const (
	valueKindNone uint8 = 0
	valueKindTime uint8 = 1
	valueKindInt  uint8 = 2
	valueKindText uint8 = 3
	valueKindBool uint8 = 4

	keyKindUUID     uint8 = 1
	keyKindString   uint8 = 2
	keyKindInt      uint8 = 3
	keyKindBytes    uint8 = 4
	keyKindKeys     uint8 = 5
	keyKindByteKeys uint8 = 6

	flagDirMask        byte = 0x03
	flagIsNull         byte = 0x04
	flagValueKindShift      = 3
	flagValueKindMask  byte = 0x38
	flagReservedMask   byte = 0xC0

	maxCursorStringLen   = 1024
	maxCursorBytesLen    = 1024
	maxCompositeKeyParts = 16
	uuidByteLen          = 16
	minSafeCursorUnixSec = -9_000_000_000_000
	maxSafeCursorUnixSec = 9_000_000_000_000
)

// Cursor carries the decoded, strongly typed boundary values of an opaque keyset page token.
//
// Invariants enforced by Sealer.Seal and Sealer.Open:
//   - Dir must be DirectionForward or DirectionBackward.
//   - At most one primary sort value (Time, Int, Text, Bool) may be set.
//   - When IsNull is true, no primary sort value may be set.
//   - Exactly one unique tiebreaker key (UUID, StringKey, IntKey, BytesKey, Keys, or ByteKeys) must be set.
//   - Timestamps serialize as exact int64 Unix epoch microseconds (UTC).
type Cursor struct {
	// Dir specifies whether the token requests forward (next) or backward (previous) traversal.
	Dir Direction
	// IsNull marks a boundary row whose nullable primary sort column was SQL NULL.
	IsNull bool
	// Time holds a UTC timestamp primary sort value at exact microsecond precision.
	Time *time.Time
	// Int holds an integer primary sort value.
	Int *int64
	// Text holds a canonical string primary sort value (preserving empty string vs nil).
	Text *string
	// Bool holds a boolean primary sort value (preserving false vs nil).
	Bool *bool
	// UUID holds a 16-byte non-nil UUID unique tiebreaker key.
	UUID *uuid.UUID
	// StringKey holds a single non-empty string unique tiebreaker key.
	StringKey string
	// IntKey holds a single int64 unique tiebreaker key (preserving zero and negative values).
	IntKey *int64
	// BytesKey holds a single non-empty raw byte slice unique tiebreaker key.
	BytesKey []byte
	// Keys holds a composite string unique tiebreaker tuple (1 to 16 elements; elements may be empty).
	Keys []string
	// ByteKeys holds a composite binary unique tiebreaker tuple (1 to 16 elements; elements may be empty).
	ByteKeys [][]byte
}

// TimeUUIDCursor builds a Cursor for a non-null (timestamp, uuid) sort key.
func TimeUUIDCursor(ts time.Time, id uuid.UUID) Cursor {
	return Cursor{Time: new(ts.UTC()), UUID: new(id)}
}

// NullableTimeUUIDCursor builds a Cursor for a nullable (timestamp, uuid) sort key.
func NullableTimeUUIDCursor(ts *time.Time, id uuid.UUID) Cursor {
	if ts == nil {
		return Cursor{IsNull: true, UUID: new(id)}
	}
	return Cursor{Time: new(ts.UTC()), UUID: new(id)}
}

// IntUUIDCursor builds a Cursor for a non-null (int64, uuid) sort key.
func IntUUIDCursor(val int64, id uuid.UUID) Cursor {
	return Cursor{Int: new(val), UUID: new(id)}
}

// NullableIntUUIDCursor builds a Cursor for a nullable (int64, uuid) sort key.
func NullableIntUUIDCursor(val *int64, id uuid.UUID) Cursor {
	if val == nil {
		return Cursor{IsNull: true, UUID: new(id)}
	}
	return Cursor{Int: new(*val), UUID: new(id)}
}

// TextUUIDCursor builds a Cursor for a non-null (text, uuid) sort key.
func TextUUIDCursor(val string, id uuid.UUID) Cursor {
	return Cursor{Text: new(val), UUID: new(id)}
}

// NullableTextUUIDCursor builds a Cursor for a nullable (text, uuid) sort key.
func NullableTextUUIDCursor(val *string, id uuid.UUID) Cursor {
	if val == nil {
		return Cursor{IsNull: true, UUID: new(id)}
	}
	return Cursor{Text: new(*val), UUID: new(id)}
}

// BoolUUIDCursor builds a Cursor for a non-null (bool, uuid) sort key.
func BoolUUIDCursor(val bool, id uuid.UUID) Cursor {
	return Cursor{Bool: new(val), UUID: new(id)}
}

// TimeStringKeyCursor builds a Cursor for a non-null (timestamp, string key) sort key.
func TimeStringKeyCursor(ts time.Time, key string) Cursor {
	return Cursor{Time: new(ts.UTC()), StringKey: key}
}

// NullableTimeStringKeyCursor builds a Cursor for a nullable (timestamp, string key) sort key.
func NullableTimeStringKeyCursor(ts *time.Time, key string) Cursor {
	if ts == nil {
		return Cursor{IsNull: true, StringKey: key}
	}
	return Cursor{Time: new(ts.UTC()), StringKey: key}
}

// TimeBytesKeyCursor builds a Cursor for a non-null (timestamp, raw bytes key) sort key.
func TimeBytesKeyCursor(ts time.Time, key []byte) Cursor {
	return Cursor{Time: new(ts.UTC()), BytesKey: bytes.Clone(key)}
}

// TimeKeysCursor builds a Cursor for a non-null (timestamp, composite string keys) sort key.
func TimeKeysCursor(ts time.Time, keys ...string) Cursor {
	return Cursor{Time: new(ts.UTC()), Keys: slices.Clone(keys)}
}

// TimeByteKeysCursor builds a Cursor for a non-null (timestamp, composite binary keys) sort key.
func TimeByteKeysCursor(ts time.Time, keys ...[]byte) Cursor {
	return Cursor{Time: new(ts.UTC()), ByteKeys: cloneByteSlices(keys)}
}

// NullableTimeByteKeysCursor builds a Cursor for a nullable (timestamp, composite binary keys) sort key.
func NullableTimeByteKeysCursor(ts *time.Time, keys ...[]byte) Cursor {
	if ts == nil {
		return Cursor{IsNull: true, ByteKeys: cloneByteSlices(keys)}
	}
	return Cursor{Time: new(ts.UTC()), ByteKeys: cloneByteSlices(keys)}
}

// UUIDKeyCursor builds a PK-only Cursor keyed by UUID.
func UUIDKeyCursor(id uuid.UUID) Cursor {
	return Cursor{UUID: new(id)}
}

// StringKeyCursor builds a PK-only Cursor keyed by a single string.
func StringKeyCursor(key string) Cursor {
	return Cursor{StringKey: key}
}

// IntKeyCursor builds a PK-only Cursor keyed by an int64 sequence or revision.
func IntKeyCursor(key int64) Cursor {
	return Cursor{IntKey: new(key)}
}

// BytesKeyCursor builds a PK-only Cursor keyed by a raw byte slice.
func BytesKeyCursor(key []byte) Cursor {
	return Cursor{BytesKey: bytes.Clone(key)}
}

// IsBackward reports whether c requests backward traversal.
func (c *Cursor) IsBackward() bool {
	return c != nil && c.Dir == DirectionBackward
}

// DirectionOrForward returns c.Dir when c is non-nil and valid, or DirectionForward otherwise.
func (c *Cursor) DirectionOrForward() Direction {
	if c == nil || !c.Dir.Valid() {
		return DirectionForward
	}
	return c.Dir
}

// IsNullValue reports whether c marks a boundary row whose nullable primary sort column was SQL NULL.
func (c *Cursor) IsNullValue() bool {
	return c != nil && c.IsNull
}

// TimeParam returns a copy of the UTC timestamp primary value, or nil when absent.
func (c *Cursor) TimeParam() *time.Time {
	if c == nil || c.Time == nil {
		return nil
	}
	return new(c.Time.UTC())
}

// IntParam returns a copy of the int64 primary value, or nil when absent.
func (c *Cursor) IntParam() *int64 {
	if c == nil || c.Int == nil {
		return nil
	}
	return new(*c.Int)
}

// TextParam returns a copy of the string primary value, or nil when absent.
func (c *Cursor) TextParam() *string {
	if c == nil || c.Text == nil {
		return nil
	}
	return new(*c.Text)
}

// BoolParam returns a copy of the bool primary value, or nil when absent.
func (c *Cursor) BoolParam() *bool {
	if c == nil || c.Bool == nil {
		return nil
	}
	return new(*c.Bool)
}

// UUIDParam returns a copy of the UUID tiebreaker, or nil when absent or zero.
func (c *Cursor) UUIDParam() *uuid.UUID {
	if c == nil || c.UUID == nil || *c.UUID == uuid.Nil() {
		return nil
	}
	return new(*c.UUID)
}

// StringKeyParam returns the single string tiebreaker, or empty string when absent.
func (c *Cursor) StringKeyParam() string {
	if c == nil {
		return ""
	}
	return c.StringKey
}

// IntKeyParam returns a copy of the int64 tiebreaker, or nil when absent.
func (c *Cursor) IntKeyParam() *int64 {
	if c == nil || c.IntKey == nil {
		return nil
	}
	return new(*c.IntKey)
}

// BytesKeyParam returns a defensive copy of the raw byte tiebreaker, or nil when absent.
func (c *Cursor) BytesKeyParam() []byte {
	if c == nil || len(c.BytesKey) == 0 {
		return nil
	}
	return bytes.Clone(c.BytesKey)
}

// KeysParam returns a defensive copy of the composite string tiebreaker tuple, or nil when absent.
func (c *Cursor) KeysParam() []string {
	if c == nil || len(c.Keys) == 0 {
		return nil
	}
	return slices.Clone(c.Keys)
}

// ByteKeysParam returns a defensive deep copy of the composite binary tiebreaker tuple, or nil when absent.
func (c *Cursor) ByteKeysParam() [][]byte {
	if c == nil || len(c.ByteKeys) == 0 {
		return nil
	}
	return cloneByteSlices(c.ByteKeys)
}

// RequireTime verifies that a non-nil cursor carries a timestamp primary value (or IsNull when nullable is true).
func (c *Cursor) RequireTime(nullable bool) error {
	return c.requirePrimary(c != nil && c.Time != nil, nullable)
}

// RequireInt verifies that a non-nil cursor carries an int64 primary value (or IsNull when nullable is true).
func (c *Cursor) RequireInt(nullable bool) error {
	return c.requirePrimary(c != nil && c.Int != nil, nullable)
}

// RequireText verifies that a non-nil cursor carries a string primary value (or IsNull when nullable is true).
func (c *Cursor) RequireText(nullable bool) error {
	return c.requirePrimary(c != nil && c.Text != nil, nullable)
}

// RequireBool verifies that a non-nil cursor carries a bool primary value (or IsNull when nullable is true).
func (c *Cursor) RequireBool(nullable bool) error {
	return c.requirePrimary(c != nil && c.Bool != nil, nullable)
}

// RequireNoPrimaryValue verifies that a non-nil PK-only cursor carries no primary sort value and IsNull is false.
func (c *Cursor) RequireNoPrimaryValue() error {
	if c == nil {
		return nil
	}
	if c.IsNull || c.Time != nil || c.Int != nil || c.Text != nil || c.Bool != nil {
		return InvalidPageTokenError()
	}
	return nil
}

// RequireUUID verifies that a non-nil cursor carries a non-zero UUID tiebreaker.
func (c *Cursor) RequireUUID() error {
	if c == nil {
		return nil
	}
	if c.UUID == nil || *c.UUID == uuid.Nil() {
		return InvalidPageTokenError()
	}
	return nil
}

// RequireStringKey verifies that a non-nil cursor carries a non-empty single string tiebreaker.
func (c *Cursor) RequireStringKey() error {
	if c == nil {
		return nil
	}
	if c.StringKey == "" {
		return InvalidPageTokenError()
	}
	return nil
}

// RequireIntKey verifies that a non-nil cursor carries an int64 tiebreaker.
func (c *Cursor) RequireIntKey() error {
	if c == nil {
		return nil
	}
	if c.IntKey == nil {
		return InvalidPageTokenError()
	}
	return nil
}

// RequireBytesKey verifies that a non-nil cursor carries a non-empty single byte slice tiebreaker.
func (c *Cursor) RequireBytesKey() error {
	if c == nil {
		return nil
	}
	if len(c.BytesKey) == 0 {
		return InvalidPageTokenError()
	}
	return nil
}

// RequireKeys verifies that a non-nil cursor carries a composite string tiebreaker with exact arity.
func (c *Cursor) RequireKeys(arity int) error {
	if c == nil {
		return nil
	}
	if arity <= 0 || len(c.Keys) != arity {
		return InvalidPageTokenError()
	}
	return nil
}

// RequireByteKeys verifies that a non-nil cursor carries a composite binary tiebreaker with exact arity.
func (c *Cursor) RequireByteKeys(arity int) error {
	if c == nil {
		return nil
	}
	if arity <= 0 || len(c.ByteKeys) != arity {
		return InvalidPageTokenError()
	}
	return nil
}

func (c *Cursor) requirePrimary(present, nullable bool) error {
	if c == nil {
		return nil
	}
	if c.IsNull {
		if nullable {
			return nil
		}
		return InvalidPageTokenError()
	}
	if !present {
		return InvalidPageTokenError()
	}
	return nil
}

func marshalCursor(cur Cursor) ([]byte, error) {
	if !cur.Dir.Valid() {
		return nil, errors.New("pagination: cursor direction must be forward or backward")
	}
	valKind, err := resolveCursorValueKind(cur)
	if err != nil {
		return nil, err
	}
	keyKind, err := resolveCursorKeyKind(cur)
	if err != nil {
		return nil, err
	}

	flags := byte(cur.Dir) & flagDirMask
	if cur.IsNull {
		flags |= flagIsNull
	}
	flags |= (valKind << flagValueKindShift) & flagValueKindMask

	buf := make([]byte, 0, 48)
	buf = append(buf, flags, keyKind)
	buf, err = appendCursorPrimaryValue(buf, valKind, cur)
	if err != nil {
		return nil, err
	}
	return appendCursorKey(buf, keyKind, cur)
}

func resolveCursorValueKind(cur Cursor) (uint8, error) {
	count := 0
	kind := valueKindNone
	if cur.Time != nil {
		count++
		kind = valueKindTime
	}
	if cur.Int != nil {
		count++
		kind = valueKindInt
	}
	if cur.Text != nil {
		count++
		kind = valueKindText
	}
	if cur.Bool != nil {
		count++
		kind = valueKindBool
	}
	if count > 1 {
		return 0, errors.New("pagination: cursor must set at most one primary sort value")
	}
	if cur.IsNull && count > 0 {
		return 0, errors.New("pagination: null cursor must not carry a primary sort value")
	}
	return kind, nil
}

func resolveCursorKeyKind(cur Cursor) (uint8, error) {
	count := 0
	var kind uint8
	if cur.UUID != nil {
		if *cur.UUID == uuid.Nil() {
			return 0, errors.New("pagination: cursor UUID tiebreaker must not be nil UUID")
		}
		count++
		kind = keyKindUUID
	}
	if cur.StringKey != "" {
		count++
		kind = keyKindString
	}
	if cur.IntKey != nil {
		count++
		kind = keyKindInt
	}
	if len(cur.BytesKey) > 0 {
		count++
		kind = keyKindBytes
	}
	if len(cur.Keys) > 0 {
		count++
		kind = keyKindKeys
	}
	if len(cur.ByteKeys) > 0 {
		count++
		kind = keyKindByteKeys
	}
	if count != 1 {
		return 0, errors.New("pagination: cursor must set exactly one tiebreaker key")
	}
	return kind, nil
}

func appendCursorPrimaryValue(buf []byte, kind uint8, cur Cursor) ([]byte, error) {
	switch kind {
	case valueKindNone:
		return buf, nil
	case valueKindTime:
		return appendCursorTime(buf, *cur.Time)
	case valueKindInt:
		return appendInt64BE(buf, *cur.Int), nil
	case valueKindText:
		return appendLenPrefixedString(buf, *cur.Text)
	case valueKindBool:
		if *cur.Bool {
			return append(buf, 1), nil
		}
		return append(buf, 0), nil
	default:
		return nil, fmt.Errorf("pagination: unsupported value kind %d", kind)
	}
}

func appendCursorKey(buf []byte, kind uint8, cur Cursor) ([]byte, error) {
	switch kind {
	case keyKindUUID:
		return append(buf, cur.UUID[:]...), nil
	case keyKindString:
		return appendLenPrefixedString(buf, cur.StringKey)
	case keyKindInt:
		return appendInt64BE(buf, *cur.IntKey), nil
	case keyKindBytes:
		return appendLenPrefixedBytes(buf, cur.BytesKey)
	case keyKindKeys:
		return appendCompositeStrings(buf, cur.Keys)
	case keyKindByteKeys:
		return appendCompositeBytes(buf, cur.ByteKeys)
	default:
		return nil, fmt.Errorf("pagination: unsupported key kind %d", kind)
	}
}

func appendCursorTime(buf []byte, ts time.Time) ([]byte, error) {
	sec := ts.Unix()
	if sec < minSafeCursorUnixSec || sec > maxSafeCursorUnixSec {
		return nil, errors.New("pagination: timestamp outside representable microsecond range")
	}
	return appendInt64BE(buf, ts.UnixMicro()), nil
}

func appendCompositeStrings(buf []byte, parts []string) ([]byte, error) {
	if len(parts) == 0 || len(parts) > maxCompositeKeyParts {
		return nil, errors.New("pagination: composite string key count out of range")
	}
	buf = appendBoundedUint8(buf, len(parts))
	var err error
	for _, p := range parts {
		buf, err = appendLenPrefixedString(buf, p)
		if err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func appendCompositeBytes(buf []byte, parts [][]byte) ([]byte, error) {
	if len(parts) == 0 || len(parts) > maxCompositeKeyParts {
		return nil, errors.New("pagination: composite binary key count out of range")
	}
	buf = appendBoundedUint8(buf, len(parts))
	var err error
	for _, p := range parts {
		buf, err = appendLenPrefixedBytes(buf, p)
		if err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func appendLenPrefixedString(buf []byte, s string) ([]byte, error) {
	if len(s) > maxCursorStringLen {
		return nil, errors.New("pagination: cursor string exceeds maximum length")
	}
	buf = appendBoundedUint16BE(buf, len(s))
	return append(buf, s...), nil
}

func appendLenPrefixedBytes(buf, data []byte) ([]byte, error) {
	if len(data) > maxCursorBytesLen {
		return nil, errors.New("pagination: cursor byte slice exceeds maximum length")
	}
	buf = appendBoundedUint16BE(buf, len(data))
	return append(buf, data...), nil
}

func appendBoundedUint8(buf []byte, n int) []byte {
	var raw [8]byte
	_, _ = binary.Encode(raw[:], binary.BigEndian, int64(n))
	return append(buf, raw[7])
}

func appendBoundedUint16BE(buf []byte, n int) []byte {
	var raw [8]byte
	_, _ = binary.Encode(raw[:], binary.BigEndian, int64(n))
	return append(buf, raw[6], raw[7])
}

func appendInt64BE(buf []byte, v int64) []byte {
	out, _ := binary.Append(buf, binary.BigEndian, v)
	return out
}

func unmarshalCursor(raw []byte) (*Cursor, error) {
	cur, valKind, keyKind, err := parseCursorHeader(raw)
	if err != nil {
		return nil, err
	}
	rest, err := decodeCursorPrimaryValue(raw[2:], valKind, cur)
	if err != nil {
		return nil, err
	}
	rest, err = decodeCursorKey(rest, keyKind, cur)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, errors.New("cursor contains trailing bytes")
	}
	return cur, nil
}

func parseCursorHeader(raw []byte) (*Cursor, uint8, uint8, error) {
	if len(raw) < 2 {
		return nil, 0, 0, errors.New("cursor plaintext too short")
	}
	flags := raw[0]
	keyKind := raw[1]
	if flags&flagReservedMask != 0 {
		return nil, 0, 0, errors.New("cursor reserved flag set")
	}
	dir := Direction(flags & flagDirMask)
	if !dir.Valid() {
		return nil, 0, 0, errors.New("invalid cursor direction")
	}
	isNull := (flags & flagIsNull) != 0
	valKind := (flags & flagValueKindMask) >> flagValueKindShift
	if isNull && valKind != valueKindNone {
		return nil, 0, 0, errors.New("null cursor carries primary value")
	}
	return &Cursor{Dir: dir, IsNull: isNull}, valKind, keyKind, nil
}

func decodeCursorPrimaryValue(rest []byte, kind uint8, cur *Cursor) ([]byte, error) {
	switch kind {
	case valueKindNone:
		return rest, nil
	case valueKindTime:
		ts, next, err := readCursorTime(rest)
		if err != nil {
			return nil, err
		}
		cur.Time = &ts
		return next, nil
	case valueKindInt:
		v, next, err := readInt64BE(rest)
		if err != nil {
			return nil, err
		}
		cur.Int = &v
		return next, nil
	case valueKindText:
		s, next, err := readLenPrefixedString(rest)
		if err != nil {
			return nil, err
		}
		cur.Text = &s
		return next, nil
	case valueKindBool:
		if len(rest) < 1 || (rest[0] != 0 && rest[0] != 1) {
			return nil, errors.New("invalid cursor bool byte")
		}
		b := rest[0] == 1
		cur.Bool = &b
		return rest[1:], nil
	default:
		return nil, errors.New("unsupported cursor value kind")
	}
}

func decodeCursorKey(rest []byte, kind uint8, cur *Cursor) ([]byte, error) {
	switch kind {
	case keyKindUUID:
		return decodeUUIDKey(rest, cur)
	case keyKindString:
		return decodeStringKey(rest, cur)
	case keyKindInt:
		return decodeIntKey(rest, cur)
	case keyKindBytes:
		return decodeBytesKey(rest, cur)
	case keyKindKeys:
		keys, next, err := readCompositeStrings(rest)
		if err != nil {
			return nil, err
		}
		cur.Keys = keys
		return next, nil
	case keyKindByteKeys:
		keys, next, err := readCompositeBytes(rest)
		if err != nil {
			return nil, err
		}
		cur.ByteKeys = keys
		return next, nil
	default:
		return nil, errors.New("unsupported cursor key kind")
	}
}

func decodeUUIDKey(rest []byte, cur *Cursor) ([]byte, error) {
	if len(rest) < uuidByteLen {
		return nil, errors.New("truncated cursor UUID")
	}
	var id uuid.UUID
	copy(id[:], rest[:uuidByteLen])
	if id == uuid.Nil() {
		return nil, errors.New("nil cursor UUID")
	}
	cur.UUID = &id
	return rest[uuidByteLen:], nil
}

func decodeStringKey(rest []byte, cur *Cursor) ([]byte, error) {
	s, next, err := readLenPrefixedString(rest)
	if err != nil || s == "" {
		return nil, errors.New("invalid cursor string key")
	}
	cur.StringKey = s
	return next, nil
}

func decodeIntKey(rest []byte, cur *Cursor) ([]byte, error) {
	v, next, err := readInt64BE(rest)
	if err != nil {
		return nil, err
	}
	cur.IntKey = &v
	return next, nil
}

func decodeBytesKey(rest []byte, cur *Cursor) ([]byte, error) {
	b, next, err := readLenPrefixedBytes(rest)
	if err != nil || len(b) == 0 {
		return nil, errors.New("invalid cursor bytes key")
	}
	cur.BytesKey = b
	return next, nil
}

func readCursorTime(rest []byte) (time.Time, []byte, error) {
	usec, next, err := readInt64BE(rest)
	if err != nil {
		return time.Time{}, nil, err
	}
	return time.UnixMicro(usec).UTC(), next, nil
}

func readInt64BE(rest []byte) (int64, []byte, error) {
	if len(rest) < 8 {
		return 0, nil, errors.New("truncated int64")
	}
	var v int64
	if _, err := binary.Decode(rest[:8], binary.BigEndian, &v); err != nil {
		return 0, nil, err
	}
	return v, rest[8:], nil
}

func readLenPrefixedString(rest []byte) (string, []byte, error) {
	b, next, err := readLenPrefixedBytes(rest)
	if err != nil {
		return "", nil, err
	}
	return string(b), next, nil
}

func readLenPrefixedBytes(rest []byte) ([]byte, []byte, error) {
	if len(rest) < 2 {
		return nil, nil, errors.New("truncated length prefix")
	}
	n := int(binary.BigEndian.Uint16(rest[:2]))
	if n > maxCursorBytesLen || len(rest)-2 < n {
		return nil, nil, errors.New("invalid length-prefixed field")
	}
	out := bytes.Clone(rest[2 : 2+n])
	return out, rest[2+n:], nil
}

func readCompositeStrings(rest []byte) ([]string, []byte, error) {
	if len(rest) < 1 {
		return nil, nil, errors.New("truncated composite string count")
	}
	count := int(rest[0])
	if count == 0 || count > maxCompositeKeyParts {
		return nil, nil, errors.New("invalid composite string count")
	}
	cur := rest[1:]
	out := make([]string, count)
	for i := range count {
		s, next, err := readLenPrefixedString(cur)
		if err != nil {
			return nil, nil, err
		}
		out[i] = s
		cur = next
	}
	return out, cur, nil
}

func readCompositeBytes(rest []byte) ([][]byte, []byte, error) {
	if len(rest) < 1 {
		return nil, nil, errors.New("truncated composite bytes count")
	}
	count := int(rest[0])
	if count == 0 || count > maxCompositeKeyParts {
		return nil, nil, errors.New("invalid composite bytes count")
	}
	cur := rest[1:]
	out := make([][]byte, count)
	for i := range count {
		b, next, err := readLenPrefixedBytes(cur)
		if err != nil {
			return nil, nil, err
		}
		out[i] = b
		cur = next
	}
	return out, cur, nil
}

func cloneByteSlices(src [][]byte) [][]byte {
	if len(src) == 0 {
		return nil
	}
	out := make([][]byte, len(src))
	for i, part := range src {
		out[i] = bytes.Clone(part)
	}
	return out
}
