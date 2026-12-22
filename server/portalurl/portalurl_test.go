package portalurl_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/portalurl"
)

func TestPortalBuilders(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		got  string
		want string
	}{
		{"login_plain", portalurl.Login(""), "/login"},
		{"login_magic", portalurl.LoginMagic(), "/login/magic"},
		{"login_root_omits_return_to", portalurl.Login("/"), "/login"},
		{
			"login_with_return_to",
			portalurl.Login("/settings/account?tab=security#account.security.mfa"),
			"/login?return_to=%2Fsettings%2Faccount%3Ftab%3Dsecurity%23account.security.mfa",
		},
		{"login_sanitizes_malicious_return_to", portalurl.Login("https://evil.example/phish"), "/login"},
		{"login_sanitizes_auth_loop_return_to", portalurl.Login("/login/mfa?methods=totp"), "/login"},
		{
			"login_with_outcome",
			portalurl.LoginWithOutcome("INVITE_REQUIRED", "/notifications?filter=unread"),
			"/login?outcome=INVITE_REQUIRED&return_to=%2Fnotifications%3Ffilter%3Dunread",
		},
		{
			"login_with_error",
			portalurl.LoginWithError("iam.oauth_link_required", "/settings/team"),
			"/login?error=iam.oauth_link_required&return_to=%2Fsettings%2Fteam",
		},
		{
			"login_mfa_with_methods_and_return_to",
			portalurl.LoginMFA([]string{"totp", "passkey", "totp"}, "/settings/account?tab=tokens"),
			"/login/mfa?methods=totp%2Cpasskey&return_to=%2Fsettings%2Faccount%3Ftab%3Dtokens",
		},
		{"login_mfa_without_return_to", portalurl.LoginMFA([]string{"totp"}, ""), "/login/mfa?methods=totp"},
		{"signup_complete", portalurl.SignupComplete("/settings/team"), "/signup/complete?return_to=%2Fsettings%2Fteam"},
		{"signup_complete_plain", portalurl.SignupComplete(""), "/signup/complete"},
		{"device", portalurl.Device(), "/device"},
		{"device_with_code", portalurl.DeviceWithCode("BCDF-GHJK"), "/device?user_code=BCDF-GHJK"},
		{"tenant_invite_escaped", portalurl.TenantInvite("tok/with spaces?x=1"), "/teams/invites/tok%2Fwith%20spaces%3Fx=1"},
		{"email_change_cancel_status", portalurl.EmailChangeCancelStatus("canceled"), "/settings/email-change?status=canceled"},
		{"notifications", portalurl.Notifications(), "/notifications"},
		{"account_security_passkeys", portalurl.AccountSecurityPasskeys(), "/settings/account#account.security.passkeys"},
		{"account_security_password", portalurl.AccountSecurityPassword(), "/settings/account#account.security.password"},
		{"account_security_sessions", portalurl.AccountSecuritySessions(), "/settings/account#account.security.sessions"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.got != tc.want {
				t.Fatalf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}

func TestSanitizeReturnToBlocksPortalAuthLoops(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		in    string
		extra []string
		want  string
	}{
		{"safe_settings_path", "/settings/account?tab=security#account.security.mfa", nil, "/settings/account?tab=security#account.security.mfa"},
		{"reject_login", "/login", nil, "/"},
		{"reject_login_mfa", "/login/mfa?methods=totp", nil, "/"},
		{"reject_login_uppercase", "/LOGIN?outcome=X", nil, "/"},
		{"reject_logout", "/logout", nil, "/"},
		{"reject_signup_complete", "/signup/complete?return_to=/", nil, "/"},
		{"reject_auth_prefix", "/auth/v1/oauth/google/start", nil, "/"},
		{"allow_login_sibling", "/login-help", nil, "/login-help"},
		{"reject_extra_prefix", "/admin/auth/callback", []string{"/admin/auth"}, "/"},
		{"allow_non_matching_extra_prefix", "/admin/dashboard", []string{"/admin/auth"}, "/admin/dashboard"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := portalurl.SanitizeReturnTo(tc.in, tc.extra...)
			if got != tc.want {
				t.Fatalf("SanitizeReturnTo(%q, %v) = %q, want %q", tc.in, tc.extra, got, tc.want)
			}
			if again := portalurl.SanitizeReturnTo(got, tc.extra...); again != got {
				t.Fatalf("SanitizeReturnTo not idempotent: %q -> %q -> %q", tc.in, got, again)
			}
		})
	}

	if got := portalurl.AppendReturnTo("/custom-login", "/login/mfa"); got != "/custom-login" {
		t.Fatalf("AppendReturnTo auth loop = %q, want /custom-login", got)
	}
	if got := portalurl.AppendReturnTo("/custom-login", "/settings/account"); got != "/custom-login?return_to=%2Fsettings%2Faccount" {
		t.Fatalf("AppendReturnTo valid = %q", got)
	}
}

func TestContractSamples(t *testing.T) {
	t.Parallel()

	samples := []struct {
		name string
		got  string
		want string
	}{
		{name: "login", got: portalurl.Login(""), want: "/login"},                                                                                                                               // contract-url
		{name: "login_magic", got: portalurl.LoginMagic(), want: "/login/magic"},                                                                                                                // contract-url
		{name: "login_with_return_to", got: portalurl.Login("/settings/account"), want: "/login?return_to=%2Fsettings%2Faccount"},                                                               // contract-url
		{name: "login_with_outcome", got: portalurl.LoginWithOutcome("WAITLIST_REQUIRED", ""), want: "/login?outcome=WAITLIST_REQUIRED"},                                                        // contract-url
		{name: "login_with_error", got: portalurl.LoginWithError("iam.oauth_link_required", "/settings/account"), want: "/login?error=iam.oauth_link_required&return_to=%2Fsettings%2Faccount"}, // contract-url
		{name: "login_mfa", got: portalurl.LoginMFA([]string{"totp"}, "/settings/account"), want: "/login/mfa?methods=totp&return_to=%2Fsettings%2Faccount"},                                    // contract-url
		{name: "signup_complete", got: portalurl.SignupComplete("/settings/account"), want: "/signup/complete?return_to=%2Fsettings%2Faccount"},                                                 // contract-url
		{name: "device", got: portalurl.Device(), want: "/device"},                                                                                                                              // contract-url
		{name: "device_with_code", got: portalurl.DeviceWithCode("ABCD-1234"), want: "/device?user_code=ABCD-1234"},                                                                             // contract-url
		{name: "tenant_invite", got: portalurl.TenantInvite("tok_sample123"), want: "/teams/invites/tok_sample123"},                                                                             // contract-url
		{name: "email_change_cancel_status", got: portalurl.EmailChangeCancelStatus("cancelled"), want: "/settings/email-change?status=cancelled"},                                              // contract-url
		{name: "notifications", got: portalurl.Notifications(), want: "/notifications"},                                                                                                         // contract-url
		{name: "account_security_passkeys", got: portalurl.AccountSecurityPasskeys(), want: "/settings/account#account.security.passkeys"},                                                      // contract-url
		{name: "account_security_password", got: portalurl.AccountSecurityPassword(), want: "/settings/account#account.security.password"},                                                      // contract-url
		{name: "account_security_sessions", got: portalurl.AccountSecuritySessions(), want: "/settings/account#account.security.sessions"},                                                      // contract-url
	}

	for _, s := range samples {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			if s.got != s.want {
				t.Fatalf("got %q, want %q", s.got, s.want)
			}
		})
	}
}
