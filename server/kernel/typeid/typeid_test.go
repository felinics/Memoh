package typeid_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	tenantPrefix struct{}
	userPrefix   struct{}

	TenantID = typeid.ID[tenantPrefix]
	UserID   = typeid.ID[userPrefix]
)

func (tenantPrefix) Prefix() string { return "tnt" }

func (userPrefix) Prefix() string { return "usr" }

func TestTypeIDRoundTripAndPrefixIsolation(t *testing.T) {
	t.Parallel()

	tid := typeid.NewV7[tenantPrefix]()
	str := tid.String()
	if !strings.HasPrefix(str, "tnt_") || len(str) != 4+26 {
		t.Fatalf("unexpected formatted TenantID: %q", str)
	}

	parsed, err := typeid.Parse[tenantPrefix](str)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if parsed != tid || parsed.UUID() != tid.UUID() {
		t.Fatalf("round-trip mismatch: got %v, want %v", parsed, tid)
	}

	// Cross-prefix rejection at runtime boundary (compile-time types already distinct).
	if _, parseErr := typeid.Parse[userPrefix](str); parseErr == nil {
		t.Fatalf("expected prefix mismatch error when parsing tnt_ into UserID")
	}

	// Leading char overflow rejection (> '7').
	if _, parseErr := typeid.Parse[tenantPrefix]("tnt_80000000000000000000000000"); parseErr == nil {
		t.Fatalf("expected overflow error for leading char > '7'")
	}

	// Go 1.27 encoding/json/v2 round-trip.
	type payload struct {
		TenantID TenantID `json:"tenant_id"`
		UserID   *UserID  `json:"user_id,omitzero"`
	}
	b, err := json.Marshal(payload{TenantID: tid})
	if err != nil {
		t.Fatalf("json/v2 Marshal: %v", err)
	}
	var out payload
	if unmarshalErr := json.Unmarshal(b, &out); unmarshalErr != nil {
		t.Fatalf("json/v2 Unmarshal: %v", unmarshalErr)
	}
	if out.TenantID != tid || out.UserID != nil {
		t.Fatalf("json/v2 round-trip mismatch: %+v", out)
	}
}

func TestParseStrictAndParseAny(t *testing.T) {
	t.Parallel()

	tid := typeid.NewV7[tenantPrefix]()
	uid := typeid.NewV4[userPrefix]()

	// Empty UnmarshalText remains zero for JSON/text interoperability.
	var empty TenantID
	if err := empty.UnmarshalText(nil); err != nil || !empty.IsZero() {
		t.Fatalf("UnmarshalText(nil) = (%v, %v), want zero nil", empty, err)
	}

	// ParseStrict accepts canonical non-zero TypeIDs.
	gotTenant, err := typeid.ParseStrict[tenantPrefix](tid.String())
	if err != nil || gotTenant != tid {
		t.Fatalf("ParseStrict(%q) = (%v, %v), want %v", tid, gotTenant, err, tid)
	}
	for _, invalid := range []string{
		"",
		"   ",
		tid.UUID().String(),
		uuid.Nil().String(),
		"tnt_00000000000000000000000000",
		uid.String(),
		" " + tid.String(),
		tid.String() + " ",
		"tnt_80000000000000000000000000",
		"tnt_short",
	} {
		if _, parseErr := typeid.ParseStrict[tenantPrefix](invalid); parseErr == nil {
			t.Errorf("ParseStrict(%q) succeeded, want error", invalid)
		}
	}

	// ParseAny accepts any valid lowercase ASCII prefix + 26-char Crockford Base32 non-zero payload.
	for _, tc := range []struct {
		raw        string
		wantPrefix string
		wantUUID   uuid.UUID
	}{
		{raw: tid.String(), wantPrefix: "tnt", wantUUID: tid.UUID()},
		{raw: uid.String(), wantPrefix: "usr", wantUUID: uid.UUID()},
		{raw: "custom_kind_" + strings.TrimPrefix(tid.String(), "tnt_"), wantPrefix: "custom_kind", wantUUID: tid.UUID()},
	} {
		pfx, gotUUID, parseErr := typeid.ParseAny(tc.raw)
		if parseErr != nil || pfx != tc.wantPrefix || gotUUID != tc.wantUUID {
			t.Errorf("ParseAny(%q) = (%q, %v, %v), want (%q, %v, nil)", tc.raw, pfx, gotUUID, parseErr, tc.wantPrefix, tc.wantUUID)
		}
	}

	validSuffix := strings.TrimPrefix(tid.String(), "tnt_")
	for _, invalid := range []string{
		"",
		"   ",
		tid.UUID().String(),
		uuid.Nil().String(),
		"_" + validSuffix,
		"_a_" + validSuffix,
		"a__" + validSuffix,
		"TM_" + validSuffix,
		"a1_" + validSuffix,
		"a-b_" + validSuffix,
		strings.Repeat("a", 64) + "_" + validSuffix,
		"tnt_00000000000000000000000000",
		"tnt_80000000000000000000000000",
		"tnt_short",
		"tnt_" + strings.ToUpper(validSuffix),
		" " + tid.String(),
		tid.String() + "\n",
	} {
		if pfx, gotUUID, parseErr := typeid.ParseAny(invalid); parseErr == nil {
			t.Errorf("ParseAny(%q) = (%q, %v, nil), want error", invalid, pfx, gotUUID)
		}
	}
}
