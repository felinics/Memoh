package pagination_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
)

type sampleListRow struct {
	id        uuid.UUID
	createdAt time.Time
}

func hasAppErrCode(err error, code string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == code
}

func TestPrepareListPageBounds(t *testing.T) {
	t.Parallel()
	sealer := paginationtest.NewSealer()
	req := pagination.ListRequest{
		Procedure: "/memoh.test.v1.Service/List", PrincipalScope: pagination.PrincipalStaffGlobal,
		SortField: "created_at", SortDirection: pagination.SortDesc, DefaultPageSize: math.MaxInt32,
	}
	for _, bound := range []int32{1, pagination.DefaultPageSize, math.MaxInt32 - 1, math.MaxInt32} {
		req.MaxPageSize = bound
		for _, size := range []int32{0, 1, bound, math.MaxInt32} {
			req.PageSize = size
			plan, err := pagination.PrepareList(sealer, req)
			want := min(bound, size)
			if size == 0 {
				want = bound
			}
			if want == math.MaxInt32 {
				if !errors.Is(err, pagination.ErrPageLimitOverflow) || plan != (pagination.PreparedList{}) {
					t.Fatalf("overflow: plan=%+v err=%v", plan, err)
				}
			} else if err != nil || plan.PageSize != want || int64(plan.Limit) != int64(want)+1 {
				t.Fatalf("size=%d bound=%d: plan=%+v err=%v", size, bound, plan, err)
			}
		}
	}
}

func TestPrepareListSortResolution(t *testing.T) {
	t.Parallel()

	sealer := paginationtest.NewSealer()
	spec := pagination.SortSpec{
		DefaultField: "created_at",
		Axes: map[string]pagination.SortAxis{
			"created_at":   {DefaultDir: pagination.SortDesc, Kind: pagination.CursorTime},
			"display_name": {DefaultDir: pagination.SortAsc, Kind: pagination.CursorText},
			"expires_at":   {DefaultDir: pagination.SortAsc, Kind: pagination.CursorNullableTime},
		},
	}

	plan, err := pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/List",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		Sort:           spec,
	})
	if err != nil || plan.SortField != "created_at" || plan.SortDir != pagination.SortDesc {
		t.Fatalf("PrepareList(default) = (%+v, %v)", plan, err)
	}

	plan, err = pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/List",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		Sort:           spec,
		SortField:      " display_name ",
		SortDirection:  pagination.SortDesc,
	})
	if err != nil || plan.SortField != "display_name" || plan.SortDir != pagination.SortDesc {
		t.Fatalf("PrepareList(display_name, desc) = (%+v, %v)", plan, err)
	}

	if _, err = pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/List",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		Sort:           spec,
		SortField:      "unknown",
	}); !hasAppErrCode(err, pagination.CodeInvalidSortField) {
		t.Fatalf("expected invalid sort field error, got %v", err)
	}

	if _, err = pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/List",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		Sort:           spec,
		SortField:      "created_at",
		SortDirection:  "sideways",
	}); !hasAppErrCode(err, pagination.CodeInvalidSortDirection) {
		t.Fatalf("expected invalid sort direction error, got %v", err)
	}
}

func TestPrepareListCursorKinds(t *testing.T) {
	t.Parallel()

	sealer := paginationtest.NewSealer()
	const proc = "/memoh.test.v1.Service/List"
	scope, err := pagination.BindScope(proc, pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, "")
	if err != nil {
		t.Fatalf("BindScope: %v", err)
	}
	id := uuid.NewV7()
	now := time.Now().UTC().Truncate(time.Microsecond)

	seal := func(c pagination.Cursor) string {
		t.Helper()
		c.Dir = pagination.DirectionForward
		tok, sealErr := sealer.Seal(c, scope)
		if sealErr != nil {
			t.Fatalf("Seal: %v", sealErr)
		}
		return tok
	}

	openWithKind := func(kind pagination.CursorKind, tok string) (*pagination.Cursor, error) {
		plan, prepErr := pagination.PrepareList(sealer, pagination.ListRequest{
			Procedure:      proc,
			PrincipalScope: pagination.PrincipalStaffGlobal,
			SortField:      "created_at",
			SortDirection:  pagination.SortDesc,
			CursorKind:     kind,
			PageToken:      tok,
		})
		return plan.Cursor, prepErr
	}

	// Empty token returns nil cursor.
	if cur, openErr := openWithKind(pagination.CursorTime, ""); openErr != nil || cur != nil {
		t.Fatalf("expected nil cursor for empty token, got (%v, %v)", cur, openErr)
	}

	// Valid tokens per kind.
	cases := []struct {
		name string
		kind pagination.CursorKind
		tok  string
	}{
		{"time", pagination.CursorTime, seal(pagination.TimeUUIDCursor(now, id))},
		{"nullable_time_null", pagination.CursorNullableTime, seal(pagination.NullableTimeUUIDCursor(nil, id))},
		{"nullable_time_nonnull", pagination.CursorNullableTime, seal(pagination.NullableTimeUUIDCursor(&now, id))},
		{"text", pagination.CursorText, seal(pagination.LowerTextUUIDCursor("MixedCase", id))},
		{"int", pagination.CursorInt, seal(pagination.IntUUIDCursor(math.MaxInt32+10, id))},
		{"int32", pagination.CursorInt32, seal(pagination.IntUUIDCursor(42, id))},
	}
	for _, tc := range cases {
		cur, openErr := openWithKind(tc.kind, tc.tok)
		if openErr != nil || cur == nil {
			t.Fatalf("%s: PrepareList cursor failed: cur=%v err=%v", tc.name, cur, openErr)
		}
	}

	// LowerTextUUIDCursor lowercases the stored text value.
	lowerCur, err := openWithKind(pagination.CursorText, seal(pagination.LowerTextUUIDCursor("Alpha", id)))
	if err != nil || lowerCur.TextParam() == nil || *lowerCur.TextParam() != "alpha" {
		t.Fatalf("expected lowercased text cursor, got cur=%+v err=%v", lowerCur, err)
	}

	// Int32 rejects out-of-range int64 values; Time rejects nullable/text payloads; non-UUID key fails.
	badCases := []struct {
		name string
		kind pagination.CursorKind
		tok  string
	}{
		{"int32_overflow", pagination.CursorInt32, seal(pagination.IntUUIDCursor(math.MaxInt32+1, id))},
		{"time_with_null", pagination.CursorTime, seal(pagination.NullableTimeUUIDCursor(nil, id))},
		{"time_with_text", pagination.CursorTime, seal(pagination.TextUUIDCursor("abc", id))},
		{"non_uuid_key", pagination.CursorTime, seal(pagination.TimeStringKeyCursor(now, "k1"))},
		{"invalid_kind", pagination.CursorKind(99), seal(pagination.TimeUUIDCursor(now, id))},
	}
	for _, tc := range badCases {
		if _, openErr := openWithKind(tc.kind, tc.tok); !hasAppErrCode(openErr, pagination.CodeInvalidPageToken) {
			t.Fatalf("%s: expected CodeInvalidPageToken, got %v", tc.name, openErr)
		}
	}
}

func TestPrepareListAndFetchPage(t *testing.T) {
	t.Parallel()

	sealer := paginationtest.NewSealer()
	spec := pagination.SortSpec{
		DefaultField: "created_at",
		Axes: map[string]pagination.SortAxis{
			"created_at": {DefaultDir: pagination.SortDesc, Kind: pagination.CursorTime},
		},
	}

	// Negative page size fails before opening cursor or hitting fetch.
	if _, err := pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/List",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		Sort:           spec,
		PageSize:       -1,
	}); !hasAppErrCode(err, pagination.CodeInvalidPageSize) {
		t.Fatalf("expected invalid page size error, got %v", err)
	}

	// Page 1 fetch + short backward walk triggering Page 1 fallback.
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	all := []sampleListRow{
		{id: uuid.NewV7(), createdAt: base.Add(3 * time.Minute)},
		{id: uuid.NewV7(), createdAt: base.Add(2 * time.Minute)},
		{id: uuid.NewV7(), createdAt: base.Add(1 * time.Minute)},
	}
	plan1, err := pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/List",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		Sort:           spec,
		PageSize:       2,
	})
	if err != nil {
		t.Fatalf("PrepareList(page 1): %v", err)
	}
	if plan1.PageSize != 2 || plan1.Limit != 3 || plan1.SortField != "created_at" || plan1.SortDir != pagination.SortDesc || plan1.Cursor != nil {
		t.Fatalf("unexpected plan1: %+v", plan1)
	}

	page1, err := pagination.FetchPage(t.Context(), sealer, plan1,
		func(_ context.Context, _ *pagination.Cursor) ([]sampleListRow, error) {
			return all[:3], nil
		},
		func(r sampleListRow) pagination.Cursor { return pagination.TimeUUIDCursor(r.createdAt, r.id) },
	)
	if err != nil {
		t.Fatalf("FetchPage(page 1): %v", err)
	}
	if len(page1.Items) != 2 || page1.NextPageToken == "" || page1.PrevPageToken != "" {
		t.Fatalf("unexpected page1 result: %+v", page1)
	}

	// Backward cursor returning only 1 row (< pageSize=2, hasMore=false) must re-fetch with nil cursor.
	bwdCur := pagination.TimeUUIDCursor(all[1].createdAt, all[1].id)
	bwdCur.Dir = pagination.DirectionBackward
	bwdTok, err := sealer.Seal(bwdCur, plan1.Scope)
	if err != nil {
		t.Fatalf("Seal backward: %v", err)
	}
	planBwd, err := pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/List",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		Sort:           spec,
		PageSize:       2,
		PageToken:      bwdTok,
	})
	if err != nil {
		t.Fatalf("PrepareList(bwd): %v", err)
	}

	var calls int
	pageFallback, err := pagination.FetchPage(t.Context(), sealer, planBwd,
		func(_ context.Context, cur *pagination.Cursor) ([]sampleListRow, error) {
			calls++
			if cur != nil {
				return all[:1], nil
			}
			return all[:3], nil
		},
		func(r sampleListRow) pagination.Cursor { return pagination.TimeUUIDCursor(r.createdAt, r.id) },
	)
	if err != nil {
		t.Fatalf("FetchPage(bwd fallback): %v", err)
	}
	if calls != 2 || len(pageFallback.Items) != 2 || pageFallback.PrevPageToken != "" || pageFallback.NextPageToken == "" {
		t.Fatalf("expected Page 1 fallback (2 calls, 2 items, empty prev), got calls=%d page=%+v", calls, pageFallback)
	}

	// Custom OpenCursor hook is invoked when provided; nil fetch returns an error.
	customErr := errors.New("custom cursor rejected")
	if _, err = pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.test.v1.Service/ListSeq",
		PrincipalScope: pagination.PrincipalStaffGlobal,
		SortField:      "seq_no",
		SortDirection:  pagination.SortAsc,
		PageSize:       10,
		OpenCursor: func(_ *pagination.Sealer, _ string, _ pagination.Scope) (*pagination.Cursor, error) {
			return nil, customErr
		},
	}); !errors.Is(err, customErr) {
		t.Fatalf("expected custom OpenCursor error, got %v", err)
	}

	if _, err = pagination.FetchPage[sampleListRow](t.Context(), sealer, plan1, nil, func(r sampleListRow) pagination.Cursor {
		return pagination.TimeUUIDCursor(r.createdAt, r.id)
	}); err == nil {
		t.Fatal("expected error for nil fetch callback")
	}
}
