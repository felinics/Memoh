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

func TestOpenSetTenantRolesAndPermissions(t *testing.T) {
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
		iampub.PermPATManage != "iam:pat:manage" ||
		iampub.PermTenantRead != "iam:tenant:read" ||
		iampub.PermTenantWrite != "iam:tenant:write" ||
		iampub.PermTenantDelete != "iam:tenant:delete" ||
		iampub.PermTenantTransfer != "iam:tenant:transfer" ||
		iampub.PermMemberWrite != "iam:member:write" ||
		iampub.PermInvitationManage != "iam:invitation:manage" ||
		iampub.PermTenantKeyManage != "iam:tenant_key:manage" {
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
		t.Fatalf("GenerateStructuredToken tenant key: %v", err)
	}
	if got := iampub.MachineCredentialKind(tkToken); got != authctx.CredentialTenantAPIKey {
		t.Fatalf("MachineCredentialKind(mc_tk_staging) = %q, want %q", got, authctx.CredentialTenantAPIKey)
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
			value:  iampub.RegisterWithPasswordInput{Email: "a@example.test", Password: secretPass, SignupInviteCode: secretCode, TenantInvitationToken: secretToken},
			secret: secretPass,
		},
		{
			name:   "RegisterWithPasswordInput.SignupInviteCode",
			value:  iampub.RegisterWithPasswordInput{Email: "a@example.test", SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "RegisterWithPasswordInput.TenantInvitationToken",
			value:  iampub.RegisterWithPasswordInput{Email: "a@example.test", TenantInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "SendEmailOTPInput.SignupInviteCode",
			value:  iampub.SendEmailOTPInput{Email: "a@example.test", SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "SendEmailOTPInput.TenantInvitationToken",
			value:  iampub.SendEmailOTPInput{Email: "a@example.test", TenantInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "VerifyEmailOTPInput.SignupInviteCode",
			value:  iampub.VerifyEmailOTPInput{Email: "a@example.test", SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "VerifyEmailOTPInput.TenantInvitationToken",
			value:  iampub.VerifyEmailOTPInput{Email: "a@example.test", TenantInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "VerifyEmailMagicLinkInput.MagicToken",
			value:  iampub.VerifyEmailMagicLinkInput{MagicToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "VerifyEmailMagicLinkInput.SignupInviteCode",
			value:  iampub.VerifyEmailMagicLinkInput{SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "VerifyEmailMagicLinkInput.TenantInvitationToken",
			value:  iampub.VerifyEmailMagicLinkInput{TenantInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "GoogleOneTapConfig.Nonce",
			value:  iampub.GoogleOneTapConfig{Enabled: true, ClientID: "client-id", Nonce: secretToken},
			secret: secretToken,
		},
		{
			name:   "GoogleOneTapConfig.BrowserBinding",
			value:  iampub.GoogleOneTapConfig{Enabled: true, ClientID: "client-id", BrowserBinding: secretToken},
			secret: secretToken,
		},
		{
			name:   "CompleteGoogleOneTapInput.Credential",
			value:  iampub.CompleteGoogleOneTapInput{Credential: secretPass},
			secret: secretPass,
		},
		{
			name:   "CompleteGoogleOneTapInput.BrowserBinding",
			value:  iampub.CompleteGoogleOneTapInput{BrowserBinding: secretToken},
			secret: secretToken,
		},
		{
			name:   "CompleteGoogleOneTapInput.SignupInviteCode",
			value:  iampub.CompleteGoogleOneTapInput{SignupInviteCode: secretCode},
			secret: secretCode,
		},
		{
			name:   "CompleteGoogleOneTapInput.TenantInvitationToken",
			value:  iampub.CompleteGoogleOneTapInput{TenantInvitationToken: secretToken},
			secret: secretToken,
		},
		{
			name:   "InspectTenantInvitationInput.Token",
			value:  iampub.InspectTenantInvitationInput{Token: secretToken},
			secret: secretToken,
		},
		{
			name:   "RespondTenantInvitationInput.Token",
			value:  iampub.RespondTenantInvitationInput{Token: secretToken},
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
			name: "IssuedTenantInvitation",
			value: iampub.IssuedTenantInvitation{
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

func TestTenantInvitationHelpersAndTenantSuspension(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	tenantToken, _, _, err := crypto.GenerateStructuredToken(iampub.TenantInvitationTokenPrefix, 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken(%q): %v", iampub.TenantInvitationTokenPrefix, err)
	}
	if !iampub.IsTenantInvitationTokenShape(tenantToken) {
		t.Fatalf("IsTenantInvitationTokenShape(%q) = false, want true", tenantToken)
	}
	if iampub.IsTenantInvitationTokenShape("mc_ecc_" + strings.Repeat("A", 38)) {
		t.Fatal("IsTenantInvitationTokenShape accepted wrong prefix")
	}

	for _, valid := range []iampub.TenantInvitationStatus{
		iampub.TenantInvitationPending,
		iampub.TenantInvitationAccepted,
		iampub.TenantInvitationRevoked,
		iampub.TenantInvitationExpired,
	} {
		if !valid.Valid() {
			t.Errorf("TenantInvitationStatus(%q).Valid() = false, want true", valid)
		}
	}
	if iampub.TenantInvitationStatus("ACTIVE").Valid() {
		t.Error("TenantInvitationStatus(ACTIVE).Valid() = true, want false")
	}

	var activeTenant iampub.Tenant
	if activeTenant.IsSuspended() {
		t.Fatal("Tenant without SuspendedAt reported IsSuspended() = true")
	}
	activeTenant.SuspendedAt = &now
	if !activeTenant.IsSuspended() {
		t.Fatal("Tenant with SuspendedAt reported IsSuspended() = false")
	}
}

func TestKillSwitchDefinitionsLeaveDefaultDescriptionEmpty(t *testing.T) {
	t.Parallel()

	defs := iampub.KillSwitchDefinitions()
	if len(defs) != 1 {
		t.Fatalf("len(KillSwitchDefinitions()) = %d, want 1", len(defs))
	}
	if defs[0].Key != iampub.FlagTenantCreationPaused {
		t.Fatalf("defs[0].Key = %q, want %q", defs[0].Key, iampub.FlagTenantCreationPaused)
	}
	if defs[0].Description != "" {
		t.Fatalf("defs[0].Description = %q, want empty default description", defs[0].Description)
	}
}

func TestAvatarBaseURLAndAvatarURL(t *testing.T) {
	t.Parallel()

	const key = "users/usr_123/019b0000-0000-7000-8000-000000000001.webp"

	// Mode A (external CDN base URL takes precedence over API public_base_url).
	cdnBase := iampub.AvatarBaseURL("https://api.memoh.example/", "https://avatars.memoh.example/")
	if cdnBase != "https://avatars.memoh.example" {
		t.Fatalf("AvatarBaseURL(CDN) = %q, want https://avatars.memoh.example", cdnBase)
	}
	if got := iampub.AvatarURL(cdnBase, key); got != "https://avatars.memoh.example/"+key {
		t.Fatalf("AvatarURL(CDN) = %q, want https://avatars.memoh.example/%s", got, key)
	}

	// Mode A with CDN path prefix.
	prefixedCDN := iampub.AvatarBaseURL("https://api.memoh.example", "https://cdn.memoh.example/avatars/")
	if got := iampub.AvatarURL(prefixedCDN, "/"+key); got != "https://cdn.memoh.example/avatars/"+key {
		t.Fatalf("AvatarURL(CDN prefix) = %q", got)
	}

	// Mode B (API origin proxy when avatar public_base_url is unset).
	proxyBase := iampub.AvatarBaseURL("https://api.memoh.example/", "")
	if proxyBase != "https://api.memoh.example"+iampub.AvatarRoutePrefix {
		t.Fatalf("AvatarBaseURL(proxy) = %q, want https://api.memoh.example%s", proxyBase, iampub.AvatarRoutePrefix)
	}
	if got := iampub.AvatarURL(proxyBase, key); got != "https://api.memoh.example"+iampub.AvatarRoutePrefix+"/"+key {
		t.Fatalf("AvatarURL(proxy) = %q", got)
	}

	// Empty inputs return empty strings.
	if got := iampub.AvatarBaseURL("  ", ""); got != "" {
		t.Fatalf("AvatarBaseURL(empty) = %q, want empty", got)
	}
	if got := iampub.AvatarURL("", key); got != "" {
		t.Fatalf("AvatarURL(empty base) = %q, want empty", got)
	}
	if got := iampub.AvatarURL(cdnBase, "  / "); got != "" {
		t.Fatalf("AvatarURL(empty key) = %q, want empty", got)
	}
}

func TestMaskEmailAndRateIPKey(t *testing.T) {
	t.Parallel()

	emailCases := []struct {
		in   string
		want string
	}{
		{in: "alice@example.com", want: "a***@example.com"},
		{in: "x@example.com", want: "x***@example.com"},
		{in: "日本語@example.com", want: "日***@example.com"},
		{in: "@example.com", want: "***"},
		{in: "missing-at", want: "***"},
		{in: "", want: "***"},
	}
	for _, tc := range emailCases {
		if got := iampub.MaskEmail(tc.in); got != tc.want {
			t.Errorf("MaskEmail(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	ipCases := []struct {
		in   string
		want string
	}{
		{in: "198.51.100.42", want: "198.51.100.42"},
		{in: "  203.0.113.9 \t", want: "203.0.113.9"},
		{in: "::ffff:198.51.100.42", want: "198.51.100.42"},
		{in: "::ffff:198.51.100.42%eth0", want: "198.51.100.42"},
		{in: "2001:0db8::0001", want: "2001:db8::1"},
		{in: "fe80::1%eth0", want: "fe80::1"},
		{in: "", want: "unknown"},
		{in: "   ", want: "unknown"},
		{in: "invalid-ip", want: "unknown"},
		{in: "198.51.100.42:8080", want: "unknown"},
	}
	for _, tc := range ipCases {
		if got := iampub.RateIPKey(tc.in); got != tc.want {
			t.Errorf("RateIPKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
