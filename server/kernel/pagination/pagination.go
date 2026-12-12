// Package pagination provides domain-neutral page-size validation, LIKE escaping,
// half-open time-range validation, AEAD+AAD opaque keyset cursor sealing,
// and bidirectional page finalization helpers.
package pagination

import (
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// DefaultPageSize is the standard default page size for paginated list queries.
	DefaultPageSize int32 = 50
	// MaxPageSize is the standard upper bound for paginated list queries.
	MaxPageSize int32 = 200

	// CodeInvalidPageSize is the canonical apperr code returned when page_size is negative.
	CodeInvalidPageSize = "pagination.invalid_page_size"
	// CodeInvalidPageToken is the canonical apperr code returned for malformed, tampered, or scope-mismatched page tokens.
	CodeInvalidPageToken = "pagination.invalid_page_token"
	// CodeInvalidTimeRange is the canonical apperr code returned when a half-open [from, to) time window is invalid.
	CodeInvalidTimeRange = "pagination.invalid_time_range"
	// CodeInvalidSortField is the canonical apperr code returned when a requested sort field is unsupported.
	CodeInvalidSortField = "pagination.invalid_sort_field"
	// CodeInvalidSortDirection is the canonical apperr code returned when a requested sort direction is unsupported.
	CodeInvalidSortDirection = "pagination.invalid_sort_direction"
	// CodeCursorSealerUnavailable is the canonical apperr code returned when no pagination cursor sealer keyring is configured.
	CodeCursorSealerUnavailable = "pagination.cursor_sealer_unavailable"

	// CursorPurpose is the dedicated HKDF-SHA256 subkey derivation purpose for AEAD cursor sealing.
	CursorPurpose = "pagination.cursor.v1"
	// DefaultCursorKeyID is the default active key identifier for pagination cursor AEAD encryption.
	DefaultCursorKeyID = "v1"

	// DirectionForward traverses forward in canonical list order (emitted in next_page_token).
	DirectionForward Direction = 1
	// DirectionBackward traverses backward opposite canonical list order (emitted in prev_page_token).
	DirectionBackward Direction = 2

	// SortAsc orders rows ascending with ascending tiebreaker ordering.
	SortAsc SortDir = "asc"
	// SortDesc orders rows descending with descending tiebreaker ordering.
	SortDesc SortDir = "desc"
)

var likeEscaper = strings.NewReplacer(
	`\`, `\\`,
	`%`, `\%`,
	`_`, `\_`,
)

// Direction identifies whether a page token traverses forward (next_page_token) or backward (prev_page_token).
type Direction uint8

// SortDir specifies the canonical ordering direction for a list query's sort field.
type SortDir string

// Valid reports whether d is DirectionForward or DirectionBackward.
func (d Direction) Valid() bool {
	return d == DirectionForward || d == DirectionBackward
}

// String returns "fwd", "bwd", or an empty string for invalid directions.
func (d Direction) String() string {
	switch d {
	case DirectionForward:
		return "fwd"
	case DirectionBackward:
		return "bwd"
	default:
		return ""
	}
}

// Valid reports whether d is SortAsc or SortDesc.
func (d SortDir) Valid() bool {
	return d == SortAsc || d == SortDesc
}

// Opposite returns SortDesc for SortAsc, SortAsc for SortDesc, or empty for invalid directions.
func (d SortDir) Opposite() SortDir {
	switch d {
	case SortAsc:
		return SortDesc
	case SortDesc:
		return SortAsc
	default:
		return ""
	}
}

// ValidatePageSize validates a caller-supplied page_size:
// negative values return apperr.KindInvalidInput (CodeInvalidPageSize on field "page_size"),
// zero falls back to defaultSize, and values exceeding maxSize silently clamp to maxSize.
func ValidatePageSize(pageSize, defaultSize, maxSize int32) (int32, error) {
	if pageSize < 0 {
		return 0, apperr.FieldErrorWithParams(
			CodeInvalidPageSize,
			"page_size must not be negative",
			"page_size",
			apperr.ViolationMinValue,
			"must be greater than or equal to 0",
			map[string]string{"min": "0"},
		)
	}
	return ClampPageSize(pageSize, defaultSize, maxSize), nil
}

// ClampPageSize normalizes a requested page size to [1, maxSize], falling back to defaultSize when pageSize <= 0.
func ClampPageSize(pageSize, defaultSize, maxSize int32) int32 {
	if maxSize <= 0 {
		maxSize = MaxPageSize
	}
	if defaultSize <= 0 {
		defaultSize = DefaultPageSize
	}
	if defaultSize > maxSize {
		defaultSize = maxSize
	}
	if pageSize <= 0 {
		return defaultSize
	}
	if pageSize > maxSize {
		return maxSize
	}
	return pageSize
}

// ResolveSortDirection returns dir when valid, falls back to defaultDir when dir is empty,
// and returns InvalidSortDirectionError when neither produces a valid SortDir.
func ResolveSortDirection(dir, defaultDir SortDir) (SortDir, error) {
	if dir == "" {
		dir = defaultDir
	}
	if !dir.Valid() {
		return "", InvalidSortDirectionError()
	}
	return dir, nil
}

// EscapeLike escapes backslash, percent, and underscore metacharacters for SQL LIKE patterns using ESCAPE '\'.
func EscapeLike(raw string) string {
	return likeEscaper.Replace(raw)
}

// ValidateTimeRange enforces a valid half-open [from, to) time window when both bounds are provided.
func ValidateTimeRange(from, to *time.Time) error {
	if from != nil && to != nil && !from.Before(*to) {
		return apperr.FieldErrorWithParams(
			CodeInvalidTimeRange,
			"time range start must be before end",
			"to",
			apperr.ViolationMustBeAfter,
			"must be after start time",
			map[string]string{"target": "from"},
		)
	}
	return nil
}

// InvalidPageTokenError returns the canonical zero-oracle KindInvalidInput error for rejected page tokens.
func InvalidPageTokenError() error {
	return apperr.FieldError(
		CodeInvalidPageToken,
		"invalid page token",
		"page_token",
		apperr.ViolationInvalidFormat,
		"page token is invalid or does not match the current query",
	)
}

// InvalidSortFieldError returns the canonical KindInvalidInput error for an unsupported sort_field value.
func InvalidSortFieldError() error {
	return apperr.FieldError(
		CodeInvalidSortField,
		"unsupported sort field",
		"sort_field",
		apperr.ViolationInvalidEnum,
		"unsupported sort field",
	)
}

// InvalidSortDirectionError returns the canonical KindInvalidInput error for an unsupported sort_direction value.
func InvalidSortDirectionError() error {
	return apperr.FieldError(
		CodeInvalidSortDirection,
		"unsupported sort direction",
		"sort_direction",
		apperr.ViolationInvalidEnum,
		"unsupported sort direction",
	)
}

// TrimPage trims a pageSize+1 query result slice to at most pageSize items (clipping capacity)
// and reports whether additional rows existed beyond pageSize.
func TrimPage[T any](rows []T, pageSize int32) ([]T, bool) {
	if pageSize <= 0 {
		if len(rows) == 0 {
			return rows, false
		}
		return rows[:0:0], true
	}
	if len(rows) > int(pageSize) {
		n := int(pageSize)
		return rows[:n:n], true
	}
	return rows, false
}

func sealerUnavailableError() error {
	return apperr.New(apperr.KindInternal, CodeCursorSealerUnavailable, "pagination cursor sealer is not configured")
}
