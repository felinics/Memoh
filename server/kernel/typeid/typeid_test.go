package typeid_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	teamPrefix struct{}
	userPrefix struct{}

	TeamID = typeid.ID[teamPrefix]
	UserID = typeid.ID[userPrefix]
)

func (teamPrefix) Prefix() string { return "tm" }

func (userPrefix) Prefix() string { return "usr" }

func TestTypeIDRoundTripAndPrefixIsolation(t *testing.T) {
	t.Parallel()

	tid := typeid.NewV7[teamPrefix]()
	str := tid.String()
	if !strings.HasPrefix(str, "tm_") || len(str) != 3+26 {
		t.Fatalf("unexpected formatted TeamID: %q", str)
	}

	parsed, err := typeid.Parse[teamPrefix](str)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if parsed != tid || parsed.UUID() != tid.UUID() {
		t.Fatalf("round-trip mismatch: got %v, want %v", parsed, tid)
	}

	// Cross-prefix rejection at runtime boundary (compile-time types already distinct).
	if _, parseErr := typeid.Parse[userPrefix](str); parseErr == nil {
		t.Fatalf("expected prefix mismatch error when parsing tm_ into UserID")
	}

	// Leading char overflow rejection (> '7').
	if _, parseErr := typeid.Parse[teamPrefix]("tm_80000000000000000000000000"); parseErr == nil {
		t.Fatalf("expected overflow error for leading char > '7'")
	}

	// Go 1.27 encoding/json/v2 round-trip.
	type payload struct {
		TeamID TeamID  `json:"team_id"`
		UserID *UserID `json:"user_id,omitzero"`
	}
	b, err := json.Marshal(payload{TeamID: tid})
	if err != nil {
		t.Fatalf("json/v2 Marshal: %v", err)
	}
	var out payload
	if unmarshalErr := json.Unmarshal(b, &out); unmarshalErr != nil {
		t.Fatalf("json/v2 Unmarshal: %v", unmarshalErr)
	}
	if out.TeamID != tid || out.UserID != nil {
		t.Fatalf("json/v2 round-trip mismatch: %+v", out)
	}
}

func TestParseStrictAndParseAny(t *testing.T) {
	t.Parallel()

	tid := typeid.NewV7[teamPrefix]()
	uid := typeid.NewV4[userPrefix]()

	// Empty UnmarshalText remains zero for JSON/text interoperability.
	var empty TeamID
	if err := empty.UnmarshalText(nil); err != nil || !empty.IsZero() {
		t.Fatalf("UnmarshalText(nil) = (%v, %v), want zero nil", empty, err)
	}

	// ParseStrict accepts canonical non-zero TypeIDs.
	gotTeam, err := typeid.ParseStrict[teamPrefix](tid.String())
	if err != nil || gotTeam != tid {
		t.Fatalf("ParseStrict(%q) = (%v, %v), want %v", tid, gotTeam, err, tid)
	}
	for _, invalid := range []string{
		"",
		"   ",
		tid.UUID().String(),
		uuid.Nil().String(),
		"tm_00000000000000000000000000",
		uid.String(),
		" " + tid.String(),
		tid.String() + " ",
		"tm_80000000000000000000000000",
		"tm_short",
	} {
		if _, parseErr := typeid.ParseStrict[teamPrefix](invalid); parseErr == nil {
			t.Errorf("ParseStrict(%q) succeeded, want error", invalid)
		}
	}

	// ParseAny accepts any valid lowercase ASCII prefix + 26-char Crockford Base32 non-zero payload.
	for _, tc := range []struct {
		raw        string
		wantPrefix string
		wantUUID   uuid.UUID
	}{
		{raw: tid.String(), wantPrefix: "tm", wantUUID: tid.UUID()},
		{raw: uid.String(), wantPrefix: "usr", wantUUID: uid.UUID()},
		{raw: "custom_kind_" + strings.TrimPrefix(tid.String(), "tm_"), wantPrefix: "custom_kind", wantUUID: tid.UUID()},
	} {
		pfx, gotUUID, parseErr := typeid.ParseAny(tc.raw)
		if parseErr != nil || pfx != tc.wantPrefix || gotUUID != tc.wantUUID {
			t.Errorf("ParseAny(%q) = (%q, %v, %v), want (%q, %v, nil)", tc.raw, pfx, gotUUID, parseErr, tc.wantPrefix, tc.wantUUID)
		}
	}

	validSuffix := strings.TrimPrefix(tid.String(), "tm_")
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
		"tm_00000000000000000000000000",
		"tm_80000000000000000000000000",
		"tm_short",
		"tm_" + strings.ToUpper(validSuffix),
		" " + tid.String(),
		tid.String() + "\n",
	} {
		if pfx, gotUUID, parseErr := typeid.ParseAny(invalid); parseErr == nil {
			t.Errorf("ParseAny(%q) = (%q, %v, nil), want error", invalid, pfx, gotUUID)
		}
	}
}
