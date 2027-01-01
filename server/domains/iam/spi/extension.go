package spi

import "strings"

// Extension aggregates optional service-provider extensions injected into the IAM module
// by a composition root or external host.
type Extension struct {
	// TenantAdmissionMiddlewares supplies same-transaction read-only admission guards for tenant lifecycle mutations.
	TenantAdmissionMiddlewares TenantAdmissionMiddlewares
	// MemberRemovalHooks registers same-transaction cleanup hooks invoked in order inside
	// RemoveMemberTx while holding the tenant row lock.
	MemberRemovalHooks []MemberRemovalHook
	// MemberAccessRevocationHooks run on removal and loss of workspace management access.
	MemberAccessRevocationHooks []MemberAccessRevocationHook
	// NativeSessionRevocationHooks registers same-transaction callbacks invoked in order when IAM
	// revokes one or more native sessions so peer domains can revoke exact native link bindings in
	// the same transaction and return post-commit WSS close/revocation notifications.
	NativeSessionRevocationHooks []NativeSessionRevocationHook
	// NativeLinkCredentialChecker is required to issue LINK tickets, but not API or CONNECTOR tickets.
	NativeLinkCredentialChecker NativeLinkCredentialChecker
	// PortalEnrollment coordinates workspace registration in the native session transaction.
	PortalEnrollment PortalEnrollmentCoordinator
	// IdentityProviders registers additional or custom external OAuth/OIDC identity providers.
	IdentityProviders []IdentityProvider
	// PermissionContributors contributes additional tenant, account, role, and lifeline RBAC rules.
	PermissionContributors []PermissionContributor
	// Mailer optionally supplies an outbound transactional email adapter for OTP, email-change,
	// security alerts, and tenant invitations.
	Mailer OutboundMailer
	// SignupAdmission optionally supplies dynamic signup admission overrides, waitlist admission,
	// signup invitation redemption, admission tickets, and erasure cleanup inside customer transactions.
	SignupAdmission SignupAdmissionProvider
	// RestrictedSignupRedirectPath optionally overrides the frontend relative redirect path used when
	// OAuth sign-in is gated by restricted admission; empty falls back to IAM's configured LoginPath.
	RestrictedSignupRedirectPath string
}

func (out *Extension) appendHooks(ext Extension) {
	for _, h := range ext.MemberRemovalHooks {
		if h != nil {
			out.MemberRemovalHooks = append(out.MemberRemovalHooks, h)
		}
	}
	for _, h := range ext.MemberAccessRevocationHooks {
		if h != nil {
			out.MemberAccessRevocationHooks = append(out.MemberAccessRevocationHooks, h)
		}
	}
	for _, h := range ext.NativeSessionRevocationHooks {
		if h != nil {
			out.NativeSessionRevocationHooks = append(out.NativeSessionRevocationHooks, h)
		}
	}
}

// MergeExtensions combines multiple IAM extensions in order.
// Middleware lists, member removal and revocation hooks, identity providers, and
// permission contributors are concatenated (skipping nil entries), while the last non-nil Mailer,
// SignupAdmission, and non-empty RestrictedSignupRedirectPath win.
func MergeExtensions(exts ...Extension) Extension {
	var out Extension
	for _, ext := range exts {
		out.TenantAdmissionMiddlewares = MergeTenantAdmissionMiddlewares(out.TenantAdmissionMiddlewares, ext.TenantAdmissionMiddlewares)
		out.appendHooks(ext)
		if ext.PortalEnrollment != nil {
			out.PortalEnrollment = ext.PortalEnrollment
		}
		if ext.NativeLinkCredentialChecker != nil {
			out.NativeLinkCredentialChecker = ext.NativeLinkCredentialChecker
		}
		for _, p := range ext.IdentityProviders {
			if p != nil {
				out.IdentityProviders = append(out.IdentityProviders, p)
			}
		}
		for _, c := range ext.PermissionContributors {
			if c != nil {
				out.PermissionContributors = append(out.PermissionContributors, c)
			}
		}
		if ext.Mailer != nil {
			out.Mailer = ext.Mailer
		}
		if ext.SignupAdmission != nil {
			out.SignupAdmission = ext.SignupAdmission
		}
		if path := strings.TrimSpace(ext.RestrictedSignupRedirectPath); path != "" {
			out.RestrictedSignupRedirectPath = path
		}
	}
	return out
}
