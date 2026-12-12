package pagination_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

type pageTestRow struct {
	seq int
	ts  time.Time
	id  uuid.UUID
}

func makeTestRows(n int) []pageTestRow {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rows := make([]pageTestRow, n)
	for i := range n {
		// Canonical descending order: seq 1 is newest, seq n is oldest.
		rows[i] = pageTestRow{
			seq: i + 1,
			ts:  base.Add(-time.Duration(i) * time.Second),
			id:  uuid.NewV7(),
		}
	}
	return rows
}

func testRowCursor(r pageTestRow) pagination.Cursor {
	return pagination.TimeUUIDCursor(r.ts, r.id)
}

func rowSeqs(rows []pageTestRow) []int {
	out := make([]int, len(rows))
	for i, r := range rows {
		out[i] = r.seq
	}
	return out
}

func TestFinalizePageForwardAndBackward(t *testing.T) {
	t.Parallel()

	sealer := newTestSealer(t, "v1", "unit-test-finalize-page-secret-32b!", nil)
	scope := mustScope(t, "/test.v1.Service/List", pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, "")
	all := makeTestRows(7)

	t.Run("page_1_full_emits_next_from_last_returned_row_only", func(t *testing.T) {
		t.Parallel()
		// Fetch pageSize+1 = 4 rows: [1, 2, 3, 4]. Row 4 is dropped; next token MUST point to row 3.
		res, err := pagination.FinalizePage(sealer, scope, nil, all[:4], 3, testRowCursor)
		if err != nil {
			t.Fatalf("FinalizePage: %v", err)
		}
		if res.NeedsFirstPageFallback || res.PrevPageToken != "" || res.NextPageToken == "" {
			t.Fatalf("unexpected page 1 metadata: prev=%q next=%q fallback=%v", res.PrevPageToken, res.NextPageToken, res.NeedsFirstPageFallback)
		}
		if !slices.Equal(rowSeqs(res.Items), []int{1, 2, 3}) {
			t.Fatalf("Items = %v, want [1 2 3]", rowSeqs(res.Items))
		}
		nextCur, err := sealer.Open(res.NextPageToken, scope)
		if err != nil {
			t.Fatalf("Open(NextPageToken): %v", err)
		}
		if nextCur.Dir != pagination.DirectionForward || *nextCur.UUIDParam() != all[2].id {
			t.Fatalf("NextPageToken cursor = (%v, %v), want (FWD, row3=%v)", nextCur.Dir, nextCur.UUIDParam(), all[2].id)
		}
	})

	t.Run("page_2_forward_emits_both_next_and_prev", func(t *testing.T) {
		t.Parallel()
		inCur := testRowCursor(all[2])
		inCur.Dir = pagination.DirectionForward

		res, err := pagination.FinalizePage(sealer, scope, &inCur, all[3:7], 3, testRowCursor)
		if err != nil {
			t.Fatalf("FinalizePage: %v", err)
		}
		if res.NeedsFirstPageFallback || res.NextPageToken == "" || res.PrevPageToken == "" {
			t.Fatalf("expected both next and prev tokens, got %+v", res)
		}
		if !slices.Equal(rowSeqs(res.Items), []int{4, 5, 6}) {
			t.Fatalf("Items = %v, want [4 5 6]", rowSeqs(res.Items))
		}
		nextCur, err := sealer.Open(res.NextPageToken, scope)
		if err != nil || nextCur.Dir != pagination.DirectionForward || *nextCur.UUIDParam() != all[5].id {
			t.Fatalf("NextPageToken mismatch: cur=%+v err=%v", nextCur, err)
		}
		prevCur, err := sealer.Open(res.PrevPageToken, scope)
		if err != nil || prevCur.Dir != pagination.DirectionBackward || *prevCur.UUIDParam() != all[3].id {
			t.Fatalf("PrevPageToken mismatch: cur=%+v err=%v", prevCur, err)
		}
	})

	t.Run("last_page_forward_has_empty_next_and_valid_prev", func(t *testing.T) {
		t.Parallel()
		inCur := testRowCursor(all[5])
		inCur.Dir = pagination.DirectionForward

		res, err := pagination.FinalizePage(sealer, scope, &inCur, all[6:7], 3, testRowCursor)
		if err != nil {
			t.Fatalf("FinalizePage: %v", err)
		}
		if res.NextPageToken != "" || res.PrevPageToken == "" || res.NeedsFirstPageFallback {
			t.Fatalf("unexpected last page result: %+v", res)
		}
		if !slices.Equal(rowSeqs(res.Items), []int{7}) {
			t.Fatalf("Items = %v, want [7]", rowSeqs(res.Items))
		}
	})

	t.Run("backward_middle_page_reverses_without_mutating_input", func(t *testing.T) {
		t.Parallel()
		// Backward query from row 7 returns rows in ascending order: [6, 5, 4, 3].
		// Row 3 is dropped; returned slice must be reversed to [4, 5, 6] without mutating dbRows.
		dbRows := []pageTestRow{all[5], all[4], all[3], all[2]}
		inCur := testRowCursor(all[6])
		inCur.Dir = pagination.DirectionBackward

		res, err := pagination.FinalizePage(sealer, scope, &inCur, dbRows, 3, testRowCursor)
		if err != nil {
			t.Fatalf("FinalizePage: %v", err)
		}
		if res.NeedsFirstPageFallback {
			t.Fatal("full middle backward page must not trigger fallback")
		}
		if !slices.Equal(rowSeqs(res.Items), []int{4, 5, 6}) {
			t.Fatalf("Items = %v, want canonical [4 5 6]", rowSeqs(res.Items))
		}
		if !slices.Equal(rowSeqs(dbRows), []int{6, 5, 4, 3}) {
			t.Fatalf("FinalizePage mutated caller input slice: %v", rowSeqs(dbRows))
		}
		prevCur, err := sealer.Open(res.PrevPageToken, scope)
		if err != nil || prevCur.Dir != pagination.DirectionBackward || *prevCur.UUIDParam() != all[3].id {
			t.Fatalf("PrevPageToken = (%+v, %v), want (BWD, row4=%v)", prevCur, err, all[3].id)
		}
		nextCur, err := sealer.Open(res.NextPageToken, scope)
		if err != nil || nextCur.Dir != pagination.DirectionForward || *nextCur.UUIDParam() != all[5].id {
			t.Fatalf("NextPageToken = (%+v, %v), want (FWD, row6=%v)", nextCur, err, all[5].id)
		}
	})

	t.Run("backward_exact_first_page_clears_prev_without_fallback", func(t *testing.T) {
		t.Parallel()
		dbRows := []pageTestRow{all[2], all[1], all[0]}
		inCur := testRowCursor(all[3])
		inCur.Dir = pagination.DirectionBackward

		res, err := pagination.FinalizePage(sealer, scope, &inCur, dbRows, 3, testRowCursor)
		if err != nil {
			t.Fatalf("FinalizePage: %v", err)
		}
		if res.NeedsFirstPageFallback || res.PrevPageToken != "" || res.NextPageToken == "" {
			t.Fatalf("unexpected exact-first-page backward result: %+v", res)
		}
		if !slices.Equal(rowSeqs(res.Items), []int{1, 2, 3}) {
			t.Fatalf("Items = %v, want [1 2 3]", rowSeqs(res.Items))
		}
	})
}

func TestFinalizePageWithFallbackShortLeadingAndEmptyBackward(t *testing.T) {
	t.Parallel()

	sealer := newTestSealer(t, "v1", "unit-test-fallback-page-secret-32b!", nil)
	scope := mustScope(t, "/test.v1.Service/List", pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, "")
	all := makeTestRows(6)
	inCur := testRowCursor(all[3])
	inCur.Dir = pagination.DirectionBackward

	t.Run("short_leading_page_falls_back_to_fresh_page_1", func(t *testing.T) {
		t.Parallel()
		// Suppose rows 1..2 were deleted or only 1 new row exists above anchor: backward query returns [row2, row1] (< pageSize 3).
		shortBwd := []pageTestRow{all[1], all[0]}
		fallbackCalls := 0

		res, err := pagination.FinalizePageWithFallback(
			t.Context(),
			sealer,
			scope,
			&inCur,
			shortBwd,
			3,
			testRowCursor,
			func(_ context.Context) ([]pageTestRow, error) {
				fallbackCalls++
				return all[:4], nil
			},
		)
		if err != nil {
			t.Fatalf("FinalizePageWithFallback: %v", err)
		}
		if fallbackCalls != 1 {
			t.Fatalf("fallbackCalls = %d, want 1", fallbackCalls)
		}
		if res.NeedsFirstPageFallback || res.PrevPageToken != "" || res.NextPageToken == "" {
			t.Fatalf("unexpected fallback page 1 metadata: %+v", res)
		}
		if !slices.Equal(rowSeqs(res.Items), []int{1, 2, 3}) {
			t.Fatalf("Items = %v, want full page 1 [1 2 3]", rowSeqs(res.Items))
		}
	})

	t.Run("empty_backward_result_falls_back_to_fresh_page_1", func(t *testing.T) {
		t.Parallel()
		res, err := pagination.FinalizePageWithFallback(
			t.Context(),
			sealer,
			scope,
			&inCur,
			nil,
			3,
			testRowCursor,
			func(_ context.Context) ([]pageTestRow, error) {
				return all[3:5], nil
			},
		)
		if err != nil {
			t.Fatalf("FinalizePageWithFallback(empty): %v", err)
		}
		if res.NeedsFirstPageFallback || res.PrevPageToken != "" || res.NextPageToken != "" {
			t.Fatalf("unexpected fallback result: %+v", res)
		}
		if !slices.Equal(rowSeqs(res.Items), []int{4, 5}) {
			t.Fatalf("Items = %v, want [4 5]", rowSeqs(res.Items))
		}
	})

	t.Run("fallback_fetch_error_propagates", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("db unavailable")
		_, err := pagination.FinalizePageWithFallback(
			t.Context(),
			sealer,
			scope,
			&inCur,
			all[:1],
			3,
			testRowCursor,
			func(_ context.Context) ([]pageTestRow, error) {
				return nil, wantErr
			},
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("invalid_arguments_fail_closed", func(t *testing.T) {
		t.Parallel()
		if _, err := pagination.FinalizePage(nil, scope, nil, all[:1], 3, testRowCursor); err == nil {
			t.Fatal("expected nil sealer error")
		}
		if _, err := pagination.FinalizePage(sealer, pagination.Scope{}, nil, all[:1], 3, testRowCursor); err == nil {
			t.Fatal("expected invalid scope error")
		}
		if _, err := pagination.FinalizePage(sealer, scope, nil, all[:1], 0, testRowCursor); err == nil {
			t.Fatal("expected non-positive pageSize error")
		}
		if _, err := pagination.FinalizePage[pageTestRow](sealer, scope, nil, all[:1], 3, nil); err == nil {
			t.Fatal("expected nil cursorOf error")
		}
		// Invalid cursor returned by cursorOf must fail explicitly rather than emitting empty token.
		if _, err := pagination.FinalizePage(sealer, scope, nil, all[:4], 3, func(pageTestRow) pagination.Cursor {
			return pagination.Cursor{}
		}); err == nil {
			t.Fatal("expected Seal failure from invalid cursorOf output")
		}
		// FinalizePageWithFallback must not invoke fetchFirstPage when fallback is not needed.
		called := false
		res, err := pagination.FinalizePageWithFallback(
			t.Context(),
			sealer,
			scope,
			nil,
			all[:4],
			3,
			testRowCursor,
			func(_ context.Context) ([]pageTestRow, error) {
				called = true
				return all[:4], nil
			},
		)
		if err != nil || called || len(res.Items) != 3 {
			t.Fatalf("unexpected non-fallback result: called=%v len=%d err=%v", called, len(res.Items), err)
		}
	})
}
