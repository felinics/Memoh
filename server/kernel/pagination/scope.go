package pagination

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"
)

const (
	// PrincipalStaffGlobal is the canonical principal scope for global staff-plane list endpoints.
	PrincipalStaffGlobal = "staff"
	// PrincipalPublic is the canonical principal scope for unauthenticated public list endpoints.
	PrincipalPublic = "public"

	filterTagNull   byte = 'N'
	filterTagString byte = 's'
	filterTagSlice  byte = 'S'
	filterTagInt64  byte = 'i'
	filterTagBool   byte = 'b'
	filterTagTime   byte = 't'
	filterTagUUID   byte = 'u'
	filterTagUUIDs  byte = 'U'
	filterTagBytes  byte = 'B'
)

// FilterHasher accumulates canonical, length-prefixed filter predicates into a SHA-256 digest
// for cursor AAD binding. Callers must never feed page_size or page_token into FilterHasher.
type FilterHasher struct {
	h hash.Hash
}

// Scope binds a cursor token to the request's endpoint procedure, caller authorization scope,
// canonical sort field, sort direction, and canonical filter digest.
// Scope is recomputed on every request and is never stored inside the opaque page token.
// page_size is intentionally excluded so callers may vary page_size across pages.
type Scope struct {
	procedure      string
	principalScope string
	sortField      string
	sortDir        SortDir
	filterDigest   string
}

// NewFilterHasher constructs a new canonical SHA-256 filter hasher for cursor AAD binding.
func NewFilterHasher() *FilterHasher {
	return &FilterHasher{h: sha256.New()}
}

// String feeds a named string filter value into the canonical filter digest.
func (f *FilterHasher) String(name, val string) *FilterHasher {
	f.writeFieldHeader(name, filterTagString)
	f.writeLenString(val)
	return f
}

// OptionalString feeds a named optional string filter into the digest, distinguishing nil from empty string.
func (f *FilterHasher) OptionalString(name string, val *string) *FilterHasher {
	if val == nil {
		f.writeFieldHeader(name, filterTagNull)
		return f
	}
	return f.String(name, *val)
}

// Strings feeds a named ordered string slice filter into the canonical filter digest.
func (f *FilterHasher) Strings(name string, vals []string) *FilterHasher {
	f.writeFieldHeader(name, filterTagSlice)
	f.writeLen(len(vals))
	for _, v := range vals {
		f.writeLenString(v)
	}
	return f
}

// StringSet feeds a named order-independent string set filter (sorted and deduplicated) into the digest.
func (f *FilterHasher) StringSet(name string, vals []string) *FilterHasher {
	if len(vals) == 0 {
		return f.Strings(name, nil)
	}
	cloned := slices.Clone(vals)
	slices.Sort(cloned)
	cloned = slices.Compact(cloned)
	return f.Strings(name, cloned)
}

// Int64 feeds a named int64 filter value into the canonical filter digest.
func (f *FilterHasher) Int64(name string, val int64) *FilterHasher {
	f.writeFieldHeader(name, filterTagInt64)
	f.writeInt64(val)
	return f
}

// OptionalInt64 feeds a named optional int64 filter into the digest, distinguishing nil from 0.
func (f *FilterHasher) OptionalInt64(name string, val *int64) *FilterHasher {
	if val == nil {
		f.writeFieldHeader(name, filterTagNull)
		return f
	}
	return f.Int64(name, *val)
}

// Bool feeds a named boolean filter value into the canonical filter digest.
func (f *FilterHasher) Bool(name string, val bool) *FilterHasher {
	f.writeFieldHeader(name, filterTagBool)
	if val {
		_, _ = f.h.Write([]byte{1})
	} else {
		_, _ = f.h.Write([]byte{0})
	}
	return f
}

// OptionalBool feeds a named optional boolean filter into the digest, distinguishing nil from false.
func (f *FilterHasher) OptionalBool(name string, val *bool) *FilterHasher {
	if val == nil {
		f.writeFieldHeader(name, filterTagNull)
		return f
	}
	return f.Bool(name, *val)
}

// Time feeds a named optional timestamp filter normalized to exact UTC epoch microseconds.
func (f *FilterHasher) Time(name string, val *time.Time) *FilterHasher {
	if val == nil {
		f.writeFieldHeader(name, filterTagNull)
		return f
	}
	f.writeFieldHeader(name, filterTagTime)
	f.writeInt64(val.UnixMicro())
	return f
}

// UUID feeds a named optional UUID filter into the canonical filter digest.
func (f *FilterHasher) UUID(name string, val *uuid.UUID) *FilterHasher {
	if val == nil {
		f.writeFieldHeader(name, filterTagNull)
		return f
	}
	f.writeFieldHeader(name, filterTagUUID)
	_, _ = f.h.Write(val[:])
	return f
}

// UUIDs feeds a named ordered UUID slice filter into the canonical filter digest.
func (f *FilterHasher) UUIDs(name string, vals []uuid.UUID) *FilterHasher {
	f.writeFieldHeader(name, filterTagUUIDs)
	f.writeLen(len(vals))
	for i := range vals {
		_, _ = f.h.Write(vals[i][:])
	}
	return f
}

// Bytes feeds a named optional byte slice filter into the digest, distinguishing nil from empty []byte{}.
func (f *FilterHasher) Bytes(name string, val []byte) *FilterHasher {
	if val == nil {
		f.writeFieldHeader(name, filterTagNull)
		return f
	}
	f.writeFieldHeader(name, filterTagBytes)
	f.writeLen(len(val))
	_, _ = f.h.Write(val)
	return f
}

// Hex returns the lowercase 64-character hex-encoded SHA-256 digest of all accumulated filter fields.
func (f *FilterHasher) Hex() string {
	if f == nil || f.h == nil {
		sum := sha256.Sum256(nil)
		return hex.EncodeToString(sum[:])
	}
	return hex.EncodeToString(f.h.Sum(nil))
}

func (f *FilterHasher) writeFieldHeader(name string, tag byte) {
	if f.h == nil {
		f.h = sha256.New()
	}
	f.writeLenString(name)
	_, _ = f.h.Write([]byte{tag})
}

func (f *FilterHasher) writeLenString(s string) {
	f.writeLen(len(s))
	_, _ = f.h.Write([]byte(s))
}

func (f *FilterHasher) writeLen(n int) {
	f.writeInt64(int64(n))
}

func (f *FilterHasher) writeInt64(v int64) {
	var buf [8]byte
	_, _ = binary.Encode(buf[:], binary.BigEndian, v)
	_, _ = f.h.Write(buf[:])
}

// BindScope validates and constructs a mandatory AAD Scope binding the endpoint procedure,
// principal authorization scope, canonical sort field, sort direction, and filter digest.
// Callers must never incorporate page_size into filterDigest.
func BindScope(procedure, principalScope, sortField string, sortDir SortDir, filterDigest string) (Scope, error) {
	proc := strings.TrimSpace(procedure)
	if proc == "" {
		return Scope{}, errors.New("pagination: scope procedure is required")
	}
	principal := strings.TrimSpace(principalScope)
	if principal == "" {
		return Scope{}, errors.New("pagination: scope principalScope is required")
	}
	field := strings.TrimSpace(sortField)
	if field == "" {
		return Scope{}, errors.New("pagination: scope sortField is required")
	}
	if !sortDir.Valid() {
		return Scope{}, errors.New("pagination: scope sortDir must be asc or desc")
	}
	return Scope{
		procedure:      proc,
		principalScope: principal,
		sortField:      field,
		sortDir:        sortDir,
		filterDigest:   strings.TrimSpace(filterDigest),
	}, nil
}

// PrincipalTenant formats a tenant-scoped principalScope ("tenant:<uuid>").
func PrincipalTenant(tenantID uuid.UUID) string {
	return "tenant:" + tenantID.String()
}

// PrincipalUser formats a user-scoped principalScope ("user:<uuid>").
func PrincipalUser(userID uuid.UUID) string {
	return "user:" + userID.String()
}

// PrincipalStaffUser formats a staff-personal principalScope ("staff_user:<uuid>").
func PrincipalStaffUser(staffUserID uuid.UUID) string {
	return "staff_user:" + staffUserID.String()
}

// Valid reports whether s carries all required non-empty AAD binding fields.
func (s Scope) Valid() bool {
	return s.procedure != "" && s.principalScope != "" && s.sortField != "" && s.sortDir.Valid()
}

// canonicalAAD encodes s into an injective length-prefixed framing string for AEAD AAD.
func (s Scope) canonicalAAD() string {
	var sb strings.Builder
	writeFramedPart(&sb, s.procedure)
	sb.WriteByte('|')
	writeFramedPart(&sb, s.principalScope)
	sb.WriteByte('|')
	writeFramedPart(&sb, s.sortField)
	sb.WriteByte('|')
	writeFramedPart(&sb, string(s.sortDir))
	sb.WriteByte('|')
	writeFramedPart(&sb, s.filterDigest)
	return sb.String()
}

func writeFramedPart(sb *strings.Builder, s string) {
	sb.WriteString(strconv.Itoa(len(s)))
	sb.WriteByte(':')
	sb.WriteString(s)
}
