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

	raw := uuid.NewV7()
	cases := []struct {
		name      string
		prefix    string
		wantVer   byte
		makeNew   func() (string, uuid.UUID)
		format    func(uuid.UUID) string
		parseID   func(string) (uuid.UUID, error)
		parseUUID func(string) (uuid.UUID, error)
		field     string
	}{
		{
			name: "UserID", prefix: "usr", wantVer: 7, field: "user_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewUserID(); return id.String(), id.UUID() },
			format:    iampub.FormatUserID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseUserID(s); return id.UUID(), err },
			parseUUID: iampub.ParseUserUUID,
		},
		{
			name: "TeamID", prefix: "tm", wantVer: 7, field: "team_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewTeamID(); return id.String(), id.UUID() },
			format:    iampub.FormatTeamID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseTeamID(s); return id.UUID(), err },
			parseUUID: iampub.ParseTeamUUID,
		},
		{
			name: "TeamInvitationID", prefix: "tinv", wantVer: 7, field: "invitation_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewTeamInvitationID(); return id.String(), id.UUID() },
			format:    iampub.FormatTeamInvitationID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseTeamInvitationID(s); return id.UUID(), err },
			parseUUID: iampub.ParseTeamInvitationUUID,
		},
		{
			name: "SessionID", prefix: "ses", wantVer: 7, field: "session_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewSessionID(); return id.String(), id.UUID() },
			format:    iampub.FormatSessionID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseSessionID(s); return id.UUID(), err },
			parseUUID: iampub.ParseSessionUUID,
		},
		{
			name: "PasskeyID", prefix: "pky", wantVer: 7, field: "passkey_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewPasskeyID(); return id.String(), id.UUID() },
			format:    iampub.FormatPasskeyID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParsePasskeyID(s); return id.UUID(), err },
			parseUUID: iampub.ParsePasskeyUUID,
		},
		{
			name: "TeamAPIKeyID", prefix: "tak", wantVer: 7, field: "key_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewTeamAPIKeyID(); return id.String(), id.UUID() },
			format:    iampub.FormatTeamAPIKeyID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseTeamAPIKeyID(s); return id.UUID(), err },
			parseUUID: iampub.ParseTeamAPIKeyUUID,
		},
		{
			name: "PersonalAccessTokenID", prefix: "pat", wantVer: 7, field: "token_id",
			makeNew: func() (string, uuid.UUID) { id := iampub.NewPersonalAccessTokenID(); return id.String(), id.UUID() },
			format:  iampub.FormatPersonalAccessTokenID,
			parseID: func(s string) (uuid.UUID, error) {
				id, err := iampub.ParsePersonalAccessTokenID(s)
				return id.UUID(), err
			},
			parseUUID: iampub.ParsePersonalAccessTokenUUID,
		},
		{
			name: "OAuthIdentityID", prefix: "oai", wantVer: 7, field: "identity_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewOAuthIdentityID(); return id.String(), id.UUID() },
			format:    iampub.FormatOAuthIdentityID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseOAuthIdentityID(s); return id.UUID(), err },
			parseUUID: iampub.ParseOAuthIdentityUUID,
		},
		{
			name: "EmailChangeID", prefix: "emc", wantVer: 7, field: "request_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewEmailChangeID(); return id.String(), id.UUID() },
			format:    iampub.FormatEmailChangeID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseEmailChangeID(s); return id.UUID(), err },
			parseUUID: iampub.ParseEmailChangeUUID,
		},
		{
			name: "ChallengeID", prefix: "chl", wantVer: 4, field: "challenge_id",
			makeNew:   func() (string, uuid.UUID) { id := iampub.NewChallengeID(); return id.String(), id.UUID() },
			format:    iampub.FormatChallengeID,
			parseID:   func(s string) (uuid.UUID, error) { id, err := iampub.ParseChallengeID(s); return id.UUID(), err },
			parseUUID: iampub.ParseChallengeUUID,
		},
		{
			name: "DeviceAuthorizationID", prefix: "dva", wantVer: 7, field: "device_authorization_id",
			makeNew: func() (string, uuid.UUID) { id := iampub.NewDeviceAuthorizationID(); return id.String(), id.UUID() },
			format:  iampub.FormatDeviceAuthorizationID,
			parseID: func(s string) (uuid.UUID, error) {
				id, err := iampub.ParseDeviceAuthorizationID(s)
				return id.UUID(), err
			},
			parseUUID: iampub.ParseDeviceAuthorizationUUID,
		},
		{
			name: "AuthSecurityEventID", prefix: "ase", wantVer: 7, field: "event_id",
			makeNew: func() (string, uuid.UUID) { id := iampub.NewAuthSecurityEventID(); return id.String(), id.UUID() },
			format:  iampub.FormatAuthSecurityEventID,
			parseID: func(s string) (uuid.UUID, error) {
				id, err := iampub.ParseAuthSecurityEventID(s)
				return id.UUID(), err
			},
			parseUUID: iampub.ParseAuthSecurityEventUUID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := tc.format(uuid.Nil()); got != "" {
				t.Fatalf("Format(Nil) = %q, want empty string", got)
			}

			wire, u := tc.makeNew()
			if !strings.HasPrefix(wire, tc.prefix+"_") {
				t.Fatalf("wire = %q, want prefix %q_", wire, tc.prefix)
			}
			if gotVer := u[6] >> 4; gotVer != tc.wantVer {
				t.Fatalf("UUID version = %d, want %d", gotVer, tc.wantVer)
			}
			if got := tc.format(u); got != wire {
				t.Fatalf("Format(u) = %q, want %q", got, wire)
			}
			if got, err := tc.parseID(wire); err != nil || got != u {
				t.Fatalf("ParseID(%q) = (%v, %v), want %v", wire, got, err, u)
			}
			for _, good := range []string{wire, "  " + wire + "  "} {
				got, err := tc.parseUUID(good)
				if err != nil || got != u {
					t.Fatalf("ParseUUID(%q) = (%v, %v), want %v", good, got, err, u)
				}
			}

			wrongWire := iampub.FormatUserID(raw)
			if tc.prefix == "usr" {
				wrongWire = iampub.FormatTeamID(raw)
			}
			badInputs := []string{
				"",
				"   ",
				u.String(),
				" " + u.String() + " ",
				wrongWire,
				uuid.Nil().String(),
				tc.prefix + "_00000000000000000000000000",
				tc.prefix + "_short",
				"not-a-typeid",
			}
			for _, bad := range badInputs {
				if _, err := tc.parseID(bad); err == nil {
					t.Errorf("ParseID(%q) succeeded, want error", bad)
				}
				got, err := tc.parseUUID(bad)
				_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, iampub.CodeInvalidInput)
				wantVCode := apperr.ViolationInvalidFormat
				if strings.TrimSpace(bad) == "" {
					wantVCode = apperr.ViolationRequired
				}
				_ = apperrtest.RequireViolation(t, err, tc.field, wantVCode)
				if got != uuid.Nil() {
					t.Fatalf("ParseUUID(%q) returned non-nil uuid %s on error", bad, got)
				}
			}
		})
	}
}
