package bootstrap

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	errCodeUnauthenticatedCred = "auth.invalid_token" //nolint:gosec // G101: public error code string, not a credential
	codeWrongPlane             = "auth.wrong_plane"
	codeInvalidTenantHeader    = "auth.invalid_tenant_header"
)

var _ httpkit.Authenticator = (*PublicAuthenticator)(nil)

// MachineAuthenticator matches and resolves a domain-owned structured machine bearer token
// on the public plane before falling back to IAM credential resolution.
type MachineAuthenticator interface {
	// Matches reports whether token has the structured format owned by this authenticator.
	Matches(token string) bool
	// Authenticate validates token and returns a PlaneMachine AuthContext with CredentialMachine.
	Authenticate(ctx context.Context, token string) (authctx.AuthContext, error)
}

// PublicAuthOption customizes PublicAuthenticator construction.
type PublicAuthOption func(*PublicAuthenticator)

// PublicAuthenticator routes browser cookies and structured machine bearer credentials before edge scrubbing.
type PublicAuthenticator struct {
	sessionCookieName string
	tenantHeader      string
	singleTenant      bool
	defaultTenantID   func(context.Context) (uuid.UUID, bool, error)
	resolver          iampub.CredentialResolver
	machineAuths      []MachineAuthenticator
	toolAuth          MachineAuthenticator
}

type explicitBearerKey struct{}

// WithDefaultTenantResolver injects the single-tenant default tenant ID lookup used when
// authenticated callers omit X-Memoh-Tenant-ID in single_tenant mode.
func WithDefaultTenantResolver(fn func(context.Context) (uuid.UUID, bool, error)) PublicAuthOption {
	return func(a *PublicAuthenticator) {
		a.defaultTenantID = fn
	}
}

// WithMachineAuthenticator registers a domain-owned machine bearer authenticator evaluated in
// registration order before falling back to IAM machine credential resolution.
func WithMachineAuthenticator(auth MachineAuthenticator) PublicAuthOption {
	return func(a *PublicAuthenticator) {
		if auth != nil {
			a.machineAuths = append(a.machineAuths, auth)
		}
	}
}

// WithToolAuthenticator confines terminal credentials to the tool RPC.
func WithToolAuthenticator(auth MachineAuthenticator) PublicAuthOption {
	return func(a *PublicAuthenticator) { a.toolAuth = auth }
}

// NewPublicAuthenticator constructs an Authenticator restricted to Customer and Machine principals.
func NewPublicAuthenticator(cfg APIConfig, resolver iampub.CredentialResolver, opts ...PublicAuthOption) *PublicAuthenticator {
	tenantHeader := strings.TrimSpace(cfg.Edge.TenantHeader)
	if tenantHeader == "" {
		tenantHeader = httpkit.DefaultTenantHeader
	}
	a := &PublicAuthenticator{
		sessionCookieName: cfg.IAM.SessionCookieName,
		tenantHeader:      tenantHeader,
		singleTenant:      cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
		resolver:          resolver,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a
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
	kind, matched := a.resolveCredentialRoute(r, token, bearer)
	if kind == "" || (matched == nil && a.resolver == nil) {
		return httpkit.AuthResult{}, apperr.New(apperr.KindUnauthenticated, errCodeUnauthenticatedCred, "invalid or expired credential")
	}
	req := iampub.CredentialRequest{
		Token:                      token,
		Kind:                       kind,
		TenantID:                   tenantID,
		TenantSupplied:             supplied,
		AllowPendingDeletionTenant: r.Method == http.MethodPost && r.URL.Path == iamv1connect.TenantServiceRestoreTenantProcedure,
	}
	ac, activity, err := a.resolvePublicCredential(r.Context(), req, matched)
	if err != nil {
		return httpkit.AuthResult{}, err
	}
	result := httpkit.AuthResult{Context: ac}
	if kind == authctx.CredentialSession && activity != nil {
		local := httpkit.RequestMetaFromContext(r.Context()).LocalPlainHTTP
		result.Activity = a.sessionActivity(activity, local, token)
	}
	return result, nil
}

func (a *PublicAuthenticator) resolvePublicCredential(ctx context.Context, req iampub.CredentialRequest, matched MachineAuthenticator) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	if !a.singleTenant || a.defaultTenantID == nil {
		return a.resolveAndFinalize(ctx, req, matched)
	}
	defTenantID, initialized, err := a.defaultTenantID(ctx)
	if err != nil {
		return authctx.AuthContext{}, nil, err
	}
	if req.TenantSupplied && (!initialized || defTenantID == uuid.Nil() || req.TenantID != defTenantID) {
		// Authenticate first so invalid credentials never reveal the default tenant
		// and stale cookies can still fall back to anonymous on public routes.
		req.TenantID, req.TenantSupplied = uuid.Nil(), false
		if _, _, authErr := a.resolveAndFinalize(ctx, req, matched); authErr != nil {
			return authctx.AuthContext{}, nil, authErr
		}
		return authctx.AuthContext{}, nil, apperr.New(apperr.KindPermissionDenied, iampub.CodeTenantForbidden, "tenant scope does not match single-tenant default tenant")
	}
	if initialized && defTenantID != uuid.Nil() {
		req.TenantID, req.TenantSupplied = defTenantID, true
	}
	return a.resolveAndFinalize(ctx, req, matched)
}

func (a *PublicAuthenticator) resolveAndFinalize(ctx context.Context, req iampub.CredentialRequest, matched MachineAuthenticator) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	ac, activity, err := a.resolveCredential(ctx, req, matched)
	if err != nil {
		return authctx.AuthContext{}, nil, err
	}
	ac, err = finalizeResolvedPublicAuth(ac, req.Kind, req.TenantID, req.TenantSupplied)
	return ac, activity, err
}

func (a *PublicAuthenticator) sessionActivity(activity iampub.SessionActivityRecorder, local bool, token string) httpkit.SessionActivityFunc {
	secureName := iampub.SessionCookieName(a.sessionCookieName, false)
	localName := iampub.SessionCookieName(a.sessionCookieName, true)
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

// resolveCredential dispatches either to a matched domain machine authenticator or to IAM.
func (a *PublicAuthenticator) resolveCredential(
	ctx context.Context,
	req iampub.CredentialRequest,
	matched MachineAuthenticator,
) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	if matched != nil {
		ac, err := matched.Authenticate(ctx, req.Token)
		return ac, nil, err
	}
	return a.resolver.ResolveCredential(ctx, req)
}

func (a *PublicAuthenticator) resolveCredentialRoute(r *http.Request, token string, bearer bool) (authctx.CredentialKind, MachineAuthenticator) {
	toolRoute := r.URL.Path == workspacev1connect.ToolServiceRunProcedure
	toolCredential := bearer && a.toolAuth != nil && a.toolAuth.Matches(token)
	if toolRoute || toolCredential {
		if toolRoute && toolCredential && r.Method == http.MethodPost && r.URL.EscapedPath() == r.URL.Path {
			return authctx.CredentialMachine, a.toolAuth
		}
		return "", nil
	}
	if bearer {
		for _, ma := range a.machineAuths {
			if ma.Matches(token) {
				return authctx.CredentialMachine, ma
			}
		}
		return iampub.MachineCredentialKind(token), nil
	}
	if iampub.IsSessionTokenShape(token) {
		return authctx.CredentialSession, nil
	}
	return "", nil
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
	token, bearer := ExplicitBearer(r)
	if bearer {
		return token, true
	}
	local := httpkit.RequestMetaFromContext(r.Context()).LocalPlainHTTP
	cookie, err := r.Cookie(iampub.SessionCookieName(a.sessionCookieName, false))
	if errors.Is(err, http.ErrNoCookie) && local {
		cookie, err = r.Cookie(iampub.SessionCookieName(a.sessionCookieName, true))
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

// ExplicitBearer extracts a single Authorization: Bearer token when present.
// An explicit Bearer header blocks cookie fallback even when empty or malformed.
func ExplicitBearer(r *http.Request) (string, bool) {
	values := r.Header.Values(httpkit.HeaderAuthorization)
	if len(values) > 1 {
		return "", true
	}
	if len(values) == 1 {
		words := strings.Fields(values[0])
		if len(words) != 0 && strings.EqualFold(words[0], httpkit.AuthSchemeBearer) {
			if len(words) == 2 {
				return words[1], true
			}
			return "", true
		}
	}
	return "", false
}

// WithExplicitBearer records bearer header presence in request context before EdgeMiddleware scrubs the raw header.
func WithExplicitBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, present := ExplicitBearer(r); present {
			r = r.WithContext(context.WithValue(r.Context(), explicitBearerKey{}, true))
		}
		next.ServeHTTP(w, r)
	})
}

// RequireValidExplicitBearer prevents explicitly rejected Bearers from becoming anonymous on public Unary and Streaming RPCs.
// Requests with only a stale browser cookie may still use public login and admission routes.
func RequireValidExplicitBearer() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if err := verifyExplicitBearerResolved(ctx); err != nil {
				return err
			}
			return next(ctx, spec, stream)
		}
	}
}

func verifyExplicitBearerResolved(ctx context.Context) error {
	if present, _ := ctx.Value(explicitBearerKey{}).(bool); present {
		if _, ok := authctx.FromContext(ctx); !ok {
			return rpckit.ToConnectError(ctx, apperr.New(apperr.KindUnauthenticated, errCodeUnauthenticatedCred, "invalid or expired credential"))
		}
	}
	return nil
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
	id, err := iampub.ParseTenantUUID(value)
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
