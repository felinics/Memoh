package bootstrap

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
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
	codeInvalidTeamHeader      = "auth.invalid_team_header"
)

// PublicAuthOption customizes PublicAuthenticator construction.
type PublicAuthOption func(*PublicAuthenticator)

type defaultTeamIDProvider interface {
	DefaultTeamID(ctx context.Context) (uuid.UUID, bool, error)
}

// PublicAuthenticator routes browser cookies and structured machine bearer credentials before edge scrubbing.
type PublicAuthenticator struct {
	sessionCookieName string
	teamHeader        string
	singleTenant      bool
	defaultTeamID     func(context.Context) (uuid.UUID, bool, error)
	resolver          iampub.CredentialResolver
}

type explicitBearerKey struct{}

// WithDefaultTeamResolver injects the single-tenant default team ID lookup used when
// authenticated callers omit X-Memoh-Team-ID in single_tenant mode.
func WithDefaultTeamResolver(fn func(context.Context) (uuid.UUID, bool, error)) PublicAuthOption {
	return func(a *PublicAuthenticator) {
		a.defaultTeamID = fn
	}
}

// NewPublicAuthenticator constructs an Authenticator restricted to Customer and Machine principals.
func NewPublicAuthenticator(cfg APIConfig, resolver iampub.CredentialResolver, opts ...PublicAuthOption) *PublicAuthenticator {
	teamHeader := strings.TrimSpace(cfg.Edge.TeamHeader)
	if teamHeader == "" {
		teamHeader = httpkit.DefaultTeamHeader
	}
	a := &PublicAuthenticator{
		sessionCookieName: cfg.IAM.SessionCookieName,
		teamHeader:        teamHeader,
		singleTenant:      cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
		resolver:          resolver,
	}
	if provider, ok := resolver.(defaultTeamIDProvider); ok && provider != nil {
		a.defaultTeamID = provider.DefaultTeamID
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a
}

// Authenticate validates the credential source and format before delegating to the IAM credential resolver.
func (a *PublicAuthenticator) Authenticate(r *http.Request) (authctx.AuthContext, error) {
	teamID, supplied, teamErr := requestedTeam(r, a.teamHeader)
	if teamErr != nil {
		return authctx.AuthContext{}, teamErr
	}
	token, bearer := a.extractCredentialToken(r)
	if !bearer && token == "" {
		return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
	}
	kind := resolveCredentialKind(token, bearer)
	if kind == "" || a.resolver == nil {
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, errCodeUnauthenticatedCred, "invalid or expired credential")
	}
	if a.singleTenant && a.defaultTeamID != nil {
		return a.authenticateSingleTenant(r, token, kind, teamID, supplied)
	}
	return a.resolveAndFinalize(r, token, kind, teamID, supplied)
}

func (a *PublicAuthenticator) authenticateSingleTenant(
	r *http.Request,
	token string,
	kind authctx.CredentialKind,
	teamID uuid.UUID,
	supplied bool,
) (authctx.AuthContext, error) {
	defTeamID, initialized, err := a.defaultTeamID(r.Context())
	if err != nil {
		return authctx.AuthContext{}, err
	}
	if supplied {
		if !initialized || defTeamID == uuid.Nil() || teamID != defTeamID {
			// Authenticate the credential first so invalid/stale tokens never leak default team existence
			// and stale browser cookies still fall back cleanly on PUBLIC routes.
			if _, authErr := a.resolveAndFinalize(r, token, kind, uuid.Nil(), false); authErr != nil {
				return authctx.AuthContext{}, authErr
			}
			return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, iampub.CodeTeamForbidden, "team scope does not match single-tenant default team")
		}
		return a.resolveAndFinalize(r, token, kind, defTeamID, true)
	}
	if initialized && defTeamID != uuid.Nil() {
		return a.resolveAndFinalize(r, token, kind, defTeamID, true)
	}
	return a.resolveAndFinalize(r, token, kind, uuid.Nil(), false)
}

func (a *PublicAuthenticator) resolveAndFinalize(
	r *http.Request,
	token string,
	kind authctx.CredentialKind,
	teamID uuid.UUID,
	supplied bool,
) (authctx.AuthContext, error) {
	ac, err := a.resolver.ResolveCredential(r.Context(), iampub.CredentialRequest{
		Token:        token,
		Kind:         kind,
		TeamID:       teamID,
		TeamSupplied: supplied,
		RestoreTeam:  r.Method == http.MethodPost && r.URL.Path == iamv1connect.TeamServiceRestoreTeamProcedure,
	})
	if err != nil {
		return authctx.AuthContext{}, err
	}
	return finalizeResolvedPublicAuth(ac, kind, teamID, supplied)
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
	teamID uuid.UUID,
	supplied bool,
) (authctx.AuthContext, error) {
	expected := authctx.PlaneMachine
	if kind == authctx.CredentialSession {
		expected = authctx.PlaneCustomer
	}
	if ac.Plane != expected || ac.CredentialKind != kind || ac.ActorID == uuid.Nil() {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, codeWrongPlane, "credential principal rejected on public plane")
	}
	teamCleared := false
	if (supplied && ac.TeamID != teamID) || (!supplied && kind != authctx.CredentialTeamAPIKey) {
		if ac.TeamID != uuid.Nil() {
			teamCleared = true
		}
		ac.TeamID = uuid.Nil()
	}
	if teamCleared {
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

func ceremonyCookieNamesForPath(path string) []string {
	switch {
	case isPublicMFAChallengeProcedure(path):
		return []string{iampub.HostMFATicketCookieName, iampub.LocalMFATicketCookieName}
	case isPublicSignupCeremonyProcedure(path):
		return []string{iampub.HostSignupTicketCookieName, iampub.LocalSignupTicketCookieName}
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

func requestedTeam(r *http.Request, headerName string) (uuid.UUID, bool, error) {
	header := strings.TrimSpace(headerName)
	if header == "" {
		header = httpkit.DefaultTeamHeader
	}
	field := strings.ReplaceAll(strings.ToLower(header), "-", "_")
	values := r.Header.Values(header)
	if len(values) == 0 {
		return uuid.Nil(), false, nil
	}
	if len(values) > 1 {
		return uuid.Nil(), false, apperr.FieldError(
			codeInvalidTeamHeader,
			"malformed "+header+" header",
			field,
			apperr.ViolationDuplicate,
			"header must not be repeated",
		)
	}
	value := strings.TrimSpace(values[0])
	if value == "" {
		return uuid.Nil(), false, apperr.FieldError(
			codeInvalidTeamHeader,
			"malformed "+header+" header",
			field,
			apperr.ViolationRequired,
			"header must not be empty",
		)
	}
	if id, err := iampub.ParseTeamID(value); err == nil && !id.IsZero() {
		return id.UUID(), true, nil
	}
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil() {
		return uuid.Nil(), false, apperr.FieldError(
			codeInvalidTeamHeader,
			"malformed "+header+" header",
			field,
			apperr.ViolationInvalidFormat,
			"header must be a valid team ID",
		)
	}
	return id, true, nil
}
