package spi

// Extension aggregates optional service-provider hooks injected into the IAM module
// by a composition root or external edition.
type Extension struct {
	// TenantMiddlewares supplies same-transaction read-only admission guards for tenant lifecycle mutations.
	TenantMiddlewares TenantAdmissionMiddlewares
	// IdentityProviders registers additional or custom external OAuth/OIDC identity providers.
	IdentityProviders []IdentityProvider
	// PermissionContributors contributes additional tenant, account, role, and lifeline RBAC rules.
	PermissionContributors []PermissionContributor
	// Mailer optionally supplies an outbound transactional email adapter for OTP, email-change,
	// security alerts, and tenant invitations.
	Mailer OutboundMailer
	// SignupAdmission optionally supplies dynamic signup admission overrides, waitlist admission,
	// and signup invitation code redemption inside customer signup and erasure transactions.
	SignupAdmission SignupAdmissionHook
	// AdmissionTicketIssuer optionally issues short-lived opaque admission tickets outside
	// PostgreSQL transactions when restricted signup pauses a verified email identity.
	AdmissionTicketIssuer AdmissionTicketIssuer
}

// MergeExtensions combines multiple IAM extensions in order.
// Middleware lists, identity providers, and permission contributors are concatenated (skipping nil entries),
// while the last non-nil Mailer, SignupAdmission, and AdmissionTicketIssuer win.
func MergeExtensions(exts ...Extension) Extension {
	var out Extension
	for _, ext := range exts {
		out.TenantMiddlewares = MergeTenantAdmissionMiddlewares(out.TenantMiddlewares, ext.TenantMiddlewares)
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
		if ext.AdmissionTicketIssuer != nil {
			out.AdmissionTicketIssuer = ext.AdmissionTicketIssuer
		}
	}
	return out
}
