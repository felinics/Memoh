package public_test

import (
	"strings"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestTypedIDLifecycleAndFormatting(t *testing.T) {
	t.Parallel()

	if got := iampub.FormatTeamID(uuid.Nil()); got != "" {
		t.Fatalf("FormatTeamID(Nil) = %q, want empty string", got)
	}
	if got := iampub.FormatUserID(uuid.Nil()); got != "" {
		t.Fatalf("FormatUserID(Nil) = %q, want empty string", got)
	}
	if got := iampub.FormatTeamInvitationID(uuid.Nil()); got != "" {
		t.Fatalf("FormatTeamInvitationID(Nil) = %q, want empty string", got)
	}

	raw := uuid.NewV7()
	if got := iampub.FormatTeamID(raw); got != iampub.TeamIDFromUUID(raw).String() || !strings.HasPrefix(got, "tm_") {
		t.Fatalf("FormatTeamID = %q", got)
	}
	if got := iampub.FormatUserID(raw); got != iampub.UserIDFromUUID(raw).String() || !strings.HasPrefix(got, "usr_") {
		t.Fatalf("FormatUserID = %q", got)
	}
	tinvID := iampub.NewTeamInvitationID()
	if !strings.HasPrefix(tinvID.String(), "tinv_") {
		t.Fatalf("TeamInvitationID string = %q, want tinv_ prefix", tinvID.String())
	}
	parsedTinv, parseErr := iampub.ParseTeamInvitationID(tinvID.String())
	if parseErr != nil || parsedTinv != tinvID || iampub.TeamInvitationIDFromUUID(tinvID.UUID()) != tinvID {
		t.Fatalf("TeamInvitationID round-trip failed: parsed=%v err=%v", parsedTinv, parseErr)
	}
	if got := iampub.FormatTeamInvitationID(raw); got != iampub.TeamInvitationIDFromUUID(raw).String() || !strings.HasPrefix(got, "tinv_") {
		t.Fatalf("FormatTeamInvitationID = %q", got)
	}
}

func TestParseTypedOrBareUUIDHelpers(t *testing.T) {
	t.Parallel()

	rawTeam := uuid.NewV7()
	rawUser := uuid.NewV7()
	rawTeamInvitation := uuid.NewV7()

	teamWire := iampub.FormatTeamID(rawTeam)
	userWire := iampub.FormatUserID(rawUser)
	teamInvitationWire := iampub.FormatTeamInvitationID(rawTeamInvitation)

	cases := []struct {
		name      string
		wantField string
		parse     func(string) (uuid.UUID, error)
		good      []struct {
			in   string
			want uuid.UUID
		}
		bad []string
	}{
		{
			name:      "ParseTeamUUID",
			wantField: "team_id",
			parse:     iampub.ParseTeamUUID,
			good: []struct {
				in   string
				want uuid.UUID
			}{
				{in: teamWire, want: rawTeam},
				{in: "  " + teamWire + "  ", want: rawTeam},
				{in: rawTeam.String(), want: rawTeam},
				{in: " " + rawTeam.String() + " ", want: rawTeam},
			},
			bad: []string{
				"",
				"   ",
				userWire,
				teamInvitationWire,
				uuid.Nil().String(),
				"tm_00000000000000000000000000",
				"tm_short",
				"not-a-uuid",
			},
		},
		{
			name:      "ParseUserUUID",
			wantField: "user_id",
			parse:     iampub.ParseUserUUID,
			good: []struct {
				in   string
				want uuid.UUID
			}{
				{in: userWire, want: rawUser},
				{in: "  " + userWire + "  ", want: rawUser},
				{in: rawUser.String(), want: rawUser},
			},
			bad: []string{
				"",
				"   ",
				teamWire,
				teamInvitationWire,
				uuid.Nil().String(),
				"usr_00000000000000000000000000",
				"usr_bad",
				"not-a-uuid",
			},
		},
		{
			name:      "ParseTeamInvitationUUID",
			wantField: "invitation_id",
			parse:     iampub.ParseTeamInvitationUUID,
			good: []struct {
				in   string
				want uuid.UUID
			}{
				{in: teamInvitationWire, want: rawTeamInvitation},
				{in: "  " + teamInvitationWire + "  ", want: rawTeamInvitation},
				{in: rawTeamInvitation.String(), want: rawTeamInvitation},
			},
			bad: []string{
				"",
				"   ",
				teamWire,
				userWire,
				uuid.Nil().String(),
				"tinv_00000000000000000000000000",
				"tinv_bad",
				"not-a-uuid",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, g := range tc.good {
				got, err := tc.parse(g.in)
				if err != nil {
					t.Fatalf("%s(%q) unexpected error: %v", tc.name, g.in, err)
				}
				if got != g.want {
					t.Fatalf("%s(%q) = %s, want %s", tc.name, g.in, got, g.want)
				}
			}
			for _, b := range tc.bad {
				got, err := tc.parse(b)
				_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, iampub.CodeInvalidInput)
				wantVCode := apperr.ViolationInvalidFormat
				if strings.TrimSpace(b) == "" {
					wantVCode = apperr.ViolationRequired
				}
				_ = apperrtest.RequireViolation(t, err, tc.wantField, wantVCode)
				if got != uuid.Nil() {
					t.Fatalf("%s(%q) returned non-nil uuid %s on error", tc.name, b, got)
				}
			}
		})
	}
}
