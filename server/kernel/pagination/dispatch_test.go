package pagination_test

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

type testRow struct {
	id  int
	tag string
}

func assertInvalidToken(t *testing.T, err error) {
	t.Helper()
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != pagination.CodeInvalidPageToken {
		t.Fatalf("err = %v, want KindInvalidInput/%s", err, pagination.CodeInvalidPageToken)
	}
}

func TestResolveAndEffectiveDir(t *testing.T) {
	t.Parallel()

	fwd := &pagination.Cursor{Dir: pagination.DirectionForward}
	bwd := &pagination.Cursor{Dir: pagination.DirectionBackward}

	if got := pagination.ResolveDir(pagination.SortAsc, pagination.SortDesc); got != pagination.SortAsc {
		t.Fatalf("ResolveDir(asc, desc) = %q, want asc", got)
	}
	if got := pagination.ResolveDir("", pagination.SortAsc); got != pagination.SortAsc {
		t.Fatalf("ResolveDir('', asc) = %q, want asc", got)
	}
	if got := pagination.ResolveDir("bogus", "invalid"); got != pagination.SortDesc {
		t.Fatalf("ResolveDir(bogus, invalid) = %q, want desc", got)
	}

	if got := pagination.EffectiveDir(pagination.SortAsc, pagination.SortDesc, nil); got != pagination.SortAsc {
		t.Fatalf("EffectiveDir(asc, desc, nil) = %q, want asc", got)
	}
	if got := pagination.EffectiveDir(pagination.SortAsc, pagination.SortDesc, fwd); got != pagination.SortAsc {
		t.Fatalf("EffectiveDir(asc, desc, fwd) = %q, want asc", got)
	}
	if got := pagination.EffectiveDir(pagination.SortAsc, pagination.SortDesc, bwd); got != pagination.SortDesc {
		t.Fatalf("EffectiveDir(asc, desc, bwd) = %q, want desc", got)
	}
	if got := pagination.EffectiveDir("", pagination.SortDesc, bwd); got != pagination.SortAsc {
		t.Fatalf("EffectiveDir('', desc, bwd) = %q, want asc", got)
	}
}

func TestExtractPrimaryAndTiebreakerCursors(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	loc := time.FixedZone("UTC+8", 8*3600)
	ts := time.Date(2026, 12, 24, 10, 30, 0, 123000, loc)

	t.Run("ExtractTimeUUID", func(t *testing.T) {
		t.Parallel()
		cur := pagination.TimeUUIDCursor(ts, id)
		gotTS, gotID, err := pagination.ExtractTimeUUID(&cur)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if gotTS.Location() != time.UTC || !gotTS.Equal(ts) || gotID != id {
			t.Fatalf("got (%v, %v), want (%v UTC, %v)", gotTS, gotID, ts.UTC(), id)
		}
		for _, bad := range []*pagination.Cursor{
			nil,
			{IsNull: true, Time: new(ts), UUID: new(id)},
			{UUID: new(id)},
			{Time: new(ts)},
			{Time: new(ts), UUID: new(uuid.Nil())},
		} {
			_, _, err := pagination.ExtractTimeUUID(bad)
			assertInvalidToken(t, err)
		}
	})

	t.Run("ExtractIntUUID_and_ExtractInt32UUID", func(t *testing.T) {
		t.Parallel()
		cur := pagination.IntUUIDCursor(42, id)
		gotV, gotID, err := pagination.ExtractIntUUID(&cur)
		if err != nil || gotV != 42 || gotID != id {
			t.Fatalf("ExtractIntUUID = (%d, %v, %v), want (42, %v, nil)", gotV, gotID, err, id)
		}
		got32, gotID, err := pagination.ExtractInt32UUID(&cur)
		if err != nil || got32 != 42 || gotID != id {
			t.Fatalf("ExtractInt32UUID = (%d, %v, %v), want (42, %v, nil)", got32, gotID, err, id)
		}

		over := pagination.IntUUIDCursor(int64(math.MaxInt32)+1, id)
		_, _, err = pagination.ExtractInt32UUID(&over)
		assertInvalidToken(t, err)

		under := pagination.IntUUIDCursor(int64(math.MinInt32)-1, id)
		_, _, err = pagination.ExtractInt32UUID(&under)
		assertInvalidToken(t, err)

		nullCur := pagination.NullableIntUUIDCursor(nil, id)
		_, _, err = pagination.ExtractIntUUID(&nullCur)
		assertInvalidToken(t, err)
	})

	t.Run("ExtractTextUUID", func(t *testing.T) {
		t.Parallel()
		cur := pagination.TextUUIDCursor("", id)
		gotS, gotID, err := pagination.ExtractTextUUID(&cur)
		if err != nil || gotS != "" || gotID != id {
			t.Fatalf("ExtractTextUUID = (%q, %v, %v), want ('', %v, nil)", gotS, gotID, err, id)
		}
		nullCur := pagination.NullableTextUUIDCursor(nil, id)
		_, _, err = pagination.ExtractTextUUID(&nullCur)
		assertInvalidToken(t, err)
	})

	t.Run("ExtractTimeStringKey_and_ExtractTimeBytesKey", func(t *testing.T) {
		t.Parallel()
		strCur := pagination.TimeStringKeyCursor(ts, "seg-a")
		gotTS, gotKey, err := pagination.ExtractTimeStringKey(&strCur)
		if err != nil || !gotTS.Equal(ts) || gotKey != "seg-a" {
			t.Fatalf("ExtractTimeStringKey = (%v, %q, %v)", gotTS, gotKey, err)
		}
		_, _, err = pagination.ExtractTimeStringKey(&pagination.Cursor{Time: new(ts)})
		assertInvalidToken(t, err)

		rawKey := []byte{0xde, 0xad, 0xbe, 0xef}
		bytesCur := pagination.TimeBytesKeyCursor(ts, rawKey)
		gotTS, gotBytes, err := pagination.ExtractTimeBytesKey(&bytesCur)
		if err != nil || !gotTS.Equal(ts) || !bytes.Equal(gotBytes, rawKey) {
			t.Fatalf("ExtractTimeBytesKey = (%v, %x, %v)", gotTS, gotBytes, err)
		}
		gotBytes[0] = 0x00
		if bytesCur.BytesKey[0] != 0xde {
			t.Fatal("ExtractTimeBytesKey must return a defensive copy")
		}
		_, _, err = pagination.ExtractTimeBytesKey(&pagination.Cursor{Time: new(ts)})
		assertInvalidToken(t, err)
	})

	t.Run("ExtractTimeKeys_and_ExtractTimeByteKeys", func(t *testing.T) {
		t.Parallel()
		keysCur := pagination.TimeKeysCursor(ts, "a", "b", "c")
		gotTS, gotKeys, err := pagination.ExtractTimeKeys(&keysCur, 3)
		if err != nil || !gotTS.Equal(ts) || !slices.Equal(gotKeys, []string{"a", "b", "c"}) {
			t.Fatalf("ExtractTimeKeys = (%v, %v, %v)", gotTS, gotKeys, err)
		}
		_, _, err = pagination.ExtractTimeKeys(&keysCur, 2)
		assertInvalidToken(t, err)
		_, _, err = pagination.ExtractTimeKeys(&keysCur, 0)
		assertInvalidToken(t, err)

		bkCur := pagination.TimeByteKeysCursor(ts, []byte("hmac"), []byte("bounce"))
		gotTS, gotBK, err := pagination.ExtractTimeByteKeys(&bkCur, 2)
		if err != nil || !gotTS.Equal(ts) || len(gotBK) != 2 || string(gotBK[0]) != "hmac" || string(gotBK[1]) != "bounce" {
			t.Fatalf("ExtractTimeByteKeys = (%v, %v, %v)", gotTS, gotBK, err)
		}
		_, _, err = pagination.ExtractTimeByteKeys(&bkCur, 3)
		assertInvalidToken(t, err)
	})
}

func TestExtractSingleKeyAndNullCursors(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("01960000-0000-7000-8000-000000000002")
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	t.Run("ExtractUUID", func(t *testing.T) {
		t.Parallel()
		nullCur := pagination.NullableTimeUUIDCursor(nil, id)
		got, err := pagination.ExtractUUID(&nullCur)
		if err != nil || got != id {
			t.Fatalf("ExtractUUID(nullCur) = (%v, %v), want (%v, nil)", got, err, id)
		}
		pkCur := pagination.UUIDKeyCursor(id)
		got, err = pagination.ExtractUUID(&pkCur)
		if err != nil || got != id {
			t.Fatalf("ExtractUUID(pkCur) = (%v, %v), want (%v, nil)", got, err, id)
		}
		withPrimary := pagination.TimeUUIDCursor(now, id)
		_, err = pagination.ExtractUUID(&withPrimary)
		assertInvalidToken(t, err)
		_, err = pagination.ExtractUUID(nil)
		assertInvalidToken(t, err)
	})

	t.Run("ExtractStringKey", func(t *testing.T) {
		t.Parallel()
		cur := pagination.StringKeyCursor("segment-alpha")
		got, err := pagination.ExtractStringKey(&cur)
		if err != nil || got != "segment-alpha" {
			t.Fatalf("ExtractStringKey = (%q, %v), want ('segment-alpha', nil)", got, err)
		}
		for _, bad := range []*pagination.Cursor{
			nil,
			{IsNull: true, StringKey: "segment-alpha"},
			{Time: new(now), StringKey: "segment-alpha"},
			{StringKey: ""},
		} {
			_, err := pagination.ExtractStringKey(bad)
			assertInvalidToken(t, err)
		}
	})

	t.Run("ExtractInt32Key", func(t *testing.T) {
		t.Parallel()
		cur := pagination.IntKeyCursor(7)
		got, err := pagination.ExtractInt32Key(&cur)
		if err != nil || got != 7 {
			t.Fatalf("ExtractInt32Key = (%d, %v), want (7, nil)", got, err)
		}
		over := pagination.IntKeyCursor(int64(math.MaxInt32) + 1)
		_, err = pagination.ExtractInt32Key(&over)
		assertInvalidToken(t, err)

		nullKey := pagination.Cursor{IsNull: true, IntKey: new(int64(7))}
		_, err = pagination.ExtractInt32Key(&nullKey)
		assertInvalidToken(t, err)
	})

	t.Run("ExtractByteKeys", func(t *testing.T) {
		t.Parallel()
		cur := pagination.NullableTimeByteKeysCursor(nil, []byte("k1"), []byte("k2"))
		got, err := pagination.ExtractByteKeys(&cur, 2)
		if err != nil || len(got) != 2 || string(got[0]) != "k1" || string(got[1]) != "k2" {
			t.Fatalf("ExtractByteKeys = (%v, %v)", got, err)
		}
		withPrimary := pagination.TimeByteKeysCursor(now, []byte("k1"), []byte("k2"))
		_, err = pagination.ExtractByteKeys(&withPrimary, 2)
		assertInvalidToken(t, err)
		_, err = pagination.ExtractByteKeys(&cur, 1)
		assertInvalidToken(t, err)
	})
}

func TestDispatchAxis(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("01960000-0000-7000-8000-000000000003")
	ts := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

	fwd := pagination.TimeUUIDCursor(ts, id)
	fwd.Dir = pagination.DirectionForward
	bwd := pagination.TimeUUIDCursor(ts, id)
	bwd.Dir = pagination.DirectionBackward

	cases := []struct {
		name       string
		dir        pagination.SortDir
		defaultDir pagination.SortDir
		cur        *pagination.Cursor
		wantLeg    string
	}{
		{name: "first_default_desc", dir: "", defaultDir: pagination.SortDesc, cur: nil, wantLeg: "desc_first"},
		{name: "first_asc", dir: pagination.SortAsc, defaultDir: pagination.SortDesc, cur: nil, wantLeg: "asc_first"},
		{name: "fwd_desc", dir: pagination.SortDesc, defaultDir: pagination.SortDesc, cur: &fwd, wantLeg: "desc_seek"},
		{name: "bwd_desc_flips_asc", dir: pagination.SortDesc, defaultDir: pagination.SortDesc, cur: &bwd, wantLeg: "asc_seek"},
		{name: "fwd_asc", dir: pagination.SortAsc, defaultDir: pagination.SortDesc, cur: &fwd, wantLeg: "asc_seek"},
		{name: "bwd_asc_flips_desc", dir: pagination.SortAsc, defaultDir: pagination.SortDesc, cur: &bwd, wantLeg: "desc_seek"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotLeg string
			rows, err := pagination.DispatchAxis(tc.dir, tc.defaultDir, tc.cur, pagination.ExtractTimeUUID, pagination.AxisQueries[testRow, time.Time, uuid.UUID]{
				AscFirst: func() ([]testRow, error) {
					gotLeg = "asc_first"
					return []testRow{{id: 1}}, nil
				},
				DescFirst: func() ([]testRow, error) {
					gotLeg = "desc_first"
					return []testRow{{id: 2}}, nil
				},
				AscSeek: func(gotTS time.Time, gotID uuid.UUID) ([]testRow, error) {
					if !gotTS.Equal(ts) || gotID != id {
						t.Fatalf("AscSeek args = (%v, %v), want (%v, %v)", gotTS, gotID, ts, id)
					}
					gotLeg = "asc_seek"
					return []testRow{{id: 3}}, nil
				},
				DescSeek: func(gotTS time.Time, gotID uuid.UUID) ([]testRow, error) {
					if !gotTS.Equal(ts) || gotID != id {
						t.Fatalf("DescSeek args = (%v, %v), want (%v, %v)", gotTS, gotID, ts, id)
					}
					gotLeg = "desc_seek"
					return []testRow{{id: 4}}, nil
				},
			})
			if err != nil {
				t.Fatalf("DispatchAxis unexpected error: %v", err)
			}
			if gotLeg != tc.wantLeg || len(rows) != 1 {
				t.Fatalf("DispatchAxis called %q (len=%d), want %q", gotLeg, len(rows), tc.wantLeg)
			}
		})
	}

	t.Run("invalid_cursor_short_circuits", func(t *testing.T) {
		t.Parallel()
		bad := &pagination.Cursor{Dir: pagination.DirectionForward, IsNull: true, UUID: new(id)}
		_, err := pagination.DispatchAxis(pagination.SortDesc, pagination.SortDesc, bad, pagination.ExtractTimeUUID, pagination.AxisQueries[testRow, time.Time, uuid.UUID]{
			AscFirst:  func() ([]testRow, error) { t.Fatal("unexpected call"); return nil, nil },
			DescFirst: func() ([]testRow, error) { t.Fatal("unexpected call"); return nil, nil },
			AscSeek:   func(time.Time, uuid.UUID) ([]testRow, error) { t.Fatal("unexpected call"); return nil, nil },
			DescSeek:  func(time.Time, uuid.UUID) ([]testRow, error) { t.Fatal("unexpected call"); return nil, nil },
		})
		assertInvalidToken(t, err)
	})
}

func TestDispatchFixedVariants(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("01960000-0000-7000-8000-000000000004")
	ts := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)

	t.Run("DispatchFixed", func(t *testing.T) {
		t.Parallel()
		fwd := pagination.TimeUUIDCursor(ts, id)
		fwd.Dir = pagination.DirectionForward
		bwd := pagination.TimeUUIDCursor(ts, id)
		bwd.Dir = pagination.DirectionBackward

		run := func(def pagination.SortDir, cur *pagination.Cursor) string {
			var leg string
			_, err := pagination.DispatchFixed(def, cur, pagination.ExtractTimeUUID, pagination.FixedQueries[testRow, time.Time, uuid.UUID]{
				First:    func() ([]testRow, error) { leg = "first"; return nil, nil },
				AscSeek:  func(time.Time, uuid.UUID) ([]testRow, error) { leg = "asc"; return nil, nil },
				DescSeek: func(time.Time, uuid.UUID) ([]testRow, error) { leg = "desc"; return nil, nil },
			})
			if err != nil {
				t.Fatalf("DispatchFixed(%q) err: %v", def, err)
			}
			return leg
		}

		if got := run(pagination.SortDesc, nil); got != "first" {
			t.Fatalf("got %q, want first", got)
		}
		if got := run(pagination.SortDesc, &fwd); got != "desc" {
			t.Fatalf("got %q, want desc", got)
		}
		if got := run(pagination.SortDesc, &bwd); got != "asc" {
			t.Fatalf("got %q, want asc", got)
		}
		if got := run(pagination.SortAsc, &fwd); got != "asc" {
			t.Fatalf("got %q, want asc", got)
		}
		if got := run(pagination.SortAsc, &bwd); got != "desc" {
			t.Fatalf("got %q, want desc", got)
		}
	})

	t.Run("DispatchFixedByFlag", func(t *testing.T) {
		t.Parallel()
		run := func(def pagination.SortDir, hasCur, bwd bool) string {
			var leg string
			_, err := pagination.DispatchFixedByFlag(def, hasCur, bwd, pagination.FixedFlagQueries[testRow]{
				First:    func() ([]testRow, error) { leg = "first"; return nil, nil },
				AscSeek:  func() ([]testRow, error) { leg = "asc"; return nil, nil },
				DescSeek: func() ([]testRow, error) { leg = "desc"; return nil, nil },
			})
			if err != nil {
				t.Fatalf("DispatchFixedByFlag unexpected err: %v", err)
			}
			return leg
		}

		if got := run(pagination.SortDesc, false, true); got != "first" {
			t.Fatalf("no cursor got %q, want first", got)
		}
		if got := run(pagination.SortDesc, true, false); got != "desc" {
			t.Fatalf("desc fwd got %q, want desc", got)
		}
		if got := run(pagination.SortDesc, true, true); got != "asc" {
			t.Fatalf("desc bwd got %q, want asc", got)
		}
		if got := run(pagination.SortAsc, true, false); got != "asc" {
			t.Fatalf("asc fwd got %q, want asc", got)
		}
		if got := run(pagination.SortAsc, true, true); got != "desc" {
			t.Fatalf("asc bwd got %q, want desc", got)
		}
	})
}

func TestExecTwoStep(t *testing.T) {
	t.Parallel()

	keyOf := func(r testRow) int { return r.id }

	t.Run("short_circuits_when_primary_fills_limit", func(t *testing.T) {
		t.Parallel()
		secondaryCalled := false
		rows, err := pagination.ExecTwoStep(2, keyOf,
			func(limit int32) ([]testRow, error) {
				if limit != 2 {
					t.Fatalf("primary limit = %d, want 2", limit)
				}
				return []testRow{{id: 1}, {id: 2}}, nil
			},
			func(int32) ([]testRow, error) {
				secondaryCalled = true
				return nil, nil
			},
		)
		if err != nil || secondaryCalled || len(rows) != 2 {
			t.Fatalf("got (len=%d, secondaryCalled=%v, err=%v)", len(rows), secondaryCalled, err)
		}
	})

	t.Run("requests_full_limit_and_deduplicates_cross_partition_moves", func(t *testing.T) {
		t.Parallel()
		var secondaryLimit int32
		rows, err := pagination.ExecTwoStep(3, keyOf,
			func(int32) ([]testRow, error) {
				return []testRow{{id: 1, tag: "p"}, {id: 2, tag: "p"}}, nil
			},
			func(limit int32) ([]testRow, error) {
				secondaryLimit = limit
				// Row 2 moved across partitions under READ COMMITTED; must be skipped without losing row 3.
				return []testRow{{id: 2, tag: "s"}, {id: 3, tag: "s"}, {id: 4, tag: "s"}}, nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if secondaryLimit != 3 {
			t.Fatalf("secondary requested limit = %d, want full limit 3", secondaryLimit)
		}
		want := []testRow{{id: 1, tag: "p"}, {id: 2, tag: "p"}, {id: 3, tag: "s"}}
		if !slices.Equal(rows, want) {
			t.Fatalf("rows = %+v, want %+v", rows, want)
		}
	})

	t.Run("empty_primary_caps_secondary_to_limit", func(t *testing.T) {
		t.Parallel()
		rows, err := pagination.ExecTwoStep(2, keyOf,
			func(int32) ([]testRow, error) { return nil, nil },
			func(int32) ([]testRow, error) { return []testRow{{id: 10}, {id: 11}, {id: 12}}, nil },
		)
		if err != nil || len(rows) != 2 || rows[0].id != 10 || rows[1].id != 11 {
			t.Fatalf("rows = %+v, err = %v", rows, err)
		}
	})

	t.Run("propagates_errors_and_non_positive_limit", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("boom")
		if _, err := pagination.ExecTwoStep(0, keyOf,
			func(limit int32) ([]testRow, error) {
				if limit != 0 {
					t.Fatalf("expected limit 0, got %d", limit)
				}
				return []testRow{{id: 1}}, nil
			},
			func(int32) ([]testRow, error) { t.Fatal("secondary must not run for limit <= 0"); return nil, nil },
		); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}

		if _, err := pagination.ExecTwoStep(3, keyOf,
			func(int32) ([]testRow, error) { return nil, boom },
			func(int32) ([]testRow, error) { t.Fatal("secondary must not run after primary error"); return nil, nil },
		); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}

		if _, err := pagination.ExecTwoStep(3, keyOf,
			func(int32) ([]testRow, error) { return []testRow{{id: 1}}, nil },
			func(int32) ([]testRow, error) { return nil, boom },
		); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})
}

func TestDispatchNullableAxis(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("01960000-0000-7000-8000-000000000005")
	ts := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)

	fwdNonNull := pagination.TimeUUIDCursor(ts, id)
	fwdNonNull.Dir = pagination.DirectionForward
	bwdNonNull := pagination.TimeUUIDCursor(ts, id)
	bwdNonNull.Dir = pagination.DirectionBackward
	fwdNull := pagination.NullableTimeUUIDCursor(nil, id)
	fwdNull.Dir = pagination.DirectionForward
	bwdNull := pagination.NullableTimeUUIDCursor(nil, id)
	bwdNull.Dir = pagination.DirectionBackward

	cases := []struct {
		name      string
		dir       pagination.SortDir
		cur       *pagination.Cursor
		wantCalls []string
		wantIDs   []int
	}{
		{
			name:      "desc_first_stitches_non_null_then_null",
			dir:       pagination.SortDesc,
			cur:       nil,
			wantCalls: []string{"nn_desc_first", "null_desc_first"},
			wantIDs:   []int{1, 2},
		},
		{
			name:      "asc_first_stitches_non_null_then_null",
			dir:       pagination.SortAsc,
			cur:       nil,
			wantCalls: []string{"nn_asc_first", "null_asc_first"},
			wantIDs:   []int{1, 2},
		},
		{
			name:      "desc_fwd_non_null_crosses_into_null",
			dir:       pagination.SortDesc,
			cur:       &fwdNonNull,
			wantCalls: []string{"nn_desc_seek", "null_desc_first"},
			wantIDs:   []int{1, 2},
		},
		{
			name:      "asc_fwd_non_null_crosses_into_null",
			dir:       pagination.SortAsc,
			cur:       &fwdNonNull,
			wantCalls: []string{"nn_asc_seek", "null_asc_first"},
			wantIDs:   []int{1, 2},
		},
		{
			name:      "desc_fwd_null_is_single_step",
			dir:       pagination.SortDesc,
			cur:       &fwdNull,
			wantCalls: []string{"null_desc_seek"},
			wantIDs:   []int{2},
		},
		{
			name:      "asc_fwd_null_is_single_step",
			dir:       pagination.SortAsc,
			cur:       &fwdNull,
			wantCalls: []string{"null_asc_seek"},
			wantIDs:   []int{2},
		},
		{
			name:      "desc_bwd_non_null_is_single_step_reversed",
			dir:       pagination.SortDesc,
			cur:       &bwdNonNull,
			wantCalls: []string{"nn_asc_seek"},
			wantIDs:   []int{1},
		},
		{
			name:      "asc_bwd_non_null_is_single_step_reversed",
			dir:       pagination.SortAsc,
			cur:       &bwdNonNull,
			wantCalls: []string{"nn_desc_seek"},
			wantIDs:   []int{1},
		},
		{
			name:      "desc_bwd_null_crosses_back_into_non_null_tail",
			dir:       pagination.SortDesc,
			cur:       &bwdNull,
			wantCalls: []string{"null_asc_seek", "nn_asc_first"},
			wantIDs:   []int{2, 1},
		},
		{
			name:      "asc_bwd_null_crosses_back_into_non_null_tail",
			dir:       pagination.SortAsc,
			cur:       &bwdNull,
			wantCalls: []string{"null_desc_seek", "nn_desc_first"},
			wantIDs:   []int{2, 1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			q := pagination.NullableAxisQueries[testRow, int, time.Time, uuid.UUID]{
				KeyOf:          func(r testRow) int { return r.id },
				ExtractNonNull: pagination.ExtractTimeUUID,
				ExtractNull:    pagination.ExtractUUID,
				NonNullAscFirst: func(int32) ([]testRow, error) {
					calls = append(calls, "nn_asc_first")
					return []testRow{{id: 1}}, nil
				},
				NonNullDescFirst: func(int32) ([]testRow, error) {
					calls = append(calls, "nn_desc_first")
					return []testRow{{id: 1}}, nil
				},
				NonNullAscSeek: func(time.Time, uuid.UUID, int32) ([]testRow, error) {
					calls = append(calls, "nn_asc_seek")
					return []testRow{{id: 1}}, nil
				},
				NonNullDescSeek: func(time.Time, uuid.UUID, int32) ([]testRow, error) {
					calls = append(calls, "nn_desc_seek")
					return []testRow{{id: 1}}, nil
				},
				NullAscFirst: func(int32) ([]testRow, error) {
					calls = append(calls, "null_asc_first")
					return []testRow{{id: 2}}, nil
				},
				NullDescFirst: func(int32) ([]testRow, error) {
					calls = append(calls, "null_desc_first")
					return []testRow{{id: 2}}, nil
				},
				NullAscSeek: func(uuid.UUID, int32) ([]testRow, error) {
					calls = append(calls, "null_asc_seek")
					return []testRow{{id: 2}}, nil
				},
				NullDescSeek: func(uuid.UUID, int32) ([]testRow, error) {
					calls = append(calls, "null_desc_seek")
					return []testRow{{id: 2}}, nil
				},
			}

			rows, err := pagination.DispatchNullableAxis(tc.dir, pagination.SortDesc, tc.cur, 2, q)
			if err != nil {
				t.Fatalf("DispatchNullableAxis unexpected error: %v", err)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("calls = %v, want %v", calls, tc.wantCalls)
			}
			gotIDs := make([]int, len(rows))
			for i, r := range rows {
				gotIDs[i] = r.id
			}
			if !slices.Equal(gotIDs, tc.wantIDs) {
				t.Fatalf("row IDs = %v, want %v", gotIDs, tc.wantIDs)
			}
		})
	}
}
