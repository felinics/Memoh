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

// PublicAuthOption customizes PublicAuthenticator construction.
type PublicAuthOption func(*PublicAuthenticator)

// PublicAuthenticator routes browser cookies and structured machine bearer credentials before edge scrubbing.
type PublicAuthenticator struct {
	sessionCookieName string
	tenantHeader      string
	singleTenant      bool
	defaultTenantID   func(context.Context) (uuid.UUID, bool, error)
	resolver          iampub.CredentialResolver
}

type explicitBearerKey struct{}

// WithDefaultTenantResolver injects the single-tenant default tenant ID lookup used when
// authenticated callers omit X-Memoh-Tenant-ID in single_tenant mode.
func WithDefaultTenantResolver(fn func(context.Context) (uuid.UUID, bool, error)) PublicAuthOption {
	return func(a *PublicAuthenticator) {
		a.defaultTenantID = fn
	}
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

// Authenticate validates the credential source and format, delegates to the IAM credential resolver,
// and attaches an optional deferred session activity callback for browser sessions.
func (a *PublicAuthenticator) Authenticate(r *http.Request) (httpkit.AuthResult, error) {
	tenantID, supplied, tenantErr := requestedTenant(r, a.tenantHeader)
	if tenantErr != nil {
		return httpkit.AuthResult{}, tenantErr
	}
	token, bearer := a.extractCredentialToken(r)
	if !bearer && token == "" {
		return httpkit.AuthResult{Context: authctx.AuthContext{Plane: authctx.PlaneAnonymous}}, nil
	}
	kind := resolveCredentialKind(token, bearer)
	if kind == "" || a.resolver == nil {
		return httpkit.AuthResult{}, apperr.New(apperr.KindUnauthenticated, errCodeUnauthenticatedCred, "invalid or expired credential")
	}
	if a.singleTenant && a.defaultTenantID != nil {
		return a.authenticateSingleTenant(r, token, kind, tenantID, supplied)
	}
	return a.resolveAndFinalize(r, token, kind, tenantID, supplied)
}

func (a *PublicAuthenticator) authenticateSingleTenant(
	r *http.Request,
	token string,
	kind authctx.CredentialKind,
	tenantID uuid.UUID,
	supplied bool,
) (httpkit.AuthResult, error) {
	defTenantID, initialized, err := a.defaultTenantID(r.Context())
	if err != nil {
		return httpkit.AuthResult{}, err
	}
	if supplied {
		if !initialized || defTenantID == uuid.Nil() || tenantID != defTenantID {
			// Authenticate the credential first so invalid/stale tokens never leak default tenant existence
			// and stale browser cookies still fall back cleanly on PUBLIC routes. Discard any activity callback
			// because the mismatched tenant scope is denied.
			if _, authErr := a.resolveAndFinalize(r, token, kind, uuid.Nil(), false); authErr != nil {
				return httpkit.AuthResult{}, authErr
			}
			return httpkit.AuthResult{}, apperr.New(apperr.KindPermissionDenied, iampub.CodeTenantForbidden, "tenant scope does not match single-tenant default tenant")
		}
		return a.resolveAndFinalize(r, token, kind, defTenantID, true)
	}
	if initialized && defTenantID != uuid.Nil() {
		return a.resolveAndFinalize(r, token, kind, defTenantID, true)
	}
	return a.resolveAndFinalize(r, token, kind, uuid.Nil(), false)
}

func (a *PublicAuthenticator) resolveAndFinalize(
	r *http.Request,
	token string,
	kind authctx.CredentialKind,
	tenantID uuid.UUID,
	supplied bool,
) (httpkit.AuthResult, error) {
	req := iampub.CredentialRequest{
		Token:          token,
		Kind:           kind,
		TenantID:       tenantID,
		TenantSupplied: supplied,
		RestoreTenant:  r.Method == http.MethodPost && r.URL.Path == iamv1connect.TenantServiceRestoreTenantProcedure,
	}
	ac, activity, err := a.resolver.ResolveCredential(r.Context(), req)
	if err != nil {
		return httpkit.AuthResult{}, err
	}
	ac, err = finalizeResolvedPublicAuth(ac, kind, tenantID, supplied)
	if err != nil {
		return httpkit.AuthResult{}, err
	}
	if activity == nil || kind != authctx.CredentialSession {
		return httpkit.AuthResult{Context: ac}, nil
	}
	local := httpkit.RequestMetaFromContext(r.Context()).LocalPlainHTTP
	secureName := iampub.SessionCookieName(a.sessionCookieName, false)
	localName := iampub.SessionCookieName(a.sessionCookieName, true)
	actFn := httpkit.SessionActivityFunc(func(ctx context.Context) (httpkit.SessionActivityOutcome, error) {
		res, recErr := activity(ctx)
		if recErr != nil || !res.Renewed {
			return httpkit.SessionActivityOutcome{}, recErr
		}
		return httpkit.SessionActivityOutcome{
			Cookies: refreshedSessionCookies(secureName, localName, local, token, res.ExpiresAt),
			Renewed: true,
		}, nil
	})
	return httpkit.AuthResult{Context: ac, Activity: actFn}, nil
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
	cookie := &http.Cookie{ // #nosec G124 -- Secure is disabled only on the separately named loopback HTTP cookie.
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

func resolveCredentialKind(token string, bearer bool) authctx.CredentialKind {
	if bearer {
		return iampub.MachineCredentialKind(token)
	}
	if iampub.IsSessionTokenShape(token) {
		return authctx.CredentialSession
	}
	return ""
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
	if (supplied && ac.TenantID != tenantID) || (!supplied && kind != authctx.CredentialTenantAPIKey) {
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

func isPublicMFAChallengeProcedure(path string) bool {
	switch path {
	case iamv1connect.AuthServiceVerifyMFAChallengeProcedure,
		iamv1connect.AuthServiceBeginPasskeyMFAChallengeProcedure,
		iamv1connect.AuthServiceFinishPasskeyMFAChallengeProcedure:
		return true
	default:
		return false
	}
}

func isPublicSignupCeremonyProcedure(path string) bool {
	switch path {
	case iamv1connect.AuthServiceGetPendingSignupProcedure,
		iamv1connect.AuthServiceCompleteSignupProcedure,
		iamv1connect.AuthServiceCancelPendingSignupProcedure:
		return true
	default:
		return false
	}
}

func isPublicOneTapCeremonyProcedure(path string) bool {
	switch path {
	case iamv1connect.AuthServiceBeginGoogleOneTapProcedure,
		iamv1connect.AuthServiceCompleteGoogleOneTapProcedure:
		return true
	default:
		return false
	}
}

func ceremonyCookieNamesForPath(path string) []string {
	switch {
	case isPublicMFAChallengeProcedure(path):
		return []string{iampub.HostMFATicketCookieName, iampub.LocalMFATicketCookieName}
	case isPublicSignupCeremonyProcedure(path):
		return []string{iampub.HostSignupTicketCookieName, iampub.LocalSignupTicketCookieName}
	case isPublicOneTapCeremonyProcedure(path):
		return []string{iampub.HostOneTapNonceCookieName, iampub.LocalOneTapNonceCookieName}
	default:
		return nil
	}
}

func extractCeremonyCookies(r *http.Request, names []string) map[string]string {
	values := make(map[string]string, len(names))
	for _, name := range names {
		if cookies := r.CookiesNamed(name); len(cookies) == 1 {
			values[name] = cookies[0].Value
		}
	}
	return values
}

// withAuthCeremonyCookies captures short-lived HttpOnly MFA and pre-signup confirmation ticket cookies
// before EdgeMiddleware scrubs raw Cookie headers on public ceremony ConnectRPC procedures.
func withAuthCeremonyCookies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		names := ceremonyCookieNamesForPath(r.URL.Path)
		if r.Method == http.MethodPost && len(names) > 0 && r.Header.Get(httpkit.HeaderCookie) != "" {
			if values := extractCeremonyCookies(r, names); len(values) > 0 {
				r = r.WithContext(httpkit.WithCeremonyCookies(r.Context(), values))
			}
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
