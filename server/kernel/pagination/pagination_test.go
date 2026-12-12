package pagination_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func TestClampPageSize(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		pageSize    int32
		defaultSize int32
		maxSize     int32
		want        int32
	}{
		{name: "zero_uses_default", pageSize: 0, defaultSize: 50, maxSize: 200, want: 50},
		{name: "negative_uses_default", pageSize: -10, defaultSize: 25, maxSize: 100, want: 25},
		{name: "within_bounds", pageSize: 40, defaultSize: 50, maxSize: 200, want: 40},
		{name: "exact_max", pageSize: 200, defaultSize: 50, maxSize: 200, want: 200},
		{name: "exceeds_max_clamped", pageSize: 500, defaultSize: 50, maxSize: 200, want: 200},
		{name: "non_positive_defaults_fallback", pageSize: 0, defaultSize: 0, maxSize: 0, want: pagination.DefaultPageSize},
		{name: "default_above_max_clamped", pageSize: 0, defaultSize: 300, maxSize: 100, want: 100},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := pagination.ClampPageSize(tc.pageSize, tc.defaultSize, tc.maxSize); got != tc.want {
				t.Fatalf("ClampPageSize(%d, %d, %d) = %d, want %d", tc.pageSize, tc.defaultSize, tc.maxSize, got, tc.want)
			}
		})
	}
}

func TestValidatePageSize(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		pageSize    int32
		defaultSize int32
		maxSize     int32
		want        int32
		wantErr     bool
	}{
		{name: "negative_one_rejected", pageSize: -1, defaultSize: 50, maxSize: 200, wantErr: true},
		{name: "negative_large_rejected", pageSize: -100, defaultSize: 25, maxSize: 100, wantErr: true},
		{name: "zero_uses_default", pageSize: 0, defaultSize: 50, maxSize: 200, want: 50},
		{name: "within_bounds", pageSize: 40, defaultSize: 50, maxSize: 200, want: 40},
		{name: "exact_max", pageSize: 200, defaultSize: 50, maxSize: 200, want: 200},
		{name: "exceeds_max_clamped", pageSize: 500, defaultSize: 50, maxSize: 200, want: 200},
		{name: "non_positive_defaults_fallback", pageSize: 0, defaultSize: 0, maxSize: 0, want: pagination.DefaultPageSize},
		{name: "default_above_max_clamped", pageSize: 0, defaultSize: 300, maxSize: 100, want: 100},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := pagination.ValidatePageSize(tc.pageSize, tc.defaultSize, tc.maxSize)
			if tc.wantErr {
				ae, ok := errors.AsType[*apperr.Error](err)
				if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != pagination.CodeInvalidPageSize {
					t.Fatalf("ValidatePageSize(%d, %d, %d) err = %v, want KindInvalidInput/%s", tc.pageSize, tc.defaultSize, tc.maxSize, err, pagination.CodeInvalidPageSize)
				}
				_ = apperrtest.RequireViolationWithParam(t, err, "page_size", apperr.ViolationMinValue, "min", "0")
				if got != 0 {
					t.Fatalf("ValidatePageSize error returned non-zero size %d", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidatePageSize(%d, %d, %d) unexpected error: %v", tc.pageSize, tc.defaultSize, tc.maxSize, err)
			}
			if got != tc.want {
				t.Fatalf("ValidatePageSize(%d, %d, %d) = %d, want %d", tc.pageSize, tc.defaultSize, tc.maxSize, got, tc.want)
			}
		})
	}
}

func TestDirectionAndSortDir(t *testing.T) {
	t.Parallel()

	if !pagination.DirectionForward.Valid() || pagination.DirectionForward.String() != "fwd" {
		t.Fatalf("unexpected DirectionForward: valid=%v str=%q", pagination.DirectionForward.Valid(), pagination.DirectionForward.String())
	}
	if !pagination.DirectionBackward.Valid() || pagination.DirectionBackward.String() != "bwd" {
		t.Fatalf("unexpected DirectionBackward: valid=%v str=%q", pagination.DirectionBackward.Valid(), pagination.DirectionBackward.String())
	}
	if pagination.Direction(0).Valid() || pagination.Direction(0).String() != "" {
		t.Fatal("zero Direction must be invalid")
	}
	if pagination.Direction(3).Valid() || pagination.Direction(3).String() != "" {
		t.Fatal("unknown Direction must be invalid")
	}

	if !pagination.SortAsc.Valid() || pagination.SortAsc.Opposite() != pagination.SortDesc {
		t.Fatal("SortAsc opposite must be SortDesc")
	}
	if !pagination.SortDesc.Valid() || pagination.SortDesc.Opposite() != pagination.SortAsc {
		t.Fatal("SortDesc opposite must be SortAsc")
	}
	if pagination.SortDir("sideways").Valid() || pagination.SortDir("sideways").Opposite() != "" {
		t.Fatal("unknown SortDir must be invalid")
	}

	got, err := pagination.ResolveSortDirection("", pagination.SortDesc)
	if err != nil || got != pagination.SortDesc {
		t.Fatalf("ResolveSortDirection(empty, desc) = (%q, %v), want (desc, nil)", got, err)
	}
	got, err = pagination.ResolveSortDirection(pagination.SortAsc, pagination.SortDesc)
	if err != nil || got != pagination.SortAsc {
		t.Fatalf("ResolveSortDirection(asc, desc) = (%q, %v), want (asc, nil)", got, err)
	}
	_, err = pagination.ResolveSortDirection("invalid", pagination.SortDesc)
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != pagination.CodeInvalidSortDirection {
		t.Fatalf("ResolveSortDirection(invalid) err = %v, want %s", err, pagination.CodeInvalidSortDirection)
	}
	_ = apperrtest.RequireViolation(t, err, "sort_direction", apperr.ViolationInvalidEnum)

	fieldErr := pagination.InvalidSortFieldError()
	fae, ok := errors.AsType[*apperr.Error](fieldErr)
	if !ok || fae.Kind != apperr.KindInvalidInput || fae.Code != pagination.CodeInvalidSortField {
		t.Fatalf("InvalidSortFieldError() = %v, want %s", fieldErr, pagination.CodeInvalidSortField)
	}
	_ = apperrtest.RequireViolation(t, fieldErr, "sort_field", apperr.ViolationInvalidEnum)
}

func TestEscapeLike(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{in: "plain", want: "plain"},
		{in: `100%_done\ok`, want: `100\%\_done\\ok`},
		{in: `\%_`, want: `\\\%\_`},
		{in: "", want: ""},
	}
	for _, tc := range cases {
		if got := pagination.EscapeLike(tc.in); got != tc.want {
			t.Fatalf("EscapeLike(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidateTimeRange(t *testing.T) {
	t.Parallel()

	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)

	if err := pagination.ValidateTimeRange(nil, nil); err != nil {
		t.Fatalf("nil bounds unexpected error: %v", err)
	}
	if err := pagination.ValidateTimeRange(&t1, nil); err != nil {
		t.Fatalf("from-only unexpected error: %v", err)
	}
	if err := pagination.ValidateTimeRange(nil, &t2); err != nil {
		t.Fatalf("to-only unexpected error: %v", err)
	}
	if err := pagination.ValidateTimeRange(&t1, &t2); err != nil {
		t.Fatalf("valid [from, to) unexpected error: %v", err)
	}

	for _, pair := range [][2]time.Time{{t1, t1}, {t2, t1}} {
		from, to := pair[0], pair[1]
		err := pagination.ValidateTimeRange(&from, &to)
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != pagination.CodeInvalidTimeRange {
			t.Fatalf("ValidateTimeRange(%v, %v) = %v, want KindInvalidInput/%s", from, to, err, pagination.CodeInvalidTimeRange)
		}
		_ = apperrtest.RequireViolationWithParam(t, err, "to", apperr.ViolationMustBeAfter, "target", "from")
	}
}

func TestTrimPage(t *testing.T) {
	t.Parallel()

	items, hasMore := pagination.TrimPage([]int{1, 2, 3, 4}, 3)
	if !hasMore || !slices.Equal(items, []int{1, 2, 3}) {
		t.Fatalf("TrimPage([1,2,3,4], 3) = (%v, %v), want ([1 2 3], true)", items, hasMore)
	}
	if cap(items) != 3 {
		t.Fatalf("cap(items) = %d, want 3", cap(items))
	}

	exact, hasMore := pagination.TrimPage([]int{1, 2, 3}, 3)
	if hasMore || !slices.Equal(exact, []int{1, 2, 3}) {
		t.Fatalf("TrimPage([1,2,3], 3) = (%v, %v), want ([1 2 3], false)", exact, hasMore)
	}

	short, hasMore := pagination.TrimPage([]int{1}, 3)
	if hasMore || !slices.Equal(short, []int{1}) {
		t.Fatalf("TrimPage([1], 3) = (%v, %v), want ([1], false)", short, hasMore)
	}

	empty, hasMore := pagination.TrimPage([]int(nil), 3)
	if hasMore || len(empty) != 0 {
		t.Fatalf("TrimPage(nil, 3) = (%v, %v), want (nil, false)", empty, hasMore)
	}

	zeroCap, hasMore := pagination.TrimPage([]int{1}, 0)
	if !hasMore || len(zeroCap) != 0 {
		t.Fatalf("TrimPage([1], 0) = (%v, %v), want ([], true)", zeroCap, hasMore)
	}
}

func assertInvalidPageToken(t *testing.T, err error) {
	t.Helper()
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != pagination.CodeInvalidPageToken {
		t.Fatalf("got error %v, want *apperr.Error{Kind: KindInvalidInput, Code: %q}", err, pagination.CodeInvalidPageToken)
	}
	_ = apperrtest.RequireViolation(t, err, "page_token", apperr.ViolationInvalidFormat)
}
