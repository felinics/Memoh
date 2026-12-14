package public_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestOpenSetTeamRolesAndPermissions(t *testing.T) {
	t.Parallel()

	for _, valid := range []iampub.Role{iampub.RoleOwner, iampub.RoleAdmin, iampub.RoleMember, "AUDITOR_2"} {
		if !valid.Valid() {
			t.Errorf("Role(%q).Valid() = false, want true", valid)
		}
	}
	for _, invalid := range []iampub.Role{"", "A", "owner", "9ADMIN", "BAD-ROLE", iampub.Role(strings.Repeat("R", 65))} {
		if invalid.Valid() {
			t.Errorf("Role(%q).Valid() = true, want false", invalid)
		}
	}

	if iampub.PermSelfRead != "iam:self:read" ||
		iampub.PermTeamRead != "iam:team:read" ||
		iampub.PermTeamWrite != "iam:team:write" ||
		iampub.PermTeamDelete != "iam:team:delete" ||
		iampub.PermTeamTransfer != "iam:team:transfer" ||
		iampub.PermMemberWrite != "iam:member:write" ||
		iampub.PermInvitationManage != "iam:invitation:manage" ||
		iampub.PermTeamKeyManage != "iam:team_key:manage" {
		t.Fatal("IAM permission constants drifted from proto contract")
	}
}

func TestOpenSetEnvironmentAndMachineCredentialKind(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{iampub.EnvLive, iampub.EnvTest, "staging", "dev-1", "qa_2", "ab"} {
		if !iampub.ValidEnvironment(valid) {
			t.Errorf("ValidEnvironment(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "a", "LIVE", "1live", "bad env", strings.Repeat("a", 33)} {
		if iampub.ValidEnvironment(invalid) {
			t.Errorf("ValidEnvironment(%q) = true, want false", invalid)
		}
	}

	tkToken, _, _, err := crypto.GenerateStructuredToken("mc_tk_staging", 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken team key: %v", err)
	}
	if got := iampub.MachineCredentialKind(tkToken); got != authctx.CredentialTeamAPIKey {
		t.Fatalf("MachineCredentialKind(mc_tk_staging) = %q, want %q", got, authctx.CredentialTeamAPIKey)
	}

	patToken, _, _, err := crypto.GenerateStructuredToken("mc_pat_sandbox", 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken pat: %v", err)
	}
	if got := iampub.MachineCredentialKind(patToken); got != authctx.CredentialPAT {
		t.Fatalf("MachineCredentialKind(mc_pat_sandbox) = %q, want %q", got, authctx.CredentialPAT)
	}
}

func TestZeroPIIEventPayloads(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	alertRaw, err := json.Marshal(iampub.SecurityAlertV1{
		AlertID:    uuid.NewV7(),
		UserID:     uuid.NewV7(),
		Locale:     "en-US",
		AlertKind:  iampub.SecurityAlertTOTPEnabled,
		OccurredAt: now,
	})
	if err != nil {
		t.Fatalf("marshal SecurityAlertV1: %v", err)
	}
	if strings.Contains(string(alertRaw), "to_email") {
		t.Fatalf("SecurityAlertV1 unexpectedly contains to_email: %s", alertRaw)
	}
}

func TestTenancyAndInvitationDeliveryModes(t *testing.T) {
	t.Parallel()

	for _, valid := range []iampub.TenancyMode{iampub.TenancyModeSingle, iampub.TenancyModeMulti} {
		if !valid.Valid() {
			t.Errorf("TenancyMode(%q).Valid() = false, want true", valid)
		}
	}
	for _, invalid := range []iampub.TenancyMode{"", "SINGLE_TENANT", "shared", "single"} {
		if invalid.Valid() {
			t.Errorf("TenancyMode(%q).Valid() = true, want false", invalid)
		}
	}

	for _, valid := range []iampub.InvitationDeliveryMode{iampub.InvitationDeliveryModeEmail, iampub.InvitationDeliveryModeManualLink} {
		if !valid.Valid() {
			t.Errorf("InvitationDeliveryMode(%q).Valid() = false, want true", valid)
		}
	}
	for _, invalid := range []iampub.InvitationDeliveryMode{"", "email", "manual_link", "SMS"} {
		if invalid.Valid() {
			t.Errorf("InvitationDeliveryMode(%q).Valid() = true, want false", invalid)
		}
	}
}

func TestPasswordAndInviteDTOsRedactSecretsInJSON(t *testing.T) {
	t.Parallel()

	const (
		secretPass  = "super-secret-passphrase-123"
		secretPath  = "/invite?token=mc_tinv_secret"
		secretCode  = "mc_sinv_secret_code_value"
		secretToken = "mc_tinv_secret_token_value"
	)
	cases := []struct {
		name   string
		value  any
		secret string
	}{
		{
			name:   "RegisterWithPasswordInput",
			value:  iampub.RegisterWithPasswordInput{Email: "a@example.test", Password: secretPass, SignupInviteCode: secretCode, TeamInvitationToken: secretToken},
			secret: secretPass,
		},
		{
			name:   "RegisterWithPasswordInput.SignupInviteCode",
			value:  iampub.RegisterWithPasswordInput{Email: "a@example.test", SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "RegisterWithPasswordInput.TeamInvitationToken",
			value:  iampub.RegisterWithPasswordInput{Email: "a@example.test", TeamInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "SendEmailOTPInput.SignupInviteCode",
			value:  iampub.SendEmailOTPInput{Email: "a@example.test", SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "SendEmailOTPInput.TeamInvitationToken",
			value:  iampub.SendEmailOTPInput{Email: "a@example.test", TeamInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "VerifyEmailOTPInput.SignupInviteCode",
			value:  iampub.VerifyEmailOTPInput{Email: "a@example.test", SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "VerifyEmailOTPInput.TeamInvitationToken",
			value:  iampub.VerifyEmailOTPInput{Email: "a@example.test", TeamInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "InspectTeamInvitationInput.Token",
			value:  iampub.InspectTeamInvitationInput{Token: secretToken},
			secret: secretToken,
		},
		{
			name:   "RespondTeamInvitationInput.Token",
			value:  iampub.RespondTeamInvitationInput{Token: secretToken},
			secret: secretToken,
		},
		{
			name:   "LoginWithPasswordInput",
			value:  iampub.LoginWithPasswordInput{Email: "a@example.test", Password: secretPass},
			secret: secretPass,
		},
		{
			name:   "ChangePasswordInput",
			value:  iampub.ChangePasswordInput{CurrentPassword: secretPass, NewPassword: secretPass},
			secret: secretPass,
		},
		{
			name:   "StepUpProof",
			value:  iampub.StepUpProof{Password: secretPass},
			secret: secretPass,
		},
		{
			name:   "PasswordStepUp",
			value:  iampub.PasswordStepUp{Password: secretPass},
			secret: secretPass,
		},
		{
			name: "IssuedTeamInvitation",
			value: iampub.IssuedTeamInvitation{
				DeliveryMode:     iampub.InvitationDeliveryModeManualLink,
				ManualInvitePath: secretPath,
			},
			secret: secretPath,
		},
	}

	for _, tc := range cases {
		raw, err := json.Marshal(tc.value)
		if err != nil {
			t.Fatalf("marshal %s: %v", tc.name, err)
		}
		if strings.Contains(string(raw), tc.secret) {
			t.Fatalf("%s leaked secret in JSON output: %s", tc.name, raw)
		}
	}
}

func TestTeamInvitationHelpersAndTeamSuspension(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	teamToken, _, _, err := crypto.GenerateStructuredToken(iampub.TeamInvitationTokenPrefix, 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken(%q): %v", iampub.TeamInvitationTokenPrefix, err)
	}
	if !iampub.IsTeamInvitationTokenShape(teamToken) {
		t.Fatalf("IsTeamInvitationTokenShape(%q) = false, want true", teamToken)
	}
	if iampub.IsTeamInvitationTokenShape("mc_ecc_" + strings.Repeat("A", 38)) {
		t.Fatal("IsTeamInvitationTokenShape accepted wrong prefix")
	}

	for _, valid := range []iampub.TeamInvitationStatus{
		iampub.TeamInvitationPending,
		iampub.TeamInvitationAccepted,
		iampub.TeamInvitationRevoked,
		iampub.TeamInvitationExpired,
	} {
		if !valid.Valid() {
			t.Errorf("TeamInvitationStatus(%q).Valid() = false, want true", valid)
		}
	}
	if iampub.TeamInvitationStatus("ACTIVE").Valid() {
		t.Error("TeamInvitationStatus(ACTIVE).Valid() = true, want false")
	}

	var activeTeam iampub.Team
	if activeTeam.IsSuspended() {
		t.Fatal("Team without SuspendedAt reported IsSuspended() = true")
	}
	activeTeam.SuspendedAt = &now
	if !activeTeam.IsSuspended() {
		t.Fatal("Team with SuspendedAt reported IsSuspended() = false")
	}
}

func TestKillSwitchDefinitionsLeaveDefaultDescriptionEmpty(t *testing.T) {
	t.Parallel()

	defs := iampub.KillSwitchDefinitions()
	if len(defs) != 1 {
		t.Fatalf("len(KillSwitchDefinitions()) = %d, want 1", len(defs))
	}
	if defs[0].Key != iampub.FlagTeamCreationPaused {
		t.Fatalf("defs[0].Key = %q, want %q", defs[0].Key, iampub.FlagTeamCreationPaused)
	}
	if defs[0].Description != "" {
		t.Fatalf("defs[0].Description = %q, want empty default description", defs[0].Description)
	}
}
