package typeid_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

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
