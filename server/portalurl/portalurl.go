// Package portalurl provides canonical OSS Customer Portal relative URL paths,
// query parameter names, return-path sanitization, and typed builders emitted by backend services.
package portalurl

import (
	"net/url"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/weburl"
)

// Canonical OSS Customer Portal paths and query parameter names used by backend callers.
const (
	// PathLogin is the canonical customer sign-in path.
	PathLogin = "/login"
	// PathLoginMagic is the canonical email magic link sign-in callback path.
	PathLoginMagic = "/login/magic"
	// PathLoginMFA is the canonical multi-factor authentication challenge path.
	PathLoginMFA = "/login/mfa"
	// PathSignupComplete is the canonical pre-signup confirmation path.
	PathSignupComplete = "/signup/complete"
	// PathDevice is the canonical CLI device authorization verification path.
	PathDevice = "/device"
	// PathTenantInvitePrefix is the canonical path prefix for tenant invitation acceptance links.
	PathTenantInvitePrefix = "/teams/invites/"
	// PathSettingsAccount is the canonical customer account settings path.
	PathSettingsAccount = "/settings/account"
	// PathEmailChange is the canonical email-change cancellation status path.
	PathEmailChange = "/settings/email-change"
	// PathNotifications is the canonical standalone notifications inbox path.
	PathNotifications = "/notifications"

	// AnchorAccountSecurityPasskeys is the account settings fragment anchor targeting passkey management.
	AnchorAccountSecurityPasskeys = "account.security.passkeys"
	// AnchorAccountSecurityPassword is the account settings fragment anchor targeting password management.
	AnchorAccountSecurityPassword = "account.security.password"
	// AnchorAccountSecuritySessions is the account settings fragment anchor targeting active session management.
	AnchorAccountSecuritySessions = "account.security.sessions"

	// ParamReturnTo is the query parameter name carrying a sanitized relative return target.
	ParamReturnTo = weburl.ParamReturnTo
	// ParamOutcome is the query parameter name carrying a restricted authentication outcome code.
	ParamOutcome = "outcome"
	// ParamError is the query parameter name carrying a structured authentication error code.
	ParamError = "error"
	// ParamMethods is the query parameter name carrying comma-separated MFA method identifiers.
	ParamMethods = "methods"
	// ParamUserCode is the query parameter name carrying an RFC 8628 user verification code.
	ParamUserCode = "user_code"
	// ParamStatus is the query parameter name carrying an email-change cancellation outcome status.
	ParamStatus = "status"

	pathLogout     = "/logout"
	pathAuthPrefix = "/auth"
)

func blockedReturnPrefixes(extra []string) []string {
	prefixes := make([]string, 0, 4+len(extra))
	prefixes = append(prefixes, PathLogin, pathLogout, PathSignupComplete, pathAuthPrefix)
	return append(prefixes, extra...)
}

// SanitizeReturnTo validates raw as a safe same-origin relative path for Customer Portal redirects.
// It delegates structural validation to weburl.SanitizeRelativePath and additionally rejects portal
// authentication loop prefixes (/login, /logout, /signup/complete, /auth) plus any extraBlockedPrefixes.
func SanitizeReturnTo(raw string, extraBlockedPrefixes ...string) string {
	return weburl.SanitizeRelativePath(raw, blockedReturnPrefixes(extraBlockedPrefixes)...)
}

// AppendReturnTo attaches a sanitized non-root return_to query parameter onto rawPath while rejecting
// Customer Portal authentication loop prefixes and any extraBlockedPrefixes.
func AppendReturnTo(rawPath, returnTo string, extraBlockedPrefixes ...string) string {
	return weburl.AppendReturnTo(rawPath, returnTo, blockedReturnPrefixes(extraBlockedPrefixes)...)
}

// WithReturnTo attaches a sanitized non-root return_to query parameter option while rejecting
// Customer Portal authentication loop prefixes and any extraBlockedPrefixes.
func WithReturnTo(raw string, extraBlockedPrefixes ...string) weburl.Option {
	return weburl.WithReturnTo(raw, blockedReturnPrefixes(extraBlockedPrefixes)...)
}

// Login returns the canonical login route, optionally attaching a sanitized non-root return_to target.
func Login(returnTo string) string {
	return weburl.BuildPath(PathLogin, weburl.CollectOptions(WithReturnTo(returnTo)))
}

// LoginMagic returns the canonical email magic link sign-in route.
func LoginMagic() string {
	return PathLoginMagic
}

// LoginWithOutcome returns the canonical login route carrying an outcome query parameter
// and an optional sanitized non-root return_to target.
func LoginWithOutcome(outcome, returnTo string) string {
	return weburl.BuildPath(PathLogin, weburl.CollectOptions(
		weburl.WithParam(ParamOutcome, outcome),
		WithReturnTo(returnTo),
	))
}

// LoginWithError returns the canonical login route carrying an error code query parameter
// and an optional sanitized non-root return_to target.
func LoginWithError(errCode, returnTo string) string {
	return weburl.BuildPath(PathLogin, weburl.CollectOptions(
		weburl.WithParam(ParamError, errCode),
		WithReturnTo(returnTo),
	))
}

// LoginMFA returns the canonical MFA challenge route carrying comma-separated methods
// and an optional sanitized non-root return_to target.
func LoginMFA(methods []string, returnTo string) string {
	return weburl.BuildPath(PathLoginMFA, weburl.CollectOptions(
		weburl.WithParam(ParamMethods, weburl.JoinUniqueNonEmpty(methods, ",")),
		WithReturnTo(returnTo),
	))
}

// SignupComplete returns the canonical pre-signup confirmation route, optionally carrying
// a sanitized non-root return_to target.
func SignupComplete(returnTo string) string {
	return weburl.BuildPath(PathSignupComplete, weburl.CollectOptions(WithReturnTo(returnTo)))
}

// Device returns the canonical CLI device verification route.
func Device() string {
	return PathDevice
}

// DeviceWithCode returns the canonical CLI device verification route pre-filled with user_code when non-empty.
func DeviceWithCode(userCode string) string {
	return weburl.BuildPath(PathDevice, weburl.CollectOptions(weburl.WithParam(ParamUserCode, userCode)))
}

// TenantInvite returns the canonical tenant invitation route with token path-escaped.
func TenantInvite(token string) string {
	return weburl.BuildPath(PathTenantInvitePrefix+url.PathEscape(strings.TrimSpace(token)), nil)
}

// EmailChangeCancelStatus returns the canonical email-change cancellation status route.
func EmailChangeCancelStatus(status string) string {
	return weburl.BuildPath(PathEmailChange, weburl.CollectOptions(weburl.WithParam(ParamStatus, status)))
}

// Notifications returns the canonical standalone notifications inbox route.
func Notifications() string {
	return PathNotifications
}

// AccountSecurityPasskeys returns the canonical account settings route anchored to passkey management.
func AccountSecurityPasskeys() string {
	return PathSettingsAccount + "#" + AnchorAccountSecurityPasskeys
}

// AccountSecurityPassword returns the canonical account settings route anchored to password management.
func AccountSecurityPassword() string {
	return PathSettingsAccount + "#" + AnchorAccountSecurityPassword
}

// AccountSecuritySessions returns the canonical account settings route anchored to active session management.
func AccountSecuritySessions() string {
	return PathSettingsAccount + "#" + AnchorAccountSecuritySessions
}
