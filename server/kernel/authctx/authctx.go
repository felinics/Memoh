// Package authctx provides strongly-typed Customer, Staff, and Machine authentication contexts.
package authctx

import (
	"context"
	"slices"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Supported principal planes for physical authentication boundary separation.
const (
	// PlaneAnonymous indicates an unauthenticated caller.
	PlaneAnonymous Plane = "anonymous"
	// PlaneCustomer indicates an authenticated customer browser session.
	PlaneCustomer Plane = "customer"
	// PlaneStaff indicates an authenticated platform staff session on the admin plane.
	PlaneStaff Plane = "staff"
	// PlaneMachine indicates a machine credential (PAT, tenant API key, or resource-bound machine credential).
	PlaneMachine Plane = "machine"
)

// Supported credential kinds across Customer, Machine, and Staff planes.
const (
	// CredentialSession identifies a customer browser session cookie.
	CredentialSession CredentialKind = "session"
	// CredentialPAT identifies a personal access token.
	CredentialPAT CredentialKind = "pat"
	// CredentialTenantAPIKey identifies a tenant-scoped API key.
	CredentialTenantAPIKey CredentialKind = "tenant_api_key" // #nosec G101 -- public credential-kind discriminator, not secret material.
	// CredentialMachine identifies a non-human, resource-bound machine credential.
	CredentialMachine CredentialKind = "machine"
	// CredentialStaffSession identifies an admin-plane staff session.
	CredentialStaffSession CredentialKind = "staff_session"
	// CredentialStaffPAT identifies an admin-plane personal access token bound to a human staff user.
	CredentialStaffPAT CredentialKind = "staff_pat"
	// CredentialStaffServiceKey identifies an admin-plane organization-owned machine service key.
	CredentialStaffServiceKey CredentialKind = "staff_service_key" // #nosec G101 -- public credential-kind discriminator, not secret material.
)

// Canonical route permissions, prefixes, and error codes enforced across auth boundaries.
const (
	// Public explicitly marks a non-RPC HTTP route as unauthenticated.
	Public Permission = "public"
	// SelfRead is the account-level read permission granted to customer sessions and scoped PATs.
	SelfRead Permission = "iam:self:read"
	// StaffReadOnly is the baseline read-only staff permission on the isolated admin plane.
	StaffReadOnly Permission = "staff:read"
	// StaffWrite is the write-level staff permission on the isolated admin plane.
	StaffWrite Permission = "staff:write"
	// StaffPermissionPrefix is the canonical permission prefix for staff-plane routes.
	StaffPermissionPrefix = "staff:"

	// CodeUnauthenticated is returned when no valid authentication credential is present.
	CodeUnauthenticated = "auth.unauthenticated"
	// CodeWrongPlane is returned when the authenticated principal plane cannot access the target route.
	CodeWrongPlane = "auth.wrong_plane"
	// CodeTenantRequired is returned when a tenant-scoped route lacks an active tenant context.
	CodeTenantRequired = "auth.tenant_required"
	// CodeMissingRoutePermission is returned when a route lacks explicit authorization metadata.
	CodeMissingRoutePermission = "auth.missing_route_permission"
	// CodeCustomerOnly is returned when a customer browser session is required.
	CodeCustomerOnly = "auth.customer_only"
	// CodeForbidden is returned when the authenticated principal lacks the required permission.
	CodeForbidden = "auth.forbidden"
	// CodeStaffOnly is returned when an operation requires a staff principal.
	CodeStaffOnly = "auth.staff_only"
	// CodeStaffRequired is returned when an admin service operation requires staff authorization.
	CodeStaffRequired = "auth.staff_required"
	// CodeTenantSuspended is returned when a tenant is suspended and the route is not on the lifeline allowlist.
	CodeTenantSuspended = "auth.tenant_suspended"
	// CodeInvalidToken is returned when a presented session, PAT, or API key token is malformed or revoked.
	CodeInvalidToken = "auth.invalid_token" //nolint:gosec // Public error code identifier, not a credential.
	// CodeInvalidTenantHeader is returned when the tenant selection header cannot be parsed or is unauthorized.
	CodeInvalidTenantHeader = "auth.invalid_tenant_header"
	// CodeInvalidInternalToken is returned when an internal service-to-service token fails verification.
	CodeInvalidInternalToken = "auth.invalid_internal_token" //nolint:gosec // Public error code identifier, not a credential.
	// CodeInternalOnly is returned when an internal RPC procedure is invoked outside the internal plane.
	CodeInternalOnly = "auth.internal_only"
	// CodeInteractiveStaffSessionRequired is returned when an operation requires an interactive staff browser session rather than a staff machine credential.
	CodeInteractiveStaffSessionRequired = "auth.interactive_staff_session_required"
	// CodeBreakGlassForbidden is returned when a break-glass emergency staff session attempts a forbidden token-minting or self-escalation operation.
	CodeBreakGlassForbidden = "auth.break_glass_forbidden"

	fieldRequiredPermission = "required_permission"
)

// Plane separates Customer, Staff, and Machine principals physically.
type Plane string

// CredentialKind identifies the credential mechanism that produced an AuthContext.
type CredentialKind string

// Permission is a compile-time typed route capability requirement.
type Permission string

// AuthContext carries verified principal and tenant scope for the lifetime of a request.
type AuthContext struct {
	// Plane identifies the physical authentication plane of the principal.
	Plane Plane
	// CredentialKind identifies the credential mechanism that authenticated the request.
	CredentialKind CredentialKind
	// CredentialID identifies the underlying session, PAT, or API key record when applicable.
	CredentialID string
	// CredentialIssuerID identifies the verified issuer of a tenant key.
	// Resource policies may narrow its scope, never impersonate this user.
	CredentialIssuerID uuid.UUID
	// ActorID is the authenticated principal, including the key itself for tenant keys.
	ActorID uuid.UUID
	// TenantID is the active tenant UUID when scoped to a tenant.
	TenantID uuid.UUID
	// TenantStatus is the lifecycle status of the active tenant (e.g. ACTIVE or PENDING_DELETION).
	TenantStatus string
	// TenantSuspended reports whether the active tenant is under administrative suspension, orthogonal to TenantStatus.
	TenantSuspended bool
	// SessionID is the active session identifier when authenticated via a session.
	SessionID string
	// StaffRole holds the staff operator role on the admin plane.
	StaffRole string
	// IsBreakGlass reports whether the active staff session was established via emergency break-glass credentials.
	IsBreakGlass bool
	// ActOnBehalfOf records an optional caller-declared requester attribution string for delegated staff machine calls.
	ActOnBehalfOf string
	// Permissions holds the granted permissions for the active principal and scope.
	Permissions []Permission
}

type ctxKey struct{}

// WithContext attaches an AuthContext to ctx.
func WithContext(ctx context.Context, ac AuthContext) context.Context {
	return context.WithValue(ctx, ctxKey{}, ac)
}

// FromContext retrieves the AuthContext from ctx, returning false if unauthenticated.
func FromContext(ctx context.Context) (AuthContext, bool) {
	ac, ok := ctx.Value(ctxKey{}).(AuthContext)
	if !ok || ac.Plane == "" || ac.Plane == PlaneAnonymous {
		return AuthContext{Plane: PlaneAnonymous}, false
	}
	return ac, true
}

// IsMachinePlane reports whether p represents a non-interactive machine credential plane.
func IsMachinePlane(p Plane) bool {
	return p == PlaneMachine
}

// IsStaffMachineCredential reports whether k represents a non-interactive staff machine credential (PAT or service key).
func IsStaffMachineCredential(k CredentialKind) bool {
	return k == CredentialStaffPAT || k == CredentialStaffServiceKey
}

// IsUserPrincipal reports whether k identifies a human customer credential whose ActorID is a user UUID
// (an interactive customer session or user-bound PAT), excluding non-human keys and machine credentials.
func (k CredentialKind) IsUserPrincipal() bool {
	return k == CredentialSession || k == CredentialPAT
}

// IsUserPrincipal reports whether ac carries a human customer user UUID in ActorID
// (an interactive customer session or user-bound PAT on the customer/machine plane),
// excluding non-human tenant API keys, resource-bound machine credentials, staff principals, and anonymous callers.
func (ac AuthContext) IsUserPrincipal() bool {
	return ac.IsCustomerActor()
}

// IsCustomerActor reports whether ac represents a human customer identity authenticated via
// either an interactive customer browser session or a user-bound personal access token
// (explicitly excluding non-human tenant API keys, resource-bound machine credentials, staff principals, and anonymous callers).
func (ac AuthContext) IsCustomerActor() bool {
	if ac.ActorID == uuid.Nil() {
		return false
	}
	if ac.Plane == PlaneCustomer {
		return ac.CredentialKind == "" || ac.CredentialKind == CredentialSession
	}
	return ac.Plane == PlaneMachine && ac.CredentialKind == CredentialPAT
}

// RequireCustomerActor enforces an authenticated human customer principal (session or user-bound PAT)
// with a non-nil ActorID, rejecting non-human tenant API keys, staff principals, and anonymous callers.
func RequireCustomerActor(ctx context.Context) (AuthContext, error) {
	ac, ok := FromContext(ctx)
	if !ok {
		return AuthContext{}, apperr.New(apperr.KindUnauthenticated, CodeUnauthenticated, "authentication required")
	}
	if !ac.IsCustomerActor() {
		return AuthContext{}, apperr.New(apperr.KindPermissionDenied, CodeCustomerOnly, "customer actor identity required")
	}
	return ac, nil
}

// RequireTenant enforces a verified Customer or Machine principal bound to a non-nil TenantID.
func RequireTenant(ctx context.Context) (AuthContext, error) {
	ac, ok := FromContext(ctx)
	if !ok {
		return AuthContext{}, apperr.New(apperr.KindUnauthenticated, CodeUnauthenticated, "authentication required")
	}
	if ac.Plane != PlaneCustomer && !IsMachinePlane(ac.Plane) {
		return AuthContext{}, apperr.New(apperr.KindPermissionDenied, CodeWrongPlane, "principal plane not allowed on tenant endpoint")
	}
	if ac.TenantID == uuid.Nil() {
		return AuthContext{}, apperr.New(apperr.KindPermissionDenied, CodeTenantRequired, "active tenant context required")
	}
	return ac, nil
}

// RequireStaff enforces an authenticated PlaneStaff principal with a non-nil ActorID.
func RequireStaff(ctx context.Context) (AuthContext, error) {
	ac, ok := FromContext(ctx)
	if !ok {
		return AuthContext{}, apperr.New(apperr.KindUnauthenticated, CodeUnauthenticated, "authentication required")
	}
	if ac.Plane != PlaneStaff || ac.ActorID == uuid.Nil() {
		return AuthContext{}, apperr.New(apperr.KindPermissionDenied, CodeStaffRequired, "staff principal is required")
	}
	return ac, nil
}

// RequireInteractiveStaffSession enforces an authenticated PlaneStaff principal backed by an interactive
// browser session (CredentialStaffSession) and, when allowBreakGlass is false, rejects break-glass sessions.
func RequireInteractiveStaffSession(ctx context.Context, allowBreakGlass bool) (AuthContext, error) {
	ac, err := RequireStaff(ctx)
	if err != nil {
		return AuthContext{}, err
	}
	if ac.CredentialKind != CredentialStaffSession {
		return AuthContext{}, apperr.New(
			apperr.KindPermissionDenied,
			CodeInteractiveStaffSessionRequired,
			"interactive staff browser session is required",
		)
	}
	if !allowBreakGlass && ac.IsBreakGlass {
		return AuthContext{}, apperr.New(
			apperr.KindPermissionDenied,
			CodeBreakGlassForbidden,
			"break-glass emergency sessions cannot perform this operation",
		)
	}
	return ac, nil
}

// AuthorizeStaff enforces an authenticated PlaneStaff principal and, when required is non-empty,
// uniformly checks that required is a valid staff:* permission present in ac.Permissions.
func AuthorizeStaff(ctx context.Context, required Permission) error {
	ac, ok := FromContext(ctx)
	if !ok {
		return apperr.New(apperr.KindUnauthenticated, CodeUnauthenticated, "authentication required")
	}
	if ac.Plane != PlaneStaff {
		return apperr.New(apperr.KindPermissionDenied, CodeStaffOnly, "staff identity required")
	}
	if required == "" {
		return nil
	}
	if !hasStaffPermissionPrefix(required) || !slices.Contains(ac.Permissions, required) {
		return apperr.New(apperr.KindPermissionDenied, CodeForbidden, "insufficient staff permissions").
			WithField(fieldRequiredPermission, string(required))
	}
	return nil
}

// AuthorizeAccount enforces an authenticated customer-plane principal without requiring a TenantID.
// When allowMachine is false, only interactive PlaneCustomer sessions are permitted.
// When required is non-empty, ac.Permissions must contain required uniformly across all planes.
func AuthorizeAccount(ctx context.Context, allowMachine bool, required Permission) error {
	ac, err := requireCustomerOrMachine(ctx, allowMachine, "principal plane not allowed on customer endpoint")
	if err != nil {
		return err
	}
	if required == "" {
		return nil
	}
	if !slices.Contains(ac.Permissions, required) {
		return apperr.New(apperr.KindPermissionDenied, CodeForbidden, "insufficient permissions").
			WithField(fieldRequiredPermission, string(required))
	}
	return nil
}

// AuthorizeTenant enforces an authenticated customer-plane principal bound to a non-nil TenantID
// and uniformly checks that ac.Permissions contains required (reporting CodeTenantSuspended when
// a suspended tenant lacks the non-lifeline permission).
func AuthorizeTenant(ctx context.Context, allowMachine bool, required Permission) error {
	if required == "" {
		return apperr.New(apperr.KindInternal, CodeMissingRoutePermission, "route registered without explicit permission")
	}
	ac, err := requireCustomerOrMachine(ctx, allowMachine, "principal plane not allowed on tenant endpoint")
	if err != nil {
		return err
	}
	if ac.TenantID == uuid.Nil() {
		return apperr.New(apperr.KindPermissionDenied, CodeTenantRequired, "active tenant context required")
	}
	if !slices.Contains(ac.Permissions, required) {
		if ac.TenantSuspended {
			return apperr.New(apperr.KindPermissionDenied, CodeTenantSuspended, "tenant is suspended").
				WithField(fieldRequiredPermission, string(required))
		}
		return apperr.New(apperr.KindPermissionDenied, CodeForbidden, "insufficient tenant permissions").
			WithField(fieldRequiredPermission, string(required))
	}
	return nil
}

// Authorize enforces single-permission complete mediation with zero magic bypasses:
// staff:* permissions route uniformly through AuthorizeStaff, and all other non-empty
// permissions route through AuthorizeTenant.
func Authorize(ctx context.Context, required Permission) error {
	if required == "" {
		return apperr.New(apperr.KindInternal, CodeMissingRoutePermission, "route registered without explicit permission")
	}
	if strings.HasPrefix(string(required), StaffPermissionPrefix) {
		return AuthorizeStaff(ctx, required)
	}
	return AuthorizeTenant(ctx, true, required)
}

func requireCustomerOrMachine(ctx context.Context, allowMachine bool, wrongPlaneMsg string) (AuthContext, error) {
	ac, ok := FromContext(ctx)
	if !ok {
		return AuthContext{}, apperr.New(apperr.KindUnauthenticated, CodeUnauthenticated, "authentication required")
	}
	if ac.Plane != PlaneCustomer && !IsMachinePlane(ac.Plane) {
		return AuthContext{}, apperr.New(apperr.KindPermissionDenied, CodeWrongPlane, wrongPlaneMsg)
	}
	if !allowMachine && IsMachinePlane(ac.Plane) {
		return AuthContext{}, apperr.New(apperr.KindPermissionDenied, CodeCustomerOnly, "customer session required")
	}
	return ac, nil
}

func hasStaffPermissionPrefix(perm Permission) bool {
	return strings.HasPrefix(string(perm), StaffPermissionPrefix) && len(perm) > len(StaffPermissionPrefix)
}
