package transport

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	codeWrongPlane          = "auth.wrong_plane"
	codeInvalidTenantHeader = "auth.invalid_tenant_header"
)

var _ httpkit.Authenticator = (*PublicAuthenticator)(nil)

// MachineAuthenticator matches and resolves a domain-owned structured machine bearer token
// on the public plane before falling back to IAM credential resolution.
type MachineAuthenticator interface {
	Matches(token string) bool
	Authenticate(ctx context.Context, token string) (authctx.AuthContext, error)
}

// RouteScopedMachineAuthenticator restricts a MachineAuthenticator to a single HTTP method and exact path.
type RouteScopedMachineAuthenticator interface {
	MachineAuthenticator
	AllowedRoute() (method, path string)
}

// PublicAuthenticatorConfig configures customer and machine credential resolution on the public HTTP plane.
type PublicAuthenticatorConfig struct {
	SessionCookieName            string
	TenantHeader                 string
	SingleTenant                 bool
	DefaultTenantID              func(context.Context) (uuid.UUID, bool, error)
	MachineAuths                 []MachineAuthenticator
	ScopedAuths                  []RouteScopedMachineAuthenticator
	NativeTicketAudiences        []public.NativeTicketAudience
	NativeTicketAudienceResolver func(*http.Request) public.NativeTicketAudience
}

// PublicAuthenticator routes browser cookies and structured machine bearer credentials before edge scrubbing.
type PublicAuthenticator struct {
	sessionCookieName            string
	tenantHeader                 string
	singleTenant                 bool
	defaultTenantID              func(context.Context) (uuid.UUID, bool, error)
	resolver                     public.CredentialResolver
	machineAuths                 []MachineAuthenticator
	scopedAuths                  []RouteScopedMachineAuthenticator
	nativeTicketAudiences        []public.NativeTicketAudience
	nativeTicketAudienceResolver func(*http.Request) public.NativeTicketAudience
}

type credentialRoute struct {
	kind                 authctx.CredentialKind
	matched              MachineAuthenticator
	nativeRootGrant      bool
	nativeTicketAudience public.NativeTicketAudience
}

// NewPublicAuthenticator constructs an Authenticator restricted to Customer and Machine principals.
func NewPublicAuthenticator(cfg PublicAuthenticatorConfig, resolver public.CredentialResolver) *PublicAuthenticator {
	tenantHeader := strings.TrimSpace(cfg.TenantHeader)
	if tenantHeader == "" {
		tenantHeader = httpkit.DefaultTenantHeader
	}
	machineAuths := make([]MachineAuthenticator, 0, len(cfg.MachineAuths))
	for _, ma := range cfg.MachineAuths {
		if ma != nil {
			machineAuths = append(machineAuths, ma)
		}
	}
	scopedAuths := make([]RouteScopedMachineAuthenticator, 0, len(cfg.ScopedAuths))
	for _, sa := range cfg.ScopedAuths {
		if sa != nil {
			scopedAuths = append(scopedAuths, sa)
		}
	}
	var nativeAudiences []public.NativeTicketAudience
	for _, aud := range cfg.NativeTicketAudiences {
		if aud.IsUserBusinessAudience() && !slices.Contains(nativeAudiences, aud) {
			nativeAudiences = append(nativeAudiences, aud)
		}
	}
	if len(nativeAudiences) == 0 && cfg.NativeTicketAudienceResolver == nil {
		nativeAudiences = []public.NativeTicketAudience{public.NativeTicketAudienceAPI}
	}
	return &PublicAuthenticator{
		sessionCookieName:            cfg.SessionCookieName,
		tenantHeader:                 tenantHeader,
		singleTenant:                 cfg.SingleTenant,
		defaultTenantID:              cfg.DefaultTenantID,
		resolver:                     resolver,
		machineAuths:                 machineAuths,
		scopedAuths:                  scopedAuths,
		nativeTicketAudiences:        nativeAudiences,
		nativeTicketAudienceResolver: cfg.NativeTicketAudienceResolver,
	}
}

// Authenticate validates the credential source and format, routes to registered machine authenticators
// or the IAM credential resolver, and attaches an optional deferred session activity callback for browser sessions.
func (a *PublicAuthenticator) Authenticate(r *http.Request) (httpkit.AuthResult, error) {
	tenantID, supplied, tenantErr := requestedTenant(r, a.tenantHeader)
	if tenantErr != nil {
		return httpkit.AuthResult{}, tenantErr
	}
	token, bearer := a.extractCredentialToken(r)
	if !bearer && token == "" {
		return httpkit.AuthResult{Context: authctx.AuthContext{Plane: authctx.PlaneAnonymous}}, nil
	}
	route := a.resolveCredentialRoute(r, token, bearer)
	if route.kind == "" || (route.matched == nil && a.resolver == nil) {
		return httpkit.AuthResult{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
	}
	req := public.CredentialRequest{
		Token:                      token,
		Kind:                       route.kind,
		TenantID:                   tenantID,
		TenantSupplied:             supplied,
		TenantHeaderExplicit:       supplied,
		AllowPendingDeletionTenant: r.Method == http.MethodPost && r.URL.Path == iamv1connect.TenantServiceRestoreTenantProcedure,
		NativeTicketAudience:       route.nativeTicketAudience,
		NativeRootGrant:            route.nativeRootGrant,
	}
	if route.nativeRootGrant {
		req.TenantID, req.TenantSupplied, req.TenantHeaderExplicit = uuid.Nil(), false, false
	}
	ac, activity, err := a.resolvePublicCredential(r.Context(), req, route.matched)
	if err != nil {
		return httpkit.AuthResult{}, err
	}
	result := httpkit.AuthResult{Context: ac}
	if !bearer && route.kind == authctx.CredentialSession && activity != nil {
		local := httpkit.RequestMetaFromContext(r.Context()).LocalPlainHTTP
		result.Activity = a.sessionActivity(activity, local, token)
	}
	return result, nil
}

func (a *PublicAuthenticator) resolvePublicCredential(ctx context.Context, req public.CredentialRequest, matched MachineAuthenticator) (authctx.AuthContext, public.SessionActivityRecorder, error) {
	if req.NativeRootGrant || !a.singleTenant || a.defaultTenantID == nil {
		return a.resolveAndFinalize(ctx, req, matched)
	}
	defTenantID, initialized, err := a.defaultTenantID(ctx)
	if err != nil {
		return authctx.AuthContext{}, nil, err
	}
	if req.TenantSupplied && (!initialized || defTenantID == uuid.Nil() || req.TenantID != defTenantID) {
		// Authenticate first so invalid credentials never reveal the default tenant
		// and stale cookies can still fall back to anonymous on public routes.
		req.TenantID, req.TenantSupplied, req.TenantHeaderExplicit = uuid.Nil(), false, false
		if _, _, authErr := a.resolveAndFinalize(ctx, req, matched); authErr != nil {
			return authctx.AuthContext{}, nil, authErr
		}
		return authctx.AuthContext{}, nil, apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "tenant scope does not match single-tenant default tenant")
	}
	if initialized && defTenantID != uuid.Nil() {
		req.TenantID, req.TenantSupplied = defTenantID, true
	}
	return a.resolveAndFinalize(ctx, req, matched)
}

func (a *PublicAuthenticator) resolveAndFinalize(ctx context.Context, req public.CredentialRequest, matched MachineAuthenticator) (authctx.AuthContext, public.SessionActivityRecorder, error) {
	ac, activity, err := a.resolveCredential(ctx, req, matched)
	if err != nil {
		return authctx.AuthContext{}, nil, err
	}
	ac, err = finalizeResolvedPublicAuth(ac, req.Kind, req.TenantID, req.TenantSupplied)
	return ac, activity, err
}

func (a *PublicAuthenticator) sessionActivity(activity public.SessionActivityRecorder, local bool, token string) httpkit.SessionActivityFunc {
	secureName := public.SessionCookieName(a.sessionCookieName, false)
	localName := public.SessionCookieName(a.sessionCookieName, true)
	return func(ctx context.Context) (httpkit.SessionActivityOutcome, error) {
		res, recErr := activity(ctx)
		if recErr != nil || !res.Renewed {
			return httpkit.SessionActivityOutcome{}, recErr
		}
		return httpkit.SessionActivityOutcome{
			Cookies: refreshedSessionCookies(secureName, localName, local, token, res.ExpiresAt),
			Renewed: true,
		}, nil
	}
}

func (a *PublicAuthenticator) resolveCredential(
	ctx context.Context,
	req public.CredentialRequest,
	matched MachineAuthenticator,
) (authctx.AuthContext, public.SessionActivityRecorder, error) {
	if matched != nil {
		ac, err := matched.Authenticate(ctx, req.Token)
		return ac, nil, err
	}
	return a.resolver.ResolveCredential(ctx, req)
}

func (a *PublicAuthenticator) resolveCredentialRoute(r *http.Request, token string, bearer bool) credentialRoute {
	if route, handled := a.matchScopedRoute(r, token, bearer); handled {
		return route
	}
	if bearer {
		return a.resolveBearerRoute(r, token)
	}
	if public.IsSessionTokenShape(token) {
		return credentialRoute{kind: authctx.CredentialSession}
	}
	return credentialRoute{}
}

func (a *PublicAuthenticator) matchScopedRoute(r *http.Request, token string, bearer bool) (credentialRoute, bool) {
	for _, sa := range a.scopedAuths {
		method, path := sa.AllowedRoute()
		routeMatch := path != "" && r.URL.Path == path
		credMatch := bearer && sa.Matches(token)
		if routeMatch || credMatch {
			if routeMatch && credMatch && r.Method == method && r.URL.EscapedPath() == r.URL.Path {
				return credentialRoute{kind: authctx.CredentialMachine, matched: sa}, true
			}
			return credentialRoute{}, true
		}
	}
	return credentialRoute{}, false
}

func (a *PublicAuthenticator) resolveBearerRoute(r *http.Request, token string) credentialRoute {
	for _, ma := range a.machineAuths {
		if ma.Matches(token) {
			return credentialRoute{kind: authctx.CredentialMachine, matched: ma}
		}
	}
	if public.IsNativeRootGrantToken(token) {
		if r.Method == http.MethodPost && r.URL.EscapedPath() == r.URL.Path && isNativeSessionManageProcedure(r.URL.Path) {
			return credentialRoute{kind: authctx.CredentialMachine, nativeRootGrant: true}
		}
		return credentialRoute{}
	}
	if aud, _, ok := public.NativeTicketAudienceFromToken(token); ok {
		if aud.IsUserBusinessAudience() && a.allowsNativeTicketAudience(r, aud) {
			return credentialRoute{kind: authctx.CredentialSession, nativeTicketAudience: aud}
		}
		return credentialRoute{}
	}
	return credentialRoute{kind: public.MachineCredentialKind(token)}
}

func (a *PublicAuthenticator) allowsNativeTicketAudience(r *http.Request, aud public.NativeTicketAudience) bool {
	if !aud.IsUserBusinessAudience() {
		return false
	}
	if a.nativeTicketAudienceResolver != nil {
		expected := a.nativeTicketAudienceResolver(r)
		return expected.IsUserBusinessAudience() && expected == aud
	}
	return slices.Contains(a.nativeTicketAudiences, aud)
}

func isNativeSessionManageProcedure(path string) bool {
	switch path {
	case iamv1connect.NativeSessionServiceIssueNativeTicketProcedure,
		iamv1connect.NativeSessionServiceClaimWorkspaceEnrollmentReuseProcedure,
		iamv1connect.NativeSessionServiceCompleteWorkspaceEnrollmentProcedure,
		iamv1connect.NativeSessionServiceSwitchNativeTeamProcedure,
		iamv1connect.NativeSessionServiceRevokeNativeSessionProcedure:
		return true
	default:
		return false
	}
}

func refreshedSessionCookies(secureName, localName string, local bool, token string, expires time.Time) []*http.Cookie {
	activeName := secureName
	if local && localName != "" {
		activeName = localName
	}
	cookie := newRefreshedSessionCookie(activeName, local, token, expires)
	cookies := []*http.Cookie{cookie}
	if local && secureName != cookie.Name {
		cookies = append(cookies, newRefreshedSessionCookie(secureName, false, "", time.Time{}))
	}
	return cookies
}

func newRefreshedSessionCookie(name string, local bool, token string, expires time.Time) *http.Cookie {
	cookie := &http.Cookie{ //nolint:gosec // G124: Secure is disabled only on the separately named loopback HTTP cookie.
		Name:     name,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   !local,
		Expires:  expires.UTC(),
	}
	if token == "" {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0).UTC()
	}
	return cookie
}

func (a *PublicAuthenticator) extractCredentialToken(r *http.Request) (string, bool) {
	token, bearer := httpkit.ExplicitBearer(r)
	if bearer {
		return token, true
	}
	local := httpkit.RequestMetaFromContext(r.Context()).LocalPlainHTTP
	cookie, err := r.Cookie(public.SessionCookieName(a.sessionCookieName, false))
	if errors.Is(err, http.ErrNoCookie) && local {
		cookie, err = r.Cookie(public.SessionCookieName(a.sessionCookieName, true))
	}
	if err == nil {
		return cookie.Value, false
	}
	return "", false
}

func finalizeResolvedPublicAuth(
	ac authctx.AuthContext,
	kind authctx.CredentialKind,
	tenantID uuid.UUID,
	supplied bool,
) (authctx.AuthContext, error) {
	expected := authctx.PlaneMachine
	if kind == authctx.CredentialSession {
		expected = authctx.PlaneCustomer
	}
	if ac.Plane != expected || ac.CredentialKind != kind || ac.ActorID == uuid.Nil() {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, codeWrongPlane, "credential principal rejected on public plane")
	}
	tenantCleared := false
	if (supplied && ac.TenantID != tenantID) || (!supplied && ac.IsUserPrincipal()) {
		if ac.TenantID != uuid.Nil() {
			tenantCleared = true
		}
		ac.TenantID = uuid.Nil()
	}
	if tenantCleared {
		ac.Permissions = slices.DeleteFunc(slices.Clone(ac.Permissions), func(p authctx.Permission) bool {
			return p != authctx.SelfRead
		})
	}
	return ac, nil
}

func requestedTenant(r *http.Request, headerName string) (uuid.UUID, bool, error) {
	header := strings.TrimSpace(headerName)
	if header == "" {
		header = httpkit.DefaultTenantHeader
	}
	field := strings.ReplaceAll(strings.ToLower(header), "-", "_")
	values := r.Header.Values(header)
	if len(values) == 0 {
		return uuid.Nil(), false, nil
	}
	if len(values) > 1 {
		return uuid.Nil(), false, apperr.FieldError(
			codeInvalidTenantHeader,
			"malformed "+header+" header",
			field,
			apperr.ViolationDuplicate,
			"header must not be repeated",
		)
	}
	value := strings.TrimSpace(values[0])
	if value == "" {
		return uuid.Nil(), false, apperr.FieldError(
			codeInvalidTenantHeader,
			"malformed "+header+" header",
			field,
			apperr.ViolationRequired,
			"header must not be empty",
		)
	}
	id, err := public.ParseTenantUUID(value)
	if err != nil {
		return uuid.Nil(), false, apperr.FieldError(
			codeInvalidTenantHeader,
			"malformed "+header+" header",
			field,
			apperr.ViolationInvalidFormat,
			"header must be a valid tenant ID",
		)
	}
	return id, true, nil
}
