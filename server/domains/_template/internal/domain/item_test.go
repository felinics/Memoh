package domain_test

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestNewItemAndInvariants(t *testing.T) {
	t.Parallel()

	teamID := uuid.NewV7()
	actorID := uuid.NewV7()
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	item, err := domain.NewItem(teamID, actorID, "  Starter Item  ", now)
	if err != nil {
		t.Fatalf("NewItem valid input failed: %v", err)
	}
	if item.ID.IsZero() || item.Name != "Starter Item" || item.TeamID != teamID || item.CreatedBy != actorID || !item.CreatedAt.Equal(now) {
		t.Fatalf("unexpected Item: %+v", item)
	}
	pub := item.ToPublic()
	if pub.ID != item.ID || pub.Name != item.Name || pub.TeamID != item.TeamID {
		t.Fatalf("unexpected ToPublic conversion: %+v", pub)
	}

	cases := []struct {
		name          string
		teamID        uuid.UUID
		actorID       uuid.UUID
		rawName       string
		wantField     string
		wantViolation string
	}{
		{name: "nil_team", teamID: uuid.Nil(), actorID: actorID, rawName: "Valid", wantField: "team_id", wantViolation: apperr.ViolationRequired},
		{name: "nil_actor", teamID: teamID, actorID: uuid.Nil(), rawName: "Valid", wantField: "actor_id", wantViolation: apperr.ViolationRequired},
		{name: "blank_name", teamID: teamID, actorID: actorID, rawName: "   ", wantField: "name", wantViolation: apperr.ViolationRequired},
		{name: "too_long_name", teamID: teamID, actorID: actorID, rawName: strings.Repeat("a", domain.MaxItemNameLen+1), wantField: "name", wantViolation: apperr.ViolationMaxLength},
		{name: "control_char_name", teamID: teamID, actorID: actorID, rawName: "bad\nname", wantField: "name", wantViolation: apperr.ViolationInvalidCharacters},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := domain.NewItem(tc.teamID, tc.actorID, tc.rawName, now)
			_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
			_ = apperrtest.RequireViolation(t, err, tc.wantField, tc.wantViolation)
		})
	}

	// Verify multi-field accumulation collects all missing/invalid inputs in one pass.
	_, multiErr := domain.NewItem(uuid.Nil(), uuid.Nil(), "   ", now)
	_ = apperrtest.RequireViolations(t, multiErr, 3)
	_ = apperrtest.RequireViolation(t, multiErr, "team_id", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, multiErr, "actor_id", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, multiErr, "name", apperr.ViolationRequired)
}

func TestCheckTeamQuota(t *testing.T) {
	t.Parallel()

	if err := domain.CheckTeamQuota(9, 10); err != nil {
		t.Fatalf("CheckTeamQuota(9, 10) unexpected error: %v", err)
	}
	_ = apperrtest.RequireCode(t, domain.CheckTeamQuota(10, 10), public.CodeQuotaExceeded)
}
