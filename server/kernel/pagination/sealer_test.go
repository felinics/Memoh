package pagination_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func newTestSealer(t *testing.T, kid, secret string, previous map[string]string) *pagination.Sealer {
	t.Helper()
	kr, err := kcrypto.NewKeyringFromSecret(kid, secret, previous)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret: %v", err)
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return sealer
}

func mustScope(t *testing.T, proc, principal, field string, dir pagination.SortDir, filterDigest string) pagination.Scope {
	t.Helper()
	s, err := pagination.BindScope(proc, principal, field, dir, filterDigest)
	if err != nil {
		t.Fatalf("BindScope: %v", err)
	}
	return s
}

func TestSealerRoundTripAllValueAndKeyTypes(t *testing.T) {
	t.Parallel()

	sealer := newTestSealer(t, "v1", "unit-test-pagination-cursor-secret-32b!", nil)
	tenantID := uuid.NewV7()
	scope := mustScope(t, "/test.v1.ItemService/ListItems", pagination.PrincipalTenant(tenantID), "created_at", pagination.SortDesc, pagination.NewFilterHasher().Hex())

	// Empty token returns (nil, nil) and nil-receiver accessors return safe zero values.
	empty, err := sealer.Open("", scope)
	if err != nil || empty != nil {
		t.Fatalf("Open(empty) = (%+v, %v), want (nil, nil)", empty, err)
	}
	if empty.IsBackward() || empty.DirectionOrForward() != pagination.DirectionForward || empty.IsNullValue() ||
		empty.TimeParam() != nil || empty.IntParam() != nil ||
		empty.TextParam() != nil || empty.BoolParam() != nil || empty.UUIDParam() != nil ||
		empty.StringKeyParam() != "" || empty.IntKeyParam() != nil || empty.BytesKeyParam() != nil ||
		empty.KeysParam() != nil || empty.ByteKeysParam() != nil {
		t.Fatal("nil Cursor accessors must return zero values")
	}
	for _, reqErr := range []error{
		empty.RequireTime(false), empty.RequireInt(false), empty.RequireText(false),
		empty.RequireBool(false), empty.RequireNoPrimaryValue(),
		empty.RequireUUID(), empty.RequireStringKey(), empty.RequireIntKey(),
		empty.RequireBytesKey(), empty.RequireKeys(2), empty.RequireByteKeys(2),
	} {
		if reqErr != nil {
			t.Fatalf("nil Cursor Require* returned unexpected error: %v", reqErr)
		}
	}

	id := uuid.NewV7()

	t.Run("exact_microsecond_timestamps_and_timezones", func(t *testing.T) {
		t.Parallel()
		loc := time.FixedZone("UTC+8", 8*3600)
		timestamps := []time.Time{
			time.Date(2026, 12, 10, 15, 4, 5, 123456000, loc),
			time.Date(2026, 12, 10, 15, 4, 5, 1000, time.UTC),
			time.Date(2026, 12, 10, 15, 4, 5, 999999000, time.UTC),
			time.Unix(0, 0).UTC(),
			time.Date(1969, 12, 31, 23, 59, 59, 123456000, time.UTC),
			time.Date(1969, 12, 31, 23, 59, 59, 1000, time.UTC),
			time.Date(2100, 1, 1, 0, 0, 0, 654321000, time.UTC),
			{},
		}
		for _, wantTS := range timestamps {
			cur := pagination.TimeUUIDCursor(wantTS, id)
			cur.Dir = pagination.DirectionForward
			tok1, sealErr := sealer.Seal(cur, scope)
			if sealErr != nil {
				t.Fatalf("Seal(%v): %v", wantTS, sealErr)
			}
			tok2, sealErr := sealer.Seal(cur, scope)
			if sealErr != nil {
				t.Fatalf("Seal second(%v): %v", wantTS, sealErr)
			}
			if tok1 == tok2 {
				t.Fatal("AEAD sealing must use a fresh random nonce per Seal call")
			}
			if strings.Contains(tok1, "=") {
				t.Fatalf("expected unpadded base64url token, got %q", tok1)
			}
			got, openErr := sealer.Open(tok1, scope)
			if openErr != nil {
				t.Fatalf("Open(%v): %v", wantTS, openErr)
			}
			if got.Dir != pagination.DirectionForward || got.IsBackward() || got.IsNullValue() {
				t.Fatalf("unexpected direction/null: %+v", got)
			}
			tp := got.TimeParam()
			if tp == nil || !tp.Equal(wantTS.UTC()) || tp.Location() != time.UTC || tp.UnixMicro() != wantTS.UnixMicro() {
				t.Fatalf("TimeParam() = %v (usec=%d), want %v (usec=%d)", tp, tp.UnixMicro(), wantTS.UTC(), wantTS.UnixMicro())
			}
			if gotID := got.UUIDParam(); gotID == nil || *gotID != id {
				t.Fatalf("UUIDParam() = %v, want %v", gotID, id)
			}
			if err := got.RequireTime(false); err != nil {
				t.Fatalf("RequireTime(false): %v", err)
			}
			if err := got.RequireUUID(); err != nil {
				t.Fatalf("RequireUUID: %v", err)
			}
			assertInvalidPageToken(t, got.RequireInt(false))
			assertInvalidPageToken(t, got.RequireText(false))
			assertInvalidPageToken(t, got.RequireBool(false))
			assertInvalidPageToken(t, got.RequireNoPrimaryValue())
			assertInvalidPageToken(t, got.RequireStringKey())
		}
	})

	t.Run("int_zero_negative_and_extremes", func(t *testing.T) {
		t.Parallel()
		for _, want := range []int64{0, -1, -42, 42, math.MinInt64, math.MaxInt64} {
			cur := pagination.IntUUIDCursor(want, id)
			cur.Dir = pagination.DirectionBackward
			tok, sealErr := sealer.Seal(cur, scope)
			if sealErr != nil {
				t.Fatalf("Seal(%d): %v", want, sealErr)
			}
			got, openErr := sealer.Open(tok, scope)
			if openErr != nil {
				t.Fatalf("Open(%d): %v", want, openErr)
			}
			if !got.IsBackward() || got.DirectionOrForward() != pagination.DirectionBackward {
				t.Fatalf("expected backward direction, got %+v", got)
			}
			if np := got.IntParam(); np == nil || *np != want {
				t.Fatalf("IntParam() = %v, want %d", np, want)
			}
			if err := got.RequireInt(false); err != nil {
				t.Fatalf("RequireInt: %v", err)
			}
		}
	})

	t.Run("text_empty_string_vs_non_empty_and_null", func(t *testing.T) {
		t.Parallel()
		for _, want := range []string{"", "ada lovelace", "with|pipe:colon\x00nul"} {
			cur := pagination.TextUUIDCursor(want, id)
			cur.Dir = pagination.DirectionForward
			tok, sealErr := sealer.Seal(cur, scope)
			if sealErr != nil {
				t.Fatalf("Seal(%q): %v", want, sealErr)
			}
			got, openErr := sealer.Open(tok, scope)
			if openErr != nil {
				t.Fatalf("Open(%q): %v", want, openErr)
			}
			if got.IsNullValue() {
				t.Fatalf("expected non-null cursor for %q", want)
			}
			if sp := got.TextParam(); sp == nil || *sp != want {
				t.Fatalf("TextParam() = %v, want %q", sp, want)
			}
			if err := got.RequireText(false); err != nil {
				t.Fatalf("RequireText(false): %v", err)
			}
		}

		nullCur := pagination.NullableTextUUIDCursor(nil, id)
		nullCur.Dir = pagination.DirectionForward
		tok, sealErr := sealer.Seal(nullCur, scope)
		if sealErr != nil {
			t.Fatalf("Seal(null text): %v", sealErr)
		}
		got, openErr := sealer.Open(tok, scope)
		if openErr != nil {
			t.Fatalf("Open(null text): %v", openErr)
		}
		if !got.IsNullValue() || got.TextParam() != nil {
			t.Fatalf("expected IsNull=true and Text=nil, got %+v", got)
		}
		if err := got.RequireText(true); err != nil {
			t.Fatalf("RequireText(true): %v", err)
		}
		assertInvalidPageToken(t, got.RequireText(false))
	})

	t.Run("bool_false_and_true", func(t *testing.T) {
		t.Parallel()
		for _, want := range []bool{false, true} {
			cur := pagination.BoolUUIDCursor(want, id)
			cur.Dir = pagination.DirectionForward
			tok, sealErr := sealer.Seal(cur, scope)
			if sealErr != nil {
				t.Fatalf("Seal(%v): %v", want, sealErr)
			}
			got, openErr := sealer.Open(tok, scope)
			if openErr != nil {
				t.Fatalf("Open(%v): %v", want, openErr)
			}
			if bp := got.BoolParam(); bp == nil || *bp != want {
				t.Fatalf("BoolParam() = %v, want %v", bp, want)
			}
			if reqErr := got.RequireBool(false); reqErr != nil {
				t.Fatalf("RequireBool: %v", reqErr)
			}
		}
	})

	t.Run("null_primary_with_nullable_constructors", func(t *testing.T) {
		t.Parallel()
		nullTimeCur := pagination.NullableTimeUUIDCursor(nil, id)
		nullTimeCur.Dir = pagination.DirectionForward
		tok, sealErr := sealer.Seal(nullTimeCur, scope)
		if sealErr != nil {
			t.Fatalf("Seal(null time): %v", sealErr)
		}
		got, openErr := sealer.Open(tok, scope)
		if openErr != nil {
			t.Fatalf("Open(null time): %v", openErr)
		}
		if !got.IsNullValue() || got.TimeParam() != nil {
			t.Fatalf("expected null primary time, got %+v", got)
		}
		if reqErr := got.RequireTime(true); reqErr != nil {
			t.Fatalf("RequireTime(true): %v", reqErr)
		}
		assertInvalidPageToken(t, got.RequireTime(false))
		assertInvalidPageToken(t, got.RequireNoPrimaryValue())
	})

	t.Run("all_non_uuid_tiebreaker_key_shapes", func(t *testing.T) {
		t.Parallel()
		ts := time.Date(2026, 12, 10, 12, 0, 0, 777888000, time.UTC)

		// StringKey (PK-only and with time).
		skCur := pagination.StringKeyCursor("segment_alpha")
		skCur.Dir = pagination.DirectionForward
		skTok, err := sealer.Seal(skCur, scope)
		if err != nil {
			t.Fatalf("Seal(StringKey): %v", err)
		}
		gotSK, err := sealer.Open(skTok, scope)
		if err != nil || gotSK.StringKeyParam() != "segment_alpha" {
			t.Fatalf("Open(StringKey) = (%+v, %v)", gotSK, err)
		}
		if reqErr := gotSK.RequireNoPrimaryValue(); reqErr != nil {
			t.Fatalf("RequireNoPrimaryValue: %v", reqErr)
		}
		if reqErr := gotSK.RequireStringKey(); reqErr != nil {
			t.Fatalf("RequireStringKey: %v", reqErr)
		}
		assertInvalidPageToken(t, gotSK.RequireUUID())

		// IntKey (PK-only including 0 and negative).
		for _, intKey := range []int64{0, -7, 999999} {
			ikCur := pagination.IntKeyCursor(intKey)
			ikCur.Dir = pagination.DirectionForward
			ikTok, sealErr := sealer.Seal(ikCur, scope)
			if sealErr != nil {
				t.Fatalf("Seal(IntKey %d): %v", intKey, sealErr)
			}
			gotIK, openErr := sealer.Open(ikTok, scope)
			if openErr != nil || gotIK.IntKeyParam() == nil || *gotIK.IntKeyParam() != intKey {
				t.Fatalf("Open(IntKey %d) = (%+v, %v)", intKey, gotIK, openErr)
			}
			if reqErr := gotIK.RequireIntKey(); reqErr != nil {
				t.Fatalf("RequireIntKey: %v", reqErr)
			}
			if reqErr := gotIK.RequireNoPrimaryValue(); reqErr != nil {
				t.Fatalf("RequireNoPrimaryValue: %v", reqErr)
			}
		}

		// BytesKey (raw binary HMAC key with timestamp).
		rawHMAC := []byte{0x00, 0xde, 0xad, 0xbe, 0xef, 0xff}
		bkCur := pagination.TimeBytesKeyCursor(ts, rawHMAC)
		bkCur.Dir = pagination.DirectionForward
		bkTok, err := sealer.Seal(bkCur, scope)
		if err != nil {
			t.Fatalf("Seal(BytesKey): %v", err)
		}
		gotBK, err := sealer.Open(bkTok, scope)
		if err != nil || !bytes.Equal(gotBK.BytesKeyParam(), rawHMAC) || !gotBK.TimeParam().Equal(ts) {
			t.Fatalf("Open(BytesKey) = (%+v, %v)", gotBK, err)
		}
		if reqErr := gotBK.RequireBytesKey(); reqErr != nil {
			t.Fatalf("RequireBytesKey: %v", reqErr)
		}

		// Composite string Keys (3-part with empty trailing element and delimiter chars).
		compKeys := []string{"fp:abc|1", "ADMIN", ""}
		ckCur := pagination.TimeKeysCursor(ts, compKeys...)
		ckCur.Dir = pagination.DirectionForward
		ckTok, err := sealer.Seal(ckCur, scope)
		if err != nil {
			t.Fatalf("Seal(Keys): %v", err)
		}
		gotCK, err := sealer.Open(ckTok, scope)
		if err != nil || !slices.Equal(gotCK.KeysParam(), compKeys) {
			t.Fatalf("Open(Keys) = (%+v, %v)", gotCK, err)
		}
		if reqErr := gotCK.RequireKeys(3); reqErr != nil {
			t.Fatalf("RequireKeys(3): %v", reqErr)
		}
		assertInvalidPageToken(t, gotCK.RequireKeys(2))

		// Composite binary ByteKeys (2-part: raw HMAC + reason bytes, nullable timestamp).
		compByteKeys := [][]byte{rawHMAC, []byte("HARD_BOUNCE")}
		cbCur := pagination.NullableTimeByteKeysCursor(nil, compByteKeys...)
		cbCur.Dir = pagination.DirectionForward
		cbTok, err := sealer.Seal(cbCur, scope)
		if err != nil {
			t.Fatalf("Seal(ByteKeys): %v", err)
		}
		gotCB, err := sealer.Open(cbTok, scope)
		if err != nil || !gotCB.IsNullValue() || len(gotCB.ByteKeysParam()) != 2 ||
			!bytes.Equal(gotCB.ByteKeysParam()[0], rawHMAC) || !bytes.Equal(gotCB.ByteKeysParam()[1], []byte("HARD_BOUNCE")) {
			t.Fatalf("Open(ByteKeys) = (%+v, %v)", gotCB, err)
		}
		if reqErr := gotCB.RequireByteKeys(2); reqErr != nil {
			t.Fatalf("RequireByteKeys(2): %v", reqErr)
		}
		assertInvalidPageToken(t, gotCB.RequireByteKeys(3))
	})
}

func TestSealerKeyRotation(t *testing.T) {
	t.Parallel()

	const (
		secretV1 = "pagination-rotation-key-v1-minimum-32-bytes!"
		secretV2 = "pagination-rotation-key-v2-minimum-32-bytes!"
	)

	sealerV1 := newTestSealer(t, "v1", secretV1, nil)
	sealerV2 := newTestSealer(t, "v2", secretV2, map[string]string{"v1": secretV1})
	sealerV2Only := newTestSealer(t, "v2", secretV2, nil)

	scope := mustScope(t, "/test.v1.Service/List", pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, "")
	id := uuid.NewV7()
	ts := time.Date(2026, 12, 10, 14, 0, 0, 42000, time.UTC)

	cur := pagination.TimeUUIDCursor(ts, id)
	cur.Dir = pagination.DirectionForward
	tokV1, err := sealerV1.Seal(cur, scope)
	if err != nil {
		t.Fatalf("Seal(v1): %v", err)
	}

	// Rotated sealer retaining v1 in previous_keys MUST decrypt v1 tokens seamlessly.
	openedV1, err := sealerV2.Open(tokV1, scope)
	if err != nil {
		t.Fatalf("Open v1 token on rotated v2 sealer failed: %v", err)
	}
	if !openedV1.TimeParam().Equal(ts) || *openedV1.UUIDParam() != id {
		t.Fatalf("unexpected opened v1 cursor: %+v", openedV1)
	}

	// Newly sealed tokens on v2 use kid="v2", so v1-only sealer rejects them as invalid_page_token.
	tokV2, err := sealerV2.Seal(cur, scope)
	if err != nil {
		t.Fatalf("Seal(v2): %v", err)
	}
	_, err = sealerV1.Open(tokV2, scope)
	assertInvalidPageToken(t, err)

	// Once v1 is retired from v2-only sealer, v1 tokens are rejected cleanly as invalid_page_token.
	_, err = sealerV2Only.Open(tokV1, scope)
	assertInvalidPageToken(t, err)
}

func TestSealerAADScopeAndTamperRejection(t *testing.T) {
	t.Parallel()

	sealer := newTestSealer(t, "v1", "unit-test-aad-tamper-cursor-secret-32b!", nil)
	tenantA := uuid.NewV7()
	tenantB := uuid.NewV7()
	userA := uuid.NewV7()
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	filterA := pagination.NewFilterHasher().
		String("query", "alice").
		StringSet("statuses", []string{"OPEN", "PENDING"}).
		Time("from", &from).
		Hex()
	// Identical filter with different set order and non-UTC timezone MUST yield identical digest.
	fromPlus8 := from.In(time.FixedZone("UTC+8", 8*3600))
	filterASame := pagination.NewFilterHasher().
		String("query", "alice").
		StringSet("statuses", []string{"PENDING", "OPEN", "OPEN"}).
		Time("from", &fromPlus8).
		Hex()
	if filterA != filterASame {
		t.Fatalf("canonical filter digests diverged: %q vs %q", filterA, filterASame)
	}

	filterB := pagination.NewFilterHasher().
		String("query", "bob").
		StringSet("statuses", []string{"OPEN", "PENDING"}).
		Time("from", &from).
		Hex()

	scopeA := mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalTenant(tenantA), "created_at", pagination.SortDesc, filterA)
	cur := pagination.TimeUUIDCursor(time.Date(2026, 12, 10, 10, 0, 0, 123000, time.UTC), uuid.NewV7())
	cur.Dir = pagination.DirectionForward

	tok, err := sealer.Seal(cur, scopeA)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// Same scope (including canonicalized filter digest) succeeds regardless of caller's page_size.
	scopeASame := mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalTenant(tenantA), "created_at", pagination.SortDesc, filterASame)
	if _, openErr := sealer.Open(tok, scopeASame); openErr != nil {
		t.Fatalf("Open with equivalent scope failed: %v", openErr)
	}

	// Any AAD dimension change MUST reject with CodeInvalidPageToken on page_token.
	mismatchedScopes := map[string]pagination.Scope{
		"wrong_procedure":       mustScope(t, "/test.v1.Service/ListOther", pagination.PrincipalTenant(tenantA), "created_at", pagination.SortDesc, filterA),
		"wrong_tenant":          mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalTenant(tenantB), "created_at", pagination.SortDesc, filterA),
		"wrong_principal_kind":  mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalUser(userA), "created_at", pagination.SortDesc, filterA),
		"wrong_staff_principal": mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, filterA),
		"wrong_sort_field":      mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalTenant(tenantA), "updated_at", pagination.SortDesc, filterA),
		"wrong_sort_dir":        mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalTenant(tenantA), "created_at", pagination.SortAsc, filterA),
		"wrong_filter":          mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalTenant(tenantA), "created_at", pagination.SortDesc, filterB),
		"cleared_filter":        mustScope(t, "/test.v1.Service/ListItems", pagination.PrincipalTenant(tenantA), "created_at", pagination.SortDesc, ""),
	}
	for name, badScope := range mismatchedScopes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, openErr := sealer.Open(tok, badScope)
			if got != nil {
				t.Fatalf("expected nil cursor for %s, got %+v", name, got)
			}
			assertInvalidPageToken(t, openErr)
		})
	}

	// Byte-level tampering at every position in the decoded envelope MUST fail authentication.
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		t.Fatalf("decode valid token: %v", err)
	}
	for i := range raw {
		tampered := bytes.Clone(raw)
		tampered[i] ^= 0x01
		tamperedTok := base64.RawURLEncoding.EncodeToString(tampered)
		got, openErr := sealer.Open(tamperedTok, scopeA)
		if got != nil {
			t.Fatalf("tampered byte %d returned cursor %+v", i, got)
		}
		assertInvalidPageToken(t, openErr)
	}
}

func TestSealerMalformedTokensAndServerMisconfiguration(t *testing.T) {
	t.Parallel()

	sealer := newTestSealer(t, "v1", "unit-test-malformed-token-secret-32b!", nil)
	scope := mustScope(t, "/test.v1.Service/List", pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, "")

	// Plaintext legacy JSON cursor MUST be rejected (zero compatibility shims).
	legacyJSON := base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"k":"tu","t":"2026-12-10T10:00:00Z","i":"` + uuid.NewV7().String() + `"}`))
	paddedValid := base64.URLEncoding.EncodeToString([]byte{1, 2, 'v', '1', 0, 0, 0, 0})
	wrongVersion := base64.RawURLEncoding.EncodeToString(append([]byte{2, 2, 'v', '1'}, make([]byte, 40)...))
	zeroKIDLen := base64.RawURLEncoding.EncodeToString(append([]byte{1, 0}, make([]byte, 40)...))
	truncatedHeader := base64.RawURLEncoding.EncodeToString([]byte{1, 2})
	truncatedCT := base64.RawURLEncoding.EncodeToString([]byte{1, 2, 'v', '1', 1, 2, 3})
	oversized := strings.Repeat("a", 5000)

	for name, bad := range map[string]string{
		"whitespace":       "   ",
		"not_base64":       "!!!not-base64!!!",
		"legacy_json":      legacyJSON,
		"padded_base64":    paddedValid,
		"wrong_version":    wrongVersion,
		"zero_kid_len":     zeroKIDLen,
		"truncated_header": truncatedHeader,
		"truncated_ct":     truncatedCT,
		"oversized":        oversized,
		"newline_suffix":   "abcd\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := sealer.Open(bad, scope)
			if got != nil {
				t.Fatalf("expected nil cursor for %s, got %+v", name, got)
			}
			assertInvalidPageToken(t, err)
		})
	}

	// Nil Sealer returns internal error even for empty token.
	var nilSealer *pagination.Sealer
	_, err := nilSealer.Open("", scope)
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != apperr.KindInternal || ae.Code != pagination.CodeCursorSealerUnavailable {
		t.Fatalf("nil Sealer.Open err = %v, want KindInternal/%s", err, pagination.CodeCursorSealerUnavailable)
	}
	_, err = nilSealer.Seal(pagination.UUIDKeyCursor(uuid.NewV7()), scope)
	ae, ok = errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != apperr.KindInternal || ae.Code != pagination.CodeCursorSealerUnavailable {
		t.Fatalf("nil Sealer.Seal err = %v, want KindInternal/%s", err, pagination.CodeCursorSealerUnavailable)
	}

	// Invalid Scope fails closed on both Seal and Open (including empty token).
	if _, err := sealer.Open("", pagination.Scope{}); err == nil {
		t.Fatal("expected Open with zero Scope to return error")
	}
	cur := pagination.UUIDKeyCursor(uuid.NewV7())
	cur.Dir = pagination.DirectionForward
	if _, err := sealer.Seal(cur, pagination.Scope{}); err == nil {
		t.Fatal("expected Seal with zero Scope to return error")
	}

	// Oversized composite cursor exceeding Open's maxEncodedTokenLen (4096) MUST fail Seal
	// instead of emitting an unopenable token.
	maxPart := strings.Repeat("x", 1024)
	oversizedCur := pagination.Cursor{
		Dir:  pagination.DirectionForward,
		Keys: []string{maxPart, maxPart, maxPart},
	}
	if _, sealErr := sealer.Seal(oversizedCur, scope); sealErr == nil {
		t.Fatal("expected oversized cursor exceeding maxEncodedTokenLen to fail Seal")
	}

	// Invalid Cursor invariants fail Seal explicitly instead of returning empty string silently.
	nilUUID := uuid.Nil()
	badCursors := []pagination.Cursor{
		{UUID: new(uuid.NewV7())},                                                                // missing Dir
		{Dir: pagination.DirectionForward},                                                       // missing tiebreaker
		{Dir: pagination.DirectionForward, UUID: &nilUUID},                                       // nil UUID
		{Dir: pagination.DirectionForward, UUID: new(uuid.NewV7()), StringKey: "dup"},            // two tiebreakers
		{Dir: pagination.DirectionForward, IsNull: true, Text: new(""), UUID: new(uuid.NewV7())}, // null + value
		{Dir: pagination.DirectionForward, Int: new(int64(1)), Text: new("a"), UUID: new(uuid.NewV7())},
		{Dir: pagination.DirectionForward, StringKey: strings.Repeat("x", 2000)},
	}
	for i, badCur := range badCursors {
		if _, err := sealer.Seal(badCur, scope); err == nil {
			t.Fatalf("badCursors[%d] unexpectedly succeeded Seal", i)
		}
	}
}

func TestFilterHasherDisambiguatesTypesAndBoundaries(t *testing.T) {
	t.Parallel()

	// Field-boundary collision resistance: ("a","bc") != ("ab","c").
	h1 := pagination.NewFilterHasher().String("a", "bc").Hex()
	h2 := pagination.NewFilterHasher().String("ab", "c").Hex()
	if h1 == h2 {
		t.Fatal("FilterHasher failed length-prefix boundary separation")
	}

	// nil vs zero values must produce distinct digests.
	if pagination.NewFilterHasher().OptionalString("q", nil).Hex() ==
		pagination.NewFilterHasher().OptionalString("q", new("")).Hex() {
		t.Fatal("OptionalString(nil) must differ from OptionalString(\"\")")
	}
	if pagination.NewFilterHasher().OptionalInt64("n", nil).Hex() ==
		pagination.NewFilterHasher().OptionalInt64("n", new(int64(0))).Hex() {
		t.Fatal("OptionalInt64(nil) must differ from OptionalInt64(0)")
	}
	if pagination.NewFilterHasher().OptionalBool("b", nil).Hex() ==
		pagination.NewFilterHasher().OptionalBool("b", new(false)).Hex() {
		t.Fatal("OptionalBool(nil) must differ from OptionalBool(false)")
	}
	if pagination.NewFilterHasher().Bytes("raw", nil).Hex() ==
		pagination.NewFilterHasher().Bytes("raw", []byte{}).Hex() {
		t.Fatal("Bytes(nil) must differ from Bytes([]byte{})")
	}

	// UUID and UUIDs helpers.
	u1, u2 := uuid.NewV7(), uuid.NewV7()
	if pagination.NewFilterHasher().UUID("id", &u1).Hex() == pagination.NewFilterHasher().UUID("id", &u2).Hex() {
		t.Fatal("distinct UUID filters must hash differently")
	}
	if pagination.NewFilterHasher().UUIDs("ids", []uuid.UUID{u1, u2}).Hex() ==
		pagination.NewFilterHasher().UUIDs("ids", []uuid.UUID{u2, u1}).Hex() {
		t.Fatal("ordered UUIDs must distinguish order")
	}

	// BindScope validation checks.
	if _, err := pagination.BindScope("", pagination.PrincipalStaffGlobal, "created_at", pagination.SortDesc, ""); err == nil {
		t.Fatal("empty procedure must fail BindScope")
	}
	if _, err := pagination.BindScope("/svc/List", "", "created_at", pagination.SortDesc, ""); err == nil {
		t.Fatal("empty principalScope must fail BindScope")
	}
	if _, err := pagination.BindScope("/svc/List", pagination.PrincipalStaffGlobal, "", pagination.SortDesc, ""); err == nil {
		t.Fatal("empty sortField must fail BindScope")
	}
	if _, err := pagination.BindScope("/svc/List", pagination.PrincipalStaffGlobal, "created_at", "invalid", ""); err == nil {
		t.Fatal("invalid sortDir must fail BindScope")
	}
	if got := pagination.PrincipalStaffUser(u1); got != "staff_user:"+u1.String() {
		t.Fatalf("PrincipalStaffUser = %q", got)
	}

	// Nil receiver, empty sets, nil optional Time/UUID, and Bool(true).
	var nilHasher *pagination.FilterHasher
	if nilHasher.Hex() != pagination.NewFilterHasher().Hex() {
		t.Fatal("nil FilterHasher.Hex() must match empty FilterHasher.Hex()")
	}
	if pagination.NewFilterHasher().StringSet("s", nil).Hex() != pagination.NewFilterHasher().StringSet("s", []string{}).Hex() {
		t.Fatal("empty StringSet slices must produce identical digests")
	}
	if pagination.NewFilterHasher().Bool("flag", true).Hex() == pagination.NewFilterHasher().Bool("flag", false).Hex() {
		t.Fatal("Bool(true) must differ from Bool(false)")
	}
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if pagination.NewFilterHasher().Time("from", nil).Hex() == pagination.NewFilterHasher().Time("from", &now).Hex() {
		t.Fatal("Time(nil) must differ from non-nil Time")
	}
	if pagination.NewFilterHasher().UUID("u", nil).Hex() == pagination.NewFilterHasher().UUID("u", &u1).Hex() {
		t.Fatal("UUID(nil) must differ from non-nil UUID")
	}
}

func TestSealerAdditionalConstructorsAndMalformedPlaintext(t *testing.T) {
	t.Parallel()

	// NewSealer error paths.
	if _, err := pagination.NewSealer(nil); err == nil {
		t.Fatal("NewSealer(nil) must return error")
	}
	longKID := strings.Repeat("k", 256)
	longKR, err := kcrypto.NewKeyringFromSecret(longKID, "unit-test-long-kid-secret-32-bytes!", nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(longKID): %v", err)
	}
	if _, sealerErr := pagination.NewSealer(longKR); sealerErr == nil {
		t.Fatal("NewSealer with >255-byte kid must return error")
	}

	const secret = "unit-test-extra-constructors-secret-32b!"
	kr, err := kcrypto.NewKeyringFromSecret("v1", secret, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret: %v", err)
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	scope := mustScope(t, "/test.v1.Service/List", pagination.PrincipalPublic, "created_at", pagination.SortAsc, "")
	id := uuid.NewV7()
	ts := time.Date(2026, 12, 10, 11, 22, 33, 444555000, time.UTC)
	rawKey := []byte{0x01, 0x02, 0x03}

	// Cover every remaining exported Cursor constructor (both nil and non-nil variants).
	constructors := []pagination.Cursor{
		pagination.NullableTimeUUIDCursor(&ts, id),
		pagination.NullableIntUUIDCursor(nil, id),
		pagination.NullableIntUUIDCursor(new(int64(-99)), id),
		pagination.NullableTextUUIDCursor(new("alpha"), id),
		pagination.BoolUUIDCursor(true, id),
		pagination.TimeStringKeyCursor(ts, "seg-1"),
		pagination.NullableTimeStringKeyCursor(nil, "seg-2"),
		pagination.NullableTimeStringKeyCursor(&ts, "seg-3"),
		pagination.TimeByteKeysCursor(ts, rawKey, []byte("reason")),
		pagination.NullableTimeByteKeysCursor(&ts, rawKey, []byte("reason")),
		pagination.BytesKeyCursor(rawKey),
	}
	for i, c := range constructors {
		c.Dir = pagination.DirectionForward
		tok, sealErr := sealer.Seal(c, scope)
		if sealErr != nil {
			t.Fatalf("constructor[%d] Seal failed: %v", i, sealErr)
		}
		opened, openErr := sealer.Open(tok, scope)
		if openErr != nil || opened == nil {
			t.Fatalf("constructor[%d] Open failed: (%+v, %v)", i, opened, openErr)
		}
	}

	// Seal authenticates exact binary plaintext invariants; corrupting plaintext before encryption
	// (e.g. a buggy writer) must still be rejected by Open as CodeInvalidPageToken.
	sealRawPlaintext := func(pt []byte) string {
		aad := "v1|2:v1|21:/test.v1.Service/List|6:public|10:created_at|3:asc|0:"
		env, encErr := kr.Encrypt(pagination.CursorPurpose, pt, aad)
		if encErr != nil {
			t.Fatalf("Encrypt raw plaintext: %v", encErr)
		}
		ct, decErr := base64.StdEncoding.DecodeString(env.CT)
		if decErr != nil {
			t.Fatalf("decode env.CT: %v", decErr)
		}
		raw := append([]byte{1, 2, 'v', '1'}, ct...)
		return base64.RawURLEncoding.EncodeToString(raw)
	}

	nilUUIDBytes := make([]byte, 16)
	validUUIDBytes := id[:]
	malformedPlaintexts := map[string][]byte{
		"empty":                  {},
		"reserved_bit_7":         append([]byte{0x81, 1}, validUUIDBytes...),
		"reserved_bit_6":         append([]byte{0x41, 1}, validUUIDBytes...),
		"dir_zero":               append([]byte{0x00, 1}, validUUIDBytes...),
		"dir_three":              append([]byte{0x03, 1}, validUUIDBytes...),
		"null_with_value":        append([]byte{0x01 | 0x04 | (1 << 3), 1}, append(make([]byte, 8), validUUIDBytes...)...),
		"invalid_value_kind":     append([]byte{0x01 | (5 << 3), 1}, validUUIDBytes...),
		"invalid_bool_byte":      append([]byte{0x01 | (4 << 3), 1, 2}, validUUIDBytes...),
		"invalid_key_kind":       {0x01, 99},
		"truncated_uuid":         {0x01, 1, 0xaa, 0xbb},
		"nil_uuid":               append([]byte{0x01, 1}, nilUUIDBytes...),
		"empty_string_key":       {0x01, 2, 0, 0},
		"empty_bytes_key":        {0x01, 4, 0, 0},
		"zero_composite_keys":    {0x01, 5, 0},
		"zero_composite_bytes":   {0x01, 6, 0},
		"truncated_int64":        {0x01, 3, 1, 2, 3},
		"trailing_garbage_bytes": append(append([]byte{0x01, 1}, validUUIDBytes...), 0xff),
	}
	for name, pt := range malformedPlaintexts {
		t.Run("malformed_plaintext_"+name, func(t *testing.T) {
			t.Parallel()
			got, openErr := sealer.Open(sealRawPlaintext(pt), scope)
			if got != nil {
				t.Fatalf("expected nil cursor for %s, got %+v", name, got)
			}
			assertInvalidPageToken(t, openErr)
		})
	}
}
