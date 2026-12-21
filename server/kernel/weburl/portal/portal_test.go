package portal_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/weburl/portal"
)

func TestPortalBuilders(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		got  string
		want string
	}{
		{"login_plain", portal.Login(""), "/login"},
		{"login_magic", portal.LoginMagic(), "/login/magic"},
		{"login_root_omits_return_to", portal.Login("/"), "/login"},
		{
			"login_with_return_to",
			portal.Login("/settings/account?tab=security#account.security.mfa"),
			"/login?return_to=%2Fsettings%2Faccount%3Ftab%3Dsecurity%23account.security.mfa",
		},
		{"login_sanitizes_malicious_return_to", portal.Login("https://evil.example/phish"), "/login"},
		{
			"login_with_outcome",
			portal.LoginWithOutcome("INVITE_REQUIRED", "/notifications?filter=unread"),
			"/login?outcome=INVITE_REQUIRED&return_to=%2Fnotifications%3Ffilter%3Dunread",
		},
		{
			"login_with_error",
			portal.LoginWithError("iam.oauth_link_required", "/settings/team"),
			"/login?error=iam.oauth_link_required&return_to=%2Fsettings%2Fteam",
		},
		{
			"login_mfa_with_methods_and_return_to",
			portal.LoginMFA([]string{"totp", "passkey", "totp"}, "/settings/account?tab=tokens"),
			"/login/mfa?methods=totp%2Cpasskey&return_to=%2Fsettings%2Faccount%3Ftab%3Dtokens",
		},
		{"login_mfa_without_return_to", portal.LoginMFA([]string{"totp"}, ""), "/login/mfa?methods=totp"},
		{"signup_complete", portal.SignupComplete("/settings/team"), "/signup/complete?return_to=%2Fsettings%2Fteam"},
		{"signup_complete_plain", portal.SignupComplete(""), "/signup/complete"},
		{"device", portal.Device(), "/device"},
		{"device_with_code", portal.DeviceWithCode("BCDF-GHJK"), "/device?user_code=BCDF-GHJK"},
		{"tenant_invite_escaped", portal.TenantInvite("tok/with spaces?x=1"), "/teams/invites/tok%2Fwith%20spaces%3Fx=1"},
		{"email_change_cancel_status", portal.EmailChangeCancelStatus("canceled"), "/settings/email-change?status=canceled"},
		{"notifications", portal.Notifications(), "/notifications"},
		{"account_security_passkeys", portal.AccountSecurityPasskeys(), "/settings/account#account.security.passkeys"},
		{"account_security_password", portal.AccountSecurityPassword(), "/settings/account#account.security.password"},
		{"account_security_sessions", portal.AccountSecuritySessions(), "/settings/account#account.security.sessions"},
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

func TestContractSamples(t *testing.T) {
	t.Parallel()

	samples := []struct {
		name string
		got  string
		want string
	}{
		{name: "login", got: portal.Login(""), want: "/login"},                                                                                                                               // contract-url
		{name: "login_magic", got: portal.LoginMagic(), want: "/login/magic"},                                                                                                                // contract-url
		{name: "login_with_return_to", got: portal.Login("/settings/account"), want: "/login?return_to=%2Fsettings%2Faccount"},                                                               // contract-url
		{name: "login_with_outcome", got: portal.LoginWithOutcome("WAITLIST_REQUIRED", ""), want: "/login?outcome=WAITLIST_REQUIRED"},                                                        // contract-url
		{name: "login_with_error", got: portal.LoginWithError("iam.oauth_link_required", "/settings/account"), want: "/login?error=iam.oauth_link_required&return_to=%2Fsettings%2Faccount"}, // contract-url
		{name: "login_mfa", got: portal.LoginMFA([]string{"totp"}, "/settings/account"), want: "/login/mfa?methods=totp&return_to=%2Fsettings%2Faccount"},                                    // contract-url
		{name: "signup_complete", got: portal.SignupComplete("/settings/account"), want: "/signup/complete?return_to=%2Fsettings%2Faccount"},                                                 // contract-url
		{name: "device", got: portal.Device(), want: "/device"},                                                                                                                              // contract-url
		{name: "device_with_code", got: portal.DeviceWithCode("ABCD-1234"), want: "/device?user_code=ABCD-1234"},                                                                             // contract-url
		{name: "tenant_invite", got: portal.TenantInvite("tok_sample123"), want: "/teams/invites/tok_sample123"},                                                                             // contract-url
		{name: "email_change_cancel_status", got: portal.EmailChangeCancelStatus("cancelled"), want: "/settings/email-change?status=cancelled"},                                              // contract-url
		{name: "notifications", got: portal.Notifications(), want: "/notifications"},                                                                                                         // contract-url
		{name: "account_security_passkeys", got: portal.AccountSecurityPasskeys(), want: "/settings/account#account.security.passkeys"},                                                      // contract-url
		{name: "account_security_password", got: portal.AccountSecurityPassword(), want: "/settings/account#account.security.password"},                                                      // contract-url
		{name: "account_security_sessions", got: portal.AccountSecuritySessions(), want: "/settings/account#account.security.sessions"},                                                      // contract-url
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
