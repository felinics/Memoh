package pagination

import (
	"context"
	"errors"
	"math"
	"strings"
	"uuid"
)

const (
	// CursorTime requires a non-null timestamp primary sort value and a UUID tiebreaker.
	CursorTime CursorKind = iota + 1
	// CursorNullableTime accepts a nullable timestamp primary sort value and requires a UUID tiebreaker.
	CursorNullableTime
	// CursorText requires a non-null text primary sort value and a UUID tiebreaker.
	CursorText
	// CursorInt requires a non-null int64 primary sort value and a UUID tiebreaker.
	CursorInt
	// CursorInt32 requires a non-null int32-bounded integer primary sort value and a UUID tiebreaker.
	CursorInt32
)

// ErrPageLimitOverflow means the clamped page size leaves no room for a lookahead row.
var ErrPageLimitOverflow = errors.New("pagination: page size exceeds int32 lookahead bound")

// CursorKind classifies the typed primary sort value stored alongside a UUID tiebreaker in a keyset cursor.
type CursorKind uint8

// SortAxis pairs a sort field's default ordering direction with its keyset cursor primary value kind.
type SortAxis struct {
	// DefaultDir is the canonical ordering direction applied when sort_direction is omitted.
	DefaultDir SortDir
	// Kind classifies the typed primary sort value validated when opening a cursor on this axis.
	Kind CursorKind
}

// SortSpec defines the default sort field and allowlisted sort axes for a keyset-paginated list endpoint.
type SortSpec struct {
	// DefaultField is the canonical sort field applied when sort_field is omitted.
	DefaultField string
	// Axes maps each allowlisted sort field name to its default direction and cursor payload kind.
	Axes map[string]SortAxis
}

// ListRequest configures page-size normalization, sort resolution, AAD scope binding,
// and cursor authentication for a keyset-paginated list query.
type ListRequest struct {
	// Procedure is the full RPC procedure path bound into cursor AAD.
	Procedure string
	// PrincipalScope is the caller authorization scope bound into cursor AAD.
	PrincipalScope string
	// Sort defines allowlisted sort axes for caller-sortable endpoints.
	// When Sort.Axes is empty, SortField, SortDirection, and CursorKind define a fixed ordering.
	Sort SortSpec
	// SortField is the caller-supplied sort field (when Sort.Axes is non-empty) or the fixed sort field name.
	SortField string
	// SortDirection is the caller-supplied sort direction (when Sort.Axes is non-empty) or the fixed sort direction.
	SortDirection SortDir
	// CursorKind classifies the expected primary cursor payload when Sort.Axes is empty (defaults to CursorTime).
	CursorKind CursorKind
	// OpenCursor optionally overrides UUID cursor opening for endpoints using non-UUID tiebreakers.
	OpenCursor func(sealer *Sealer, token string, scope Scope) (*Cursor, error)
	// FilterDigest is the canonical SHA-256 hex digest of active query filters.
	FilterDigest string
	// PageSize is the caller-requested page size.
	PageSize int32
	// DefaultPageSize overrides DefaultPageSize when positive.
	DefaultPageSize int32
	// MaxPageSize overrides MaxPageSize when positive.
	MaxPageSize int32
	// PageToken is the optional opaque cursor token supplied by the caller.
	PageToken string
}

// PreparedList holds the validated page size, lookahead limit, canonical sort axis,
// bound AAD scope, and authenticated cursor produced by PrepareList.
type PreparedList struct {
	// PageSize is the validated, clamped display page size.
	PageSize int32
	// Limit is PageSize + 1 for lookahead keyset fetches.
	Limit int32
	// SortField is the resolved canonical sort field name.
	SortField string
	// SortDir is the resolved canonical sort direction.
	SortDir SortDir
	// Scope is the bound AAD scope used to authenticate and seal page tokens.
	Scope Scope
	// Cursor is the authenticated input cursor, or nil on Page 1.
	Cursor *Cursor
}

// PrepareList validates page size, resolves sort ordering when req.Sort.Axes is populated,
// binds the AAD cursor scope, and authenticates req.PageToken before any database read executes.
// It returns ErrPageLimitOverflow if the lookahead limit would overflow int32.
func PrepareList(sealer *Sealer, req ListRequest) (PreparedList, error) {
	pageSize, err := ValidatePageSize(req.PageSize, req.DefaultPageSize, req.MaxPageSize)
	if err != nil {
		return PreparedList{}, err
	}
	if pageSize == math.MaxInt32 {
		return PreparedList{}, ErrPageLimitOverflow
	}
	sortField, sortDir, kind, err := resolveListSort(req)
	if err != nil {
		return PreparedList{}, err
	}
	scope, err := BindScope(req.Procedure, req.PrincipalScope, sortField, sortDir, req.FilterDigest)
	if err != nil {
		return PreparedList{}, err
	}
	cur, err := openListCursor(sealer, req, scope, kind)
	if err != nil {
		return PreparedList{}, err
	}
	return PreparedList{
		PageSize:  pageSize,
		Limit:     pageSize + 1,
		SortField: sortField,
		SortDir:   sortDir,
		Scope:     scope,
		Cursor:    cur,
	}, nil
}

// FetchPage executes fetch with plan.Cursor and finalizes the page with automatic Page 1 fallback
// when a backward walk returns a short leading page.
func FetchPage[T any](
	ctx context.Context,
	sealer *Sealer,
	plan PreparedList,
	fetch func(ctx context.Context, cur *Cursor) ([]T, error),
	cursorOf func(T) Cursor,
) (PageResult[T], error) {
	if fetch == nil {
		return PageResult[T]{}, errors.New("pagination: FetchPage requires a non-nil fetch callback")
	}
	rows, err := fetch(ctx, plan.Cursor)
	if err != nil {
		return PageResult[T]{}, err
	}
	return FinalizePageWithFallback(
		ctx,
		sealer,
		plan.Scope,
		plan.Cursor,
		rows,
		plan.PageSize,
		cursorOf,
		func(fbCtx context.Context) ([]T, error) {
			return fetch(fbCtx, nil)
		},
	)
}

// LowerTextUUIDCursor builds a case-folded text+UUID cursor matching SQL LOWER(col) ordering.
func LowerTextUUIDCursor(text string, id uuid.UUID) Cursor {
	return TextUUIDCursor(strings.ToLower(text), id)
}

func (s SortSpec) resolve(rawField string, rawDir SortDir) (string, SortDir, CursorKind, error) {
	field := strings.TrimSpace(rawField)
	if field == "" {
		field = s.DefaultField
	}
	axis, ok := s.Axes[field]
	if !ok {
		return "", "", 0, InvalidSortFieldError()
	}
	dir, err := ResolveSortDirection(rawDir, axis.DefaultDir)
	if err != nil {
		return "", "", 0, err
	}
	kind := axis.Kind
	if kind == 0 {
		kind = CursorTime
	}
	return field, dir, kind, nil
}

func resolveListSort(req ListRequest) (string, SortDir, CursorKind, error) {
	if len(req.Sort.Axes) > 0 {
		return req.Sort.resolve(req.SortField, req.SortDirection)
	}
	kind := req.CursorKind
	if kind == 0 {
		kind = CursorTime
	}
	return strings.TrimSpace(req.SortField), req.SortDirection, kind, nil
}

func openListCursor(sealer *Sealer, req ListRequest, scope Scope, kind CursorKind) (*Cursor, error) {
	if req.OpenCursor != nil {
		return req.OpenCursor(sealer, req.PageToken, scope)
	}
	return openUUIDCursor(sealer, req.PageToken, scope, kind)
}

func openUUIDCursor(sealer *Sealer, token string, scope Scope, kind CursorKind) (*Cursor, error) {
	cur, err := sealer.Open(token, scope)
	if err != nil || cur == nil {
		return cur, err
	}
	if err := cur.RequireUUID(); err != nil {
		return nil, err
	}
	if err := validateUUIDCursorValue(cur, kind); err != nil {
		return nil, err
	}
	return cur, nil
}

func validateUUIDCursorValue(cur *Cursor, kind CursorKind) error {
	switch kind {
	case CursorTime:
		return cur.RequireTime(false)
	case CursorNullableTime:
		return cur.RequireTime(true)
	case CursorText:
		return cur.RequireText(false)
	case CursorInt:
		return cur.RequireInt(false)
	case CursorInt32:
		if err := cur.RequireInt(false); err != nil {
			return err
		}
		v := *cur.IntParam()
		if v < math.MinInt32 || v > math.MaxInt32 {
			return InvalidPageTokenError()
		}
		return nil
	default:
		return InvalidPageTokenError()
	}
}
