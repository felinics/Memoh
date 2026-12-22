package transport

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/weburl"
	portalurl "github.com/felinics/memoh/v2/server/kernel/weburl/portal"
)

const (
	// CustomerOAuthPath is the mount and cookie path for customer federation.
	CustomerOAuthPath = "/auth/v1/oauth"

	maxFormPostBodyBytes       = 32 << 10
	oauthStartPathSuffix       = "/{provider}/start"
	oauthCallbackPathSuffix    = "/callback"
	oauthPathParamProvider     = "provider"
	oauthQueryReturnTo         = portalurl.ParamReturnTo
	oauthQueryInviteToken      = "invite_token"
	oauthQuerySignupInviteCode = "signup_invite_code"
	oauthQueryLocale           = "locale"
	oauthParamState            = "state"
	oauthParamCode             = "code"
	oauthParamError            = "error"
	oauthQueryLinked           = "oauth_linked"
	defaultOAuthLinkErrorPath  = "/settings/account"
)

var customerCeremony = ceremonyCookieSpec{httpkit.SecureCookiePrefix + "memoh_oauth_ctx", "memoh_oauth_ctx", CustomerOAuthPath}

type ceremonyCookieSpec struct {
	secureName, localName, path string
}

type customerOAuthRoutes struct {
	federation AuthFederationService
	providers  *iamspi.IdentityProviderRegistry
	options    Options
}

func (s ceremonyCookieSpec) cookie(ctx context.Context, binding string, ttl time.Duration) *http.Cookie {
	name, sameSite, secure := s.secureName, http.SameSiteNoneMode, true
	if httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP {
		name, sameSite, secure = s.localName, http.SameSiteLaxMode, false
	}
	maxAge := max(1, int(ttl/time.Second))
	cookie := &http.Cookie{Name: name, Value: binding, Path: s.path, MaxAge: maxAge, HttpOnly: true, Secure: secure, SameSite: sameSite} // #nosec G124 -- Secure is disabled only on separately named loopback HTTP cookies.
	if binding == "" {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0).UTC()
	}
	return cookie
}

func (o *customerOAuthRoutes) register(router *httpkit.Router) {
	if router == nil || o.federation == nil {
		return
	}
	authorizeOrigins := mergeOrigins(
		o.options.CustomerAuthorizeOrigins,
		o.providers.AllowedAuthorizeOrigins(iamspi.IdentityPlaneCustomer),
	)
	router.RegisterRedirect(httpkit.RedirectSpec{
		OperationID:            "iam-oauth-start",
		Path:                   CustomerOAuthPath + oauthStartPathSuffix,
		AllowedRedirectOrigins: authorizeOrigins,
	}, authctx.Public, func(ctx context.Context, r *http.Request) (httpkit.RedirectResult, error) {
		query := r.URL.Query()
		meta := httpkit.RequestMetaFromContext(ctx)
		out, err := o.federation.StartOAuth(
			ctx,
			r.PathValue(oauthPathParamProvider),
			query.Get(oauthQueryReturnTo),
			query.Get(oauthQueryInviteToken),
			query.Get(oauthQuerySignupInviteCode),
			query.Get(oauthQueryLocale),
			meta.ClientIP,
			meta.AcceptLanguage,
		)
		if err != nil {
			return httpkit.RedirectResult{}, err
		}
		return httpkit.RedirectResult{
			Location: out.AuthorizeURL,
			Status:   http.StatusFound,
			Cookies:  []*http.Cookie{customerCeremony.cookie(ctx, out.BrowserBinding, o.options.oauthStateTTL())},
		}, nil
	})

	for _, provider := range o.providers.List(iamspi.IdentityPlaneCustomer) {
		p := provider
		name := strings.ToLower(strings.TrimSpace(p.Name()))
		router.RegisterRedirect(httpkit.RedirectSpec{
			OperationID:            "iam-oauth-" + sanitizeOperationSegment(name) + "-callback",
			Method:                 p.CallbackMethod(),
			Path:                   CustomerOAuthPath + "/" + name + oauthCallbackPathSuffix,
			AllowCrossSitePost:     p.AllowsCrossSitePost(),
			MaxBodyBytes:           maxFormPostBodyBytes,
			CeremonyCookies:        []string{customerCeremony.secureName, customerCeremony.localName},
			AllowedRedirectOrigins: redirectOrigins(o.options.FrontendBaseURL),
		}, authctx.Public, func(ctx context.Context, r *http.Request) (httpkit.RedirectResult, error) {
			return o.callback(ctx, r, p)
		})
	}
}

func (o *customerOAuthRoutes) callback(ctx context.Context, r *http.Request, provider iamspi.IdentityProvider) (httpkit.RedirectResult, error) {
	response := httpkit.RedirectResult{Status: http.StatusSeeOther}
	in, err := oauthCallbackInput(ctx, r, customerCeremony, provider)
	if err != nil {
		if redirected, ok := o.errorRedirectResult(response, public.OAuthLogin{}, err); ok {
			return redirected, nil
		}
		return response, err
	}
	in.Provider = strings.ToLower(strings.TrimSpace(provider.Name()))
	out, consumed, err := o.federation.FinishOAuth(ctx, in)
	if consumed {
		response.Cookies = []*http.Cookie{customerCeremony.cookie(ctx, "", 0)}
	}
	if err != nil {
		if redirected, ok := o.errorRedirectResult(response, out, err); ok {
			return redirected, nil
		}
		return response, err
	}
	return o.applyOAuthOutcome(ctx, response, out)
}

func (o *customerOAuthRoutes) applyOAuthOutcome(ctx context.Context, response httpkit.RedirectResult, out public.OAuthLogin) (httpkit.RedirectResult, error) {
	base := o.options.FrontendBaseURL
	switch {
	case out.Linked:
		target := weburl.SanitizeReturnTo(out.ReturnTo)
		if provider := strings.ToLower(strings.TrimSpace(out.Provider)); provider != "" {
			target = weburl.AppendQuery(target, url.Values{oauthQueryLinked: {provider}})
		}
		response.Location = base + target
	case out.LinkRequired:
		response.Location = base + o.loginErrorRedirect(public.CodeOAuthLinkRequired, out.ReturnTo)
	case out.Outcome == public.AuthOutcomeMFARequired:
		response.Location = base + o.mfaRedirect(out.MFAMethods, out.ReturnTo)
		response.Cookies = append(response.Cookies, mfaTicketCookies(ctx, o.options, out.MFATicket)...)
	case out.Outcome == public.AuthOutcomeSignupRequired && public.IsSignupTicketShape(out.SignupTicket):
		response.Location = base + o.options.signupCompletePath()
		response.Cookies = append(response.Cookies, signupTicketCookies(ctx, o.options, out.SignupTicket)...)
	case out.Outcome == public.AuthOutcomeWaitlistRequired || out.Outcome == public.AuthOutcomeInviteRequired:
		response.Location = base + o.restrictedSignupRedirect(string(out.Outcome), out.ReturnTo)
		if out.Outcome == public.AuthOutcomeWaitlistRequired && strings.TrimSpace(out.AdmissionTicket) != "" {
			response.Cookies = append(response.Cookies, admissionTicketCookies(ctx, o.options, out.AdmissionTicket, out.AdmissionTicketTTL)...)
		}
	case out.Outcome == public.AuthOutcomeAuthenticated && public.IsSessionTokenShape(out.SessionToken):
		backfillWideEventAuth(ctx, authctx.PlaneCustomer, out.User.ID.UUID(), activeTenantUUIDFromLogin(out.LoginResult))
		response.Location = base + weburl.SanitizeReturnTo(out.ReturnTo)
		response.Cookies = append(response.Cookies, customerSessionCookies(ctx, o.options, out.SessionToken, out.Session.ExpiresAt)...)
	default:
		return response, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid authorization outcome")
	}
	return response, nil
}

func (o *customerOAuthRoutes) errorRedirectResult(response httpkit.RedirectResult, out public.OAuthLogin, err error) (httpkit.RedirectResult, bool) {
	if o.options.FrontendBaseURL == "" {
		return httpkit.RedirectResult{}, false
	}
	code, ok := redirectableOAuthErrorCode(err)
	if !ok {
		return httpkit.RedirectResult{}, false
	}
	if out.LinkIntent {
		target := weburl.SanitizeReturnTo(out.ReturnTo)
		if target == weburl.RootPath {
			target = defaultOAuthLinkErrorPath
		}
		response.Location = o.options.FrontendBaseURL + weburl.AppendQuery(target, url.Values{portalurl.ParamError: {code}})
		return response, true
	}
	response.Location = o.options.FrontendBaseURL + o.loginErrorRedirect(code, out.ReturnTo)
	return response, true
}

func (o *customerOAuthRoutes) loginErrorRedirect(errCode, returnTo string) string {
	loginPath := o.options.loginPath()
	if loginPath == portalurl.PathLogin {
		return portalurl.LoginWithError(errCode, returnTo)
	}
	return weburl.AppendReturnTo(
		weburl.AppendQuery(loginPath, url.Values{portalurl.ParamError: {errCode}}),
		returnTo,
	)
}

func (o *customerOAuthRoutes) mfaRedirect(methods []string, returnTo string) string {
	mfaPath := o.options.mfaPath()
	if mfaPath == portalurl.PathLoginMFA {
		return portalurl.LoginMFA(methods, returnTo)
	}
	params := url.Values{}
	if len(methods) > 0 {
		params.Set(portalurl.ParamMethods, strings.Join(methods, ","))
	}
	return weburl.AppendReturnTo(weburl.AppendQuery(mfaPath, params), returnTo)
}

func (o *customerOAuthRoutes) restrictedSignupRedirect(outcome, returnTo string) string {
	restrictedPath := o.options.restrictedSignupPath()
	if restrictedPath == portalurl.PathLogin {
		return portalurl.LoginWithOutcome(outcome, returnTo)
	}
	return weburl.AppendReturnTo(
		weburl.AppendQuery(restrictedPath, url.Values{portalurl.ParamOutcome: {outcome}}),
		returnTo,
	)
}

func redirectOrigins(base string) []string {
	if base == "" {
		return nil
	}
	return []string{base}
}

func oauthCallbackInput(ctx context.Context, r *http.Request, spec ceremonyCookieSpec, provider iamspi.IdentityProvider) (public.OAuthCallbackInput, error) {
	meta := httpkit.RequestMetaFromContext(ctx)
	name := spec.secureName
	if meta.LocalPlainHTTP {
		name = spec.localName
	}
	binding, _ := httpkit.CeremonyCookie(ctx, name)
	in := public.OAuthCallbackInput{BrowserBinding: binding, ClientIP: meta.ClientIP, UserAgent: meta.UserAgent}
	values, err := parseOAuthCallbackValues(r)
	if err != nil {
		return in, err
	}
	in.ProviderError = strings.TrimSpace(values.Get(oauthParamError))
	if len(values[oauthParamState]) != 1 || len(values[oauthParamCode]) > 1 {
		if in.ProviderError != "" {
			return in, canceledCallbackInput()
		}
		return in, invalidCallbackInput()
	}
	in.State, in.Code = values.Get(oauthParamState), values.Get(oauthParamCode)
	in.DisplayName = extractProviderDisplayNameHint(provider, values)
	return in, nil
}

func parseOAuthCallbackValues(r *http.Request) (url.Values, error) {
	switch r.Method {
	case http.MethodGet:
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, invalidCallbackInput()
		}
		return values, nil
	case http.MethodPost:
		media, _, mediaErr := mime.ParseMediaType(r.Header.Get(httpkit.HeaderContentType))
		if mediaErr != nil || media != httpkit.MediaTypeFormURLEncoded {
			return nil, invalidCallbackInput()
		}
		if err := r.ParseForm(); err != nil {
			if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
				return nil, err
			}
			return nil, invalidCallbackInput()
		}
		return r.PostForm, nil // Never let query parameters override form_post fields.
	default:
		return nil, invalidCallbackInput()
	}
}

func extractProviderDisplayNameHint(provider iamspi.IdentityProvider, values url.Values) string {
	if provider == nil {
		return ""
	}
	params := make(map[string]string, len(values))
	for k, vals := range values {
		if len(vals) > 0 {
			params[k] = vals[0]
		}
	}
	if hints := provider.ExtractCallbackHints(params); len(hints) > 0 {
		return strings.TrimSpace(hints[iamspi.CallbackHintDisplayName])
	}
	return ""
}

func invalidCallbackInput() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidState, "invalid authorization response")
}

func canceledCallbackInput() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeOAuthCanceled, "authorization was canceled by the identity provider")
}

func redirectableOAuthErrorCode(err error) (string, bool) {
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		return "", false
	}
	switch ae.Code {
	case public.CodeOAuthCanceled,
		public.CodeOAuthInvalidState,
		public.CodeOAuthInvalidIdentity,
		public.CodeOAuthEmailUnverified,
		public.CodeOAuthAlreadyLinked,
		public.CodeOAuthLinkRequired,
		public.CodeOAuthUnavailable,
		public.CodeUserInactive,
		public.CodeSessionNotFound,
		public.CodeAdmissionDenied,
		public.CodeRegistrationDisabled,
		public.CodeSignupInvitationInvalid,
		public.CodeTenantInvitationNotFound,
		public.CodeTenantInviteSignupDisabled,
		public.CodeRateLimited:
		return ae.Code, true
	default:
		return "", false
	}
}

func sanitizeOperationSegment(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "-")
}

func activeTenantIDFromLogin(out public.LoginResult) string {
	if out.Membership != nil {
		return out.Membership.Tenant.ID.String()
	}
	if len(out.Tenants) > 0 {
		return out.Tenants[0].Tenant.ID.String()
	}
	return ""
}

func activeTenantUUIDFromLogin(out public.LoginResult) uuid.UUID {
	if out.Membership != nil {
		return out.Membership.Tenant.ID.UUID()
	}
	if len(out.Tenants) > 0 {
		return out.Tenants[0].Tenant.ID.UUID()
	}
	return uuid.Nil()
}
