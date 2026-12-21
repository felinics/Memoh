package e2e_test

import (
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	customerBindingCookie = "__Secure-memoh_oauth_ctx"
	customerSessionCookie = "__Host-memoh_sid"
)

type federationFixture struct {
	cfg      iam.Config
	provider *testOAuthProvider
	pg       *pgx.Conn
	redis    *redis.Client
	adminRO  *db.Pool
	public   *httptest.Server
	mailer   *harness.MemoryMailer
}

type oauthCeremony struct {
	provider             *testOAuthProvider
	server               *httptest.Server
	kind, path, redirect string
	location             *url.URL
	cookie               *http.Cookie
}

type oauthResponse struct {
	StatusCode int
	Header     http.Header
	body       []byte
}

func TestIAMFederationAndDevicePostgres18(t *testing.T) {
	var provider *testOAuthProvider
	app := harness.StartOSSApp(
		t,
		harness.WithMemoryMailer(),
		harness.WithWorker(),
		harness.WithConfigMutator(func(apiCfg *bootstrap.APIConfig) {
			apiCfg.Env = "prod" // Test the real resolvers, not development identities.
			cfg := &apiCfg.IAM
			cfg.PublicBaseURL = "https://api.example.com"
			cfg.FrontendBaseURL = "https://app.example.com"
			provider = newTestOAuthProvider(t, cfg)
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
		}),
	)
	f := federationFixture{
		cfg:      app.Stack.API.IAM,
		provider: provider,
		pg:       app.OpenMigrator(t),
		redis:    app.Deps.Redis,
		adminRO:  app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2),
		mailer:   app.Mailer,
		public:   app.Public,
	}
	t.Run("google_apple_signed_login_and_MFA", f.testSocialLogin)
	t.Run("closed_admission_and_invitation", f.testOAuthAdmission)
	t.Run("github_collision_explicit_link_and_unlink", f.testGitHub)
	t.Run("device_flow_and_pat_permissions", f.testDevice)
}

func (f federationFixture) testSocialLogin(t *testing.T) {
	const email = "fed-google@example.com"
	init := f.startCustomer(t, "google", "/settings?from=login")
	res := init.finish(t, testOAuthClaims{Subject: "google-founder", Email: email, Verified: true, Name: "Google Founder"})
	cookie := assertOAuthLogin(t, res, f.cfg.FrontendBaseURL+"/settings?from=login")
	founder := harness.NewBrowser(t, f.public)
	founder.Cookies.SetCookies(founder.Origin, []*http.Cookie{cookie})
	me, err := founder.GetMe(harness.BrowserContext(t.Context(), founder), &iamv1.GetMeRequest{})
	uid := customerUserUUID(t, harness.Must(t, me, err).GetUser())
	assertBrowserSession(t, f.pg, founder, "AAL1", true)
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_oauth_identities WHERE user_id=$1 AND provider='google' AND last_used_at IS NOT NULL`, uid), 1)
	tenants, err := founder.ListMyTenants(harness.BrowserContext(t.Context(), founder), &iamv1.ListMyTenantsRequest{})
	if len(harness.Must(t, tenants, err).GetItems()) != 1 {
		t.Fatal("OAuth signup must create an initial tenant")
	}

	badNonce := f.startCustomer(t, "google", "/")
	assertOAuthErrorRedirect(t, badNonce.finish(t, testOAuthClaims{Subject: "google-founder", Email: email, Verified: true, WrongNonce: true}), f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthInvalidIdentity, true)
	apple := f.startCustomer(t, "apple", "//hostile.example/")
	state, code := apple.grant(t, testOAuthClaims{Subject: "apple-new", Email: "fed-apple@example.com", Verified: "true"})
	before := f.provider.calls.Load()
	forged := apple.callback(t, strings.Repeat("A", 40), code, apple.cookie, "")
	assertOAuthErrorRedirect(t, forged, f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthInvalidState, false)
	if findCookie(forged, customerBindingCookie) != nil {
		t.Fatal("a cross-site request without matching state must not clear a pending browser ceremony")
	}
	assertOAuthErrorRedirect(t, apple.callback(t, state, code, nil, ""), f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthInvalidState, false)
	wrongCookie := &http.Cookie{
		Name:     apple.cookie.Name,
		Value:    strings.Repeat("Z", 32),
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	assertOAuthErrorRedirect(t, apple.callback(t, state, code, wrongCookie, ""), f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthInvalidState, false)
	if f.provider.calls.Load() != before {
		t.Fatal("invalid Apple callbacks reached the provider")
	}
	res = apple.callback(t, state, code, apple.cookie, `{"name":{"firstName":"Apple","lastName":"Sign-in"},"email":"spoofed@example.com"}`)
	assertOAuthLogin(t, res, f.cfg.FrontendBaseURL+"/")
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_users WHERE email_normalized='fed-apple@example.com' AND display_name='Apple Sign-in'`), 1)
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_users WHERE email_normalized='spoofed@example.com'`), 0)
	assertOAuthErrorRedirect(t, apple.callback(t, state, code, apple.cookie, ""), f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthInvalidState, false)

	// The unsigned form cannot override a signed and unverified email claim.
	unverified := f.startCustomer(t, "apple", "/")
	assertOAuthErrorRedirect(t, unverified.finish(t, testOAuthClaims{Subject: "apple-unverified", Email: email, Verified: "false"}), f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthEmailUnverified, true)
	enrollment, err := founder.BeginTOTPEnrollment(harness.BrowserContext(t.Context(), founder), &iamv1.BeginTOTPEnrollmentRequest{})
	secret := harness.Must(t, enrollment, err).GetSecretBase32()
	confirmed, err := founder.ConfirmTOTPEnrollment(harness.BrowserContext(t.Context(), founder), &iamv1.ConfirmTOTPEnrollmentRequest{Code: generateTestTOTP(t, secret, time.Now())})
	recoveryCodes := harness.Must(t, confirmed, err).GetRecoveryCodes()
	auto := f.startCustomer(t, "apple", "/account")
	res = auto.finish(t, testOAuthClaims{Subject: "apple-auto-link", Email: email, Verified: true})
	if res.StatusCode != http.StatusSeeOther || findCookie(res, customerSessionCookie) != nil {
		t.Fatalf("MFA gate allowed session cookie: status=%d", res.StatusCode)
	}
	location, err := url.Parse(res.Header.Get("Location"))
	if err != nil || location.Path != "/login/mfa" || location.Query().Get("mfa_ticket") != "" {
		t.Fatalf("OAuth MFA redirect must omit mfa_ticket from URL query: location=%q err=%v", res.Header.Get("Location"), err)
	}
	mfaCookie := findCookie(res, iampub.HostMFATicketCookieName)
	if mfaCookie == nil || !mfaCookie.HttpOnly || !mfaCookie.Secure || mfaCookie.Value == "" {
		t.Fatalf("OAuth MFA redirect did not issue HttpOnly %s cookie", iampub.HostMFATicketCookieName)
	}
	digest := crypto.SHA256Sum(mfaCookie.Value)
	mfaTicketKey := f.redis.Key("iam:mfa:ticket:v1:" + hex.EncodeToString(digest[:]))
	rawRC, rawErr := f.redis.Raw(t.Context())
	if rawErr != nil {
		t.Fatalf("f.redis.Raw: %v", rawErr)
	}
	if exists, exErr := rawRC.Do(t.Context(), rawRC.B().Exists().Key(mfaTicketKey).Build()).AsInt64(); exErr != nil || exists != 1 {
		t.Fatalf("expected Redis OAuth MFA ticket key to exist, exists=%d err=%v", exists, exErr)
	}
	// Auto-link must not bind the OAuth identity until MFA succeeds.
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_oauth_identities WHERE user_id=$1 AND provider='apple' AND provider_subject='apple-auto-link'`, uid), 0)
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_sessions WHERE user_id=$1`, uid), 1)

	// Verify browser cookie fallback completes VerifyMFAChallenge with empty mfa_ticket in body via withMFATicketCookies.
	mfaBrowser := harness.NewBrowser(t, f.public)
	mfaBrowser.Cookies.SetCookies(mfaBrowser.Origin, []*http.Cookie{mfaCookie})
	mfaVerifyResp, err := mfaBrowser.VerifyMFAChallenge(harness.BrowserContext(t.Context(), mfaBrowser), &iamv1.VerifyMFAChallengeRequest{
		RecoveryCode: recoveryCodes[0],
	})
	if harness.Must(t, mfaVerifyResp, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatalf("cookie-backed VerifyMFAChallenge did not authenticate: %+v", mfaVerifyResp)
	}
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_oauth_identities WHERE user_id=$1 AND provider='apple' AND provider_subject='apple-auto-link'`, uid), 1)
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_sessions WHERE user_id=$1`, uid), 2)
}

func (f federationFixture) testOAuthAdmission(t *testing.T) {
	var closedProvider *testOAuthProvider
	closedApp := harness.StartOSSApp(
		t,
		harness.WithMemoryMailer(),
		harness.WithWorker(),
		harness.WithConfigMutator(func(apiCfg *bootstrap.APIConfig) {
			apiCfg.Env = "prod"
			cfg := &apiCfg.IAM
			cfg.PublicBaseURL = "https://api.example.com"
			cfg.FrontendBaseURL = "https://app.example.com"
			cfg.Admission.OpenSignup = false
			cfg.Admission.AllowTenantInviteSignup = true
			closedProvider = newTestOAuthProvider(t, cfg)
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
		}),
	)
	closedPG := closedApp.OpenMigrator(t)
	closedCfg := closedApp.Stack.API.IAM
	startClosedGoogle := func(returnTo, invite string) oauthCeremony {
		const path = "/auth/v1/oauth/google"
		q := url.Values{"return_to": {returnTo}, "invite_token": {invite}}
		return startOAuthCeremony(t, closedProvider, closedApp.Public, "google", path+"/start?"+q.Encode(), path+"/callback", closedCfg.PublicBaseURL)
	}

	const email = "fed-closed-invite@example.com"
	claims := testOAuthClaims{Subject: "oauth-admission", Email: email, Verified: true}
	blocked := startClosedGoogle("/", "")
	res := blocked.finish(t, claims)
	if res.StatusCode != http.StatusSeeOther || !strings.HasSuffix(res.Header.Get("Location"), "?outcome=INVITE_REQUIRED") || findCookie(res, customerSessionCookie) != nil {
		t.Fatalf("invite-only mode did not deny OAuth signup: status=%d location=%q", res.StatusCode, res.Header.Get("Location"))
	}
	harness.AssertCount(t, closedPG.QueryRow(t.Context(), `SELECT count(*) FROM iam_users WHERE email_normalized=$1`, email), 0)

	// Provision founding tenant and invite the user via tenant invitation token.
	founder := insertTestUser(t, closedApp.Deps.Pool, "fed-inviter@example.com", "Fed Inviter")
	founderCookie := harness.IssueCustomerSessionCookie(t, closedApp.Deps.Pool, founder.ID, customerSessionCookie)
	pubClients := harness.NewPublicClients(closedApp.Public.Client(), closedApp.Public.URL)
	tenantResp, err := pubClients.CreateTenant(
		customerContext(t.Context(), founderCookie, closedApp.Public.URL, ""),
		&iamv1.CreateTenantRequest{Slug: "fed-invite-tenant", DisplayName: "Fed Invite Tenant"},
	)
	tenant := harness.Must(t, tenantResp, err).GetMembership().GetTenant().GetId()

	before := closedApp.Mailer.Count()
	inv, err := pubClients.CreateTenantInvitation(
		customerContext(t.Context(), founderCookie, closedApp.Public.URL, tenant),
		&iamv1.CreateTenantInvitationRequest{Email: email, Role: string(iampub.RoleMember)},
	)
	harness.Must(t, inv, err)
	token := extractInviteToken(t, closedApp.Mailer.WaitTenantInvitation(t, before, email).ActionPath)

	invited := startClosedGoogle("/tenants", token)
	cookie := assertOAuthLogin(t, invited.finish(t, claims), closedCfg.FrontendBaseURL+"/tenants")
	member := harness.NewBrowser(t, closedApp.Public)
	member.Cookies.SetCookies(member.Origin, []*http.Cookie{cookie})
	listed, err := member.ListMyTenants(harness.BrowserContext(t.Context(), member), &iamv1.ListMyTenantsRequest{})
	tenants := harness.Must(t, listed, err).GetItems()
	if len(tenants) != 1 || tenants[0].GetTenant().GetId() != tenant || tenants[0].GetMember().GetRole() != string(iampub.RoleMember) {
		t.Fatal("invitation did not bypass gate into the existing tenant only")
	}
}

func (f federationFixture) testGitHub(t *testing.T) {
	const email = "fed-github@example.com"
	owner := harness.NewBrowser(t, f.public)
	oldSession := harness.NewBrowser(t, f.public)
	uid := customerUserUUID(t, harness.LoginWithMailer(t, owner, f.mailer, email, "").GetUser())
	harness.LoginWithMailer(t, oldSession, f.mailer, email, "")
	claims := testOAuthClaims{Subject: "1234567890123456789", Email: email, Verified: true}
	collision := f.startCustomer(t, "github", "/")
	res := collision.finish(t, claims)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != f.cfg.FrontendBaseURL+"/login?error="+iampub.CodeOAuthLinkRequired || findCookie(res, customerSessionCookie) != nil {
		t.Fatal("GitHub collision did not require explicit linking")
	}
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_oauth_identities WHERE user_id=$1`, uid), 0)
	request := &iamv1.BeginOAuthLinkRequest{Provider: "github", ReturnTo: "/settings/security"}
	_, err := owner.BeginOAuthLink(harness.BrowserContext(t.Context(), owner), request)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	f.emailStepUp(t, owner, email)
	link := f.beginLink(t, owner, request)
	res = link.finish(t, claims)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != f.cfg.FrontendBaseURL+"/settings/security?oauth_linked=github" || findCookie(res, customerSessionCookie) != nil {
		t.Fatalf("explicit linking failed: status=%d location=%q", res.StatusCode, res.Header.Get("Location"))
	}
	identities, err := owner.ListOAuthIdentities(harness.BrowserContext(t.Context(), owner), &iamv1.ListOAuthIdentitiesRequest{})
	list := harness.Must(t, identities, err).GetItems()
	if len(list) != 1 || list[0].GetProvider() != "github" || list[0].GetProviderEmail() != email || list[0].GetLastUsedAt() != nil {
		t.Fatal("wrong linked identity metadata")
	}
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_auth_security_events WHERE actor_id=$1 AND action='iam.oauth.link'`, uid), 1)
	login := f.startCustomer(t, "github", "/")
	assertOAuthLogin(t, login.finish(t, claims), f.cfg.FrontendBaseURL+"/")
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_oauth_identities WHERE user_id=$1 AND provider_subject=$2 AND last_used_at IS NOT NULL`, uid, claims.Subject), 1)

	const otherEmail = "fed-github-other@example.com"
	another := harness.NewBrowser(t, f.public)
	harness.LoginWithMailer(t, another, f.mailer, otherEmail, "")
	f.emailStepUp(t, another, otherEmail)
	link = f.beginLink(t, another, request)
	assertOAuthErrorRedirect(t, link.finish(t, claims), f.cfg.FrontendBaseURL+"/settings/security", iampub.CodeOAuthAlreadyLinked, true)
	unlink := &iamv1.UnlinkOAuthIdentityRequest{Provider: "github"}
	_, err = oldSession.UnlinkOAuthIdentity(harness.BrowserContext(t.Context(), oldSession), unlink)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	if _, execErr := f.pg.Exec(t.Context(), `UPDATE iam_users SET email='', email_normalized='' WHERE id=$1`, uid); execErr != nil {
		t.Fatal(execErr)
	}
	_, err = owner.UnlinkOAuthIdentity(harness.BrowserContext(t.Context(), owner), unlink)
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeAntiLockout)
	if _, execErr := f.pg.Exec(t.Context(), `UPDATE iam_users SET email=$2, email_normalized=$2 WHERE id=$1`, uid, email); execErr != nil {
		t.Fatal(execErr)
	}
	removed, err := owner.UnlinkOAuthIdentity(harness.BrowserContext(t.Context(), owner), unlink)
	harness.Must(t, removed, err)
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_oauth_identities WHERE user_id=$1`, uid), 0)
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_auth_security_events WHERE actor_id=$1 AND action='iam.oauth.unlink'`, uid), 1)
	admin := f.adminRO.RawPool()
	harness.AssertCount(t, admin.QueryRow(
		t.Context(),
		`SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'=$2 AND args->>'subject'=$3 AND args->'payload'->>'alert_kind' IN ($4, $5)`,
		events.OutboxEventJobKind, iampub.EventSecurityAlertV1, uid, string(iampub.SecurityAlertOAuthLinked), string(iampub.SecurityAlertOAuthUnlinked),
	), 2)
	harness.AssertCount(t, admin.QueryRow(
		t.Context(),
		`SELECT count(*) FROM public.river_job WHERE kind IN ($1, $2) AND args->>'event_type'=$3 AND args->>'subject'=$4 AND (args->'payload')::text LIKE '%' || $5 || '%'`,
		events.OutboxEventJobKind, events.DeliverEventJobKind, iampub.EventSecurityAlertV1, uid, email,
	), 0)
	eventuallyCount(t, admin, `SELECT count(*) FROM notif_inbox_items WHERE recipient_user_id=$1 AND category='SECURITY'`, 2, uid)
	link = f.beginLink(t, owner, request)
	logout, err := owner.Logout(harness.BrowserContext(t.Context(), owner), &iamv1.LogoutRequest{})
	harness.Must(t, logout, err)
	assertOAuthErrorRedirect(t, link.finish(t, claims), f.cfg.FrontendBaseURL+"/settings/security", iampub.CodeSessionNotFound, true)
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_oauth_identities WHERE user_id=$1`, uid), 0)
}

func (f federationFixture) emailStepUp(t *testing.T, b harness.Browser, email string) {
	t.Helper()
	done, err := b.VerifyStepUp(harness.BrowserContext(t.Context(), b), beginEmailStepUp(t, b, f.mailer, email))
	harness.Must(t, done, err)
}

func (f federationFixture) startCustomer(t *testing.T, kind, returnTo string) oauthCeremony {
	t.Helper()
	path := "/auth/v1/oauth/" + kind
	q := url.Values{"return_to": {returnTo}}
	return startOAuthCeremony(t, f.provider, f.public, kind, path+"/start?"+q.Encode(), path+"/callback", f.cfg.PublicBaseURL)
}

func (f federationFixture) beginLink(t *testing.T, owner harness.Browser, req *iamv1.BeginOAuthLinkRequest) oauthCeremony {
	t.Helper()
	ctx, info := connect.NewClientContext(t.Context())
	reply, err := owner.BeginOAuthLink(harness.BrowserContext(ctx, owner), req)
	out := harness.Must(t, reply, err)
	authorize, err := url.Parse(out.GetAuthorizeUrl())
	if err != nil {
		t.Fatal(err)
	}
	cookie := findResponseCookie(info, customerBindingCookie)
	assertCeremonyBinding(t, cookie, "/auth/v1/oauth")
	path := "/auth/v1/oauth/" + req.GetProvider() + "/callback"
	return oauthCeremony{provider: f.provider, server: f.public, kind: req.GetProvider(), path: path, redirect: f.cfg.PublicBaseURL + path, location: authorize, cookie: cookie}
}

func startOAuthCeremony(t *testing.T, p *testOAuthProvider, srv *httptest.Server, kind, start, callback, base string) oauthCeremony {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+start, nil)
	if err != nil {
		t.Fatal(err)
	}
	res := oauthHTTP(t, srv, req)
	loc, err := url.Parse(res.Header.Get("Location"))
	if err != nil || res.StatusCode != http.StatusFound {
		t.Fatalf("could not start %s ceremony: %d %v", kind, res.StatusCode, err)
	}
	cookie := findCookie(res, customerBindingCookie)
	assertCeremonyBinding(t, cookie, "/auth/v1/oauth")
	return oauthCeremony{provider: p, server: srv, kind: kind, path: callback, redirect: base + callback, location: loc, cookie: cookie}
}

func assertCeremonyBinding(t *testing.T, cookie *http.Cookie, path string) {
	t.Helper()
	if cookie == nil || len(cookie.Value) != 32 || !cookie.Secure || !cookie.HttpOnly || cookie.Domain != "" || cookie.Path != path || cookie.MaxAge != 600 || cookie.SameSite != http.SameSiteNoneMode {
		t.Fatal("invalid HTTPS ceremony cookie")
	}
}

func (c oauthCeremony) grant(t *testing.T, claims testOAuthClaims) (string, string) {
	t.Helper()
	return c.provider.grant(t, c.kind, c.location, c.redirect, claims)
}

func (c oauthCeremony) finish(t *testing.T, claims testOAuthClaims) oauthResponse {
	t.Helper()
	state, code := c.grant(t, claims)
	return c.callback(t, state, code, c.cookie, "")
}

func (c oauthCeremony) callback(t *testing.T, state, code string, cookie *http.Cookie, user string) oauthResponse {
	t.Helper()
	values := url.Values{"state": {state}, "code": {code}}
	method, target, body := http.MethodGet, c.server.URL+c.path, strings.NewReader("")
	if c.kind == "apple" {
		if user != "" {
			values.Set("user", user)
		}
		method, body = http.MethodPost, strings.NewReader(values.Encode())
	} else {
		target += "?" + values.Encode()
	}
	req, err := http.NewRequestWithContext(t.Context(), method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://appleid.apple.com")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return oauthHTTP(t, c.server, req)
}

func (r oauthResponse) Cookies() []*http.Cookie {
	return (&http.Response{Header: r.Header}).Cookies()
}

func oauthHTTP(t *testing.T, srv *httptest.Server, req *http.Request) oauthResponse {
	t.Helper()
	client := *srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		t.Fatal(err)
	}
	return oauthResponse{StatusCode: res.StatusCode, Header: res.Header, body: body}
}

func findCookie(res interface{ Cookies() []*http.Cookie }, name string) *http.Cookie {
	return findCookieInList(res.Cookies(), name)
}

func findResponseCookie(info *connect.CallInfo, name string) *http.Cookie {
	return findCookieInList(harness.ResponseCookies(info), name)
}

func findCookieInList(cookies []*http.Cookie, name string) *http.Cookie {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func assertOAuthErrorRedirect(t *testing.T, res oauthResponse, wantPrefix, wantCode string, expectClearedBinding bool) {
	t.Helper()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("OAuth error callback status = %d, want 303 (location=%q body=%q)", res.StatusCode, res.Header.Get("Location"), string(res.body))
	}
	if findCookie(res, customerSessionCookie) != nil {
		t.Fatal("OAuth error callback minted a session cookie")
	}
	loc, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		t.Fatalf("invalid redirect Location %q: %v", res.Header.Get("Location"), err)
	}
	if gotBase := loc.Scheme + "://" + loc.Host + loc.Path; gotBase != wantPrefix || loc.Query().Get("error") != wantCode {
		t.Fatalf("OAuth error redirect = %q, want %s?error=%s", res.Header.Get("Location"), wantPrefix, wantCode)
	}
	if expectClearedBinding {
		if expired := findCookie(res, customerBindingCookie); expired == nil || expired.MaxAge != -1 || expired.Value != "" {
			t.Fatal("consumed OAuth error callback did not clear its binding cookie")
		}
	}
}

func assertOAuthLogin(t *testing.T, res oauthResponse, location string) *http.Cookie {
	t.Helper()
	cookie := findCookie(res, customerSessionCookie)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != location || res.Header.Get("Cache-Control") != "no-store" || cookie == nil || cookie.Value == "" ||
		!cookie.Secure || !cookie.HttpOnly || cookie.Path != "/" || cookie.SameSite != http.SameSiteLaxMode || cookie.Domain != "" {
		t.Fatalf("invalid OAuth login redirect: %d location=%q session cookie=%t", res.StatusCode, res.Header.Get("Location"), cookie != nil)
	}
	if expired := findCookie(res, customerBindingCookie); expired == nil || expired.MaxAge != -1 || expired.Value != "" {
		t.Fatal("callback did not clear its binding cookie")
	}
	return cookie
}

func (f federationFixture) testDevice(t *testing.T) {
	owner := harness.NewBrowser(t, f.public)
	signed := harness.LoginWithMailer(t, owner, f.mailer, "fed-device-owner@example.com", "")
	tenant, ownerID := signed.GetActiveTenantId(), signed.GetUser().GetId()
	ownerUUID := customerUserUUID(t, signed.GetUser())
	other := harness.NewBrowser(t, f.public)
	const otherEmail = "fed-device-other@example.com"
	second := harness.LoginWithMailer(t, other, f.mailer, otherEmail, "")
	anotherID := second.GetUser().GetId()
	cli := harness.NewPublicClients(f.public.Client(), f.public.URL)
	ctx := t.Context()
	for _, bad := range []string{"iam:*", "staff:read"} {
		_, err := cli.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{Scopes: []string{bad}})
		harness.AssertCode(t, err, connect.CodeInvalidArgument, iampub.CodeInvalidInput)
	}
	scopes := []string{"iam:self:read", "iam:tenant:read", string(iampub.PermInvitationManage)}
	startCtx, startInfo := connect.NewClientContext(ctx)
	starting, err := cli.StartDeviceAuthorization(startCtx, &iamv1.StartDeviceAuthorizationRequest{ClientName: "CLI test", Scopes: scopes, ScopedTenantId: tenant})
	start := harness.Must(t, starting, err)
	if !strings.HasPrefix(start.GetDeviceCode(), "mc_dev_") || !regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`).MatchString(start.GetUserCode()) ||
		start.GetInterval() != 5 || start.GetExpiresIn() != 600 || start.GetVerificationUri() != f.cfg.FrontendBaseURL+"/device" ||
		start.GetVerificationUriComplete() != f.cfg.FrontendBaseURL+"/device?user_code="+start.GetUserCode() || startInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatal("invalid RFC 8628 authorization response")
	}
	digest := crypto.SHA256Sum(start.GetDeviceCode())
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_device_authorizations WHERE device_code_sha256=$1 AND status='PENDING' AND last_polled_at IS NULL`, digest[:]), 1)
	poll := &iamv1.PollDeviceTokenRequest{DeviceCode: start.GetDeviceCode()}
	_, err = cli.PollDeviceToken(ctx, poll)
	harness.AssertCode(t, err, connect.CodeInvalidArgument, iampub.CodeDeviceAuthorizationPending)
	var first, last time.Time
	if scanErr := f.pg.QueryRow(ctx, `SELECT last_polled_at FROM iam_device_authorizations WHERE device_code_sha256=$1`, digest[:]).Scan(&first); scanErr != nil {
		t.Fatal(scanErr)
	}
	_, err = cli.PollDeviceToken(ctx, poll)
	harness.AssertCode(t, err, connect.CodeResourceExhausted, iampub.CodeDeviceSlowDown)
	if scanErr := f.pg.QueryRow(ctx, `SELECT last_polled_at FROM iam_device_authorizations WHERE device_code_sha256=$1`, digest[:]).Scan(&last); scanErr != nil || !last.After(first) {
		t.Fatal("throttled polling did not commit its timestamp")
	}
	inspect := &iamv1.InspectDeviceAuthorizationRequest{UserCode: strings.ToLower(strings.ReplaceAll(start.GetUserCode(), "-", ""))}
	_, err = cli.InspectDeviceAuthorization(ctx, inspect)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	looked, err := owner.InspectDeviceAuthorization(harness.BrowserContext(ctx, owner), inspect)
	details := harness.Must(t, looked, err)
	if details.GetClientName() != "CLI test" || details.GetScopedTenantId() != tenant || !slices.Equal(scopes, details.GetRequestedScopes()) || !details.GetExpiresAt().AsTime().After(time.Now()) {
		t.Fatal("device inspection metadata mismatch")
	}
	approval := &iamv1.ApproveDeviceAuthorizationRequest{UserCode: start.GetUserCode()}
	_, err = other.ApproveDeviceAuthorization(harness.BrowserContext(ctx, other), approval)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeTenantForbidden)
	approved, err := owner.ApproveDeviceAuthorization(harness.BrowserContext(ctx, owner), approval)
	harness.Must(t, approved, err)
	var deviceAuthUUID uuid.UUID
	if scanErr := f.pg.QueryRow(ctx, `SELECT id FROM iam_device_authorizations WHERE device_code_sha256=$1 AND status='APPROVED'`, digest[:]).Scan(&deviceAuthUUID); scanErr != nil {
		t.Fatal(scanErr)
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_auth_security_events WHERE action='iam.device.approve' AND target_id=$1`, iampub.FormatDeviceAuthorizationID(deviceAuthUUID)), 1)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_personal_access_tokens WHERE user_id=$1`, ownerUUID), 0)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT poll_interval_seconds FROM iam_device_authorizations WHERE device_code_sha256=$1`, digest[:]), 10)
	if _, execErr := f.pg.Exec(ctx, `UPDATE iam_device_authorizations SET last_polled_at=now()-interval '11 seconds' WHERE device_code_sha256=$1`, digest[:]); execErr != nil {
		t.Fatal(execErr)
	}
	issued := pollDeviceOnce(t, cli, poll)
	token := issued.GetAccessToken()
	if issued.GetTokenType() != "Bearer" || !strings.HasPrefix(token, "mc_pat_live_") || issued.GetPat().GetScopedTenantId() != tenant || issued.GetPat().GetName() != "CLI (CLI test)" ||
		!issued.GetExpiresAt().AsTime().Equal(issued.GetPat().GetExpiresAt().AsTime()) || !slices.Equal(issued.GetPat().GetScopes(), scopes) {
		t.Fatal("device poll returned an invalid PAT")
	}
	hash := crypto.SHA256Sum(token)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_personal_access_tokens WHERE user_id=$1 AND token_sha256=$2`, ownerUUID, hash[:]), 1)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_device_authorizations WHERE device_code_sha256=$1 AND status='CONSUMED' AND consumed_at IS NOT NULL`, digest[:]), 1)
	_, err = cli.PollDeviceToken(ctx, poll)
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeDeviceAlreadyConsumed)
	_, err = cli.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: token})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, iampub.CodeDeviceExpiredToken)
	me, err := cli.GetMe(harness.MachineContext(ctx, token, ""), &iamv1.GetMeRequest{})
	if harness.Must(t, me, err).GetUser().GetId() != ownerID {
		t.Fatal("device PAT could not authenticate GetMe")
	}
	tenantResp, err := cli.GetCurrentTenant(harness.MachineContext(ctx, token, tenant), &iamv1.GetCurrentTenantRequest{})
	if harness.Must(t, tenantResp, err).GetTenant().GetId() != tenant {
		t.Fatal("expected scoped tenant access")
	}
	_, err = cli.GetCurrentTenant(harness.MachineContext(ctx, token, second.GetActiveTenantId()), &iamv1.GetCurrentTenantRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = cli.ListTenantMembers(harness.MachineContext(ctx, token, tenant), &iamv1.ListTenantMembersRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "") // Role permits it; token scopes do not.

	beforeInv := f.mailer.Count()
	invReq := &iamv1.CreateTenantInvitationRequest{Email: otherEmail, Role: string(iampub.RoleMember)}
	invited, err := cli.CreateTenantInvitation(harness.MachineContext(ctx, token, tenant), invReq)
	harness.Must(t, invited, err)
	invToken := extractInviteToken(t, f.mailer.WaitTenantInvitation(t, beforeInv, otherEmail).ActionPath)
	accepted, err := other.AcceptTenantInvitation(harness.BrowserContext(ctx, other), &iamv1.AcceptTenantInvitationRequest{Token: invToken})
	harness.Must(t, accepted, err)
	beforeStepUp := f.mailer.Count()
	stepReq, err := owner.BeginStepUp(harness.BrowserContext(ctx, owner), &iamv1.BeginStepUpRequest{})
	stepChallenge := harness.Must(t, stepReq, err)
	stepCode := f.mailer.WaitAuthOTP(t, beforeStepUp, "fed-device-owner@example.com").Code
	stepVerified, err := owner.VerifyStepUp(harness.BrowserContext(ctx, owner), &iamv1.VerifyStepUpRequest{ChallengeId: stepChallenge.GetChallengeId(), OtpCode: stepCode})
	harness.Must(t, stepVerified, err)
	transferred, err := owner.TransferTenantOwnership(harness.TenantContext(ctx, tenant), &iamv1.TransferTenantOwnershipRequest{UserId: anotherID})
	harness.Must(t, transferred, err)
	demoted, err := other.UpdateTenantMemberRole(harness.TenantContext(ctx, tenant), &iamv1.UpdateTenantMemberRoleRequest{UserId: ownerID, Role: string(iampub.RoleMember)})
	harness.Must(t, demoted, err)
	_, err = cli.CreateTenantInvitation(harness.MachineContext(ctx, token, tenant), &iamv1.CreateTenantInvitationRequest{Email: "fed-device-denied@example.com", Role: string(iampub.RoleMember)})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "") // Token scopes permit it; current role does not.
	f.testDeviceTerminal(t, cli, owner)
}

func pollDeviceOnce(t *testing.T, cli harness.PublicClients, poll *iamv1.PollDeviceTokenRequest) *iamv1.PollDeviceTokenResponse {
	t.Helper()
	type attempt struct {
		response *iamv1.PollDeviceTokenResponse
		err      error
	}
	attempts := make(chan attempt, 2)
	for range 2 {
		go func() {
			out, err := cli.PollDeviceToken(t.Context(), &iamv1.PollDeviceTokenRequest{DeviceCode: poll.GetDeviceCode()})
			attempts <- attempt{out, err}
		}()
	}
	var success *iamv1.PollDeviceTokenResponse
	for range 2 {
		result := <-attempts
		if result.err != nil {
			harness.AssertCode(t, result.err, connect.CodeFailedPrecondition, iampub.CodeDeviceAlreadyConsumed)
			continue
		}
		if success != nil {
			t.Fatal("device authorization minted a PAT more than once")
		}
		success = result.response
	}
	if success == nil {
		t.Fatal("device authorization did not mint a PAT")
	}
	return success
}

func (f federationFixture) testDeviceTerminal(t *testing.T, cli harness.PublicClients, owner harness.Browser) {
	t.Helper()
	ctx := t.Context()
	started, err := cli.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{})
	denied := harness.Must(t, started, err)
	inspected, err := owner.InspectDeviceAuthorization(harness.BrowserContext(ctx, owner), &iamv1.InspectDeviceAuthorizationRequest{UserCode: denied.GetUserCode()})
	if !slices.Equal(harness.Must(t, inspected, err).GetRequestedScopes(), []string{"iam:self:read", "iam:tenant:read"}) {
		t.Fatal("invalid device grant default scopes")
	}
	result, err := owner.DenyDeviceAuthorization(harness.BrowserContext(ctx, owner), &iamv1.DenyDeviceAuthorizationRequest{UserCode: denied.GetUserCode()})
	harness.Must(t, result, err)
	_, err = cli.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: denied.GetDeviceCode()})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeDeviceAccessDenied)
	started, err = cli.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{})
	expired := harness.Must(t, started, err)
	hash := crypto.SHA256Sum(expired.GetDeviceCode())
	if _, execErr := f.pg.Exec(ctx, `UPDATE iam_device_authorizations SET expires_at=now()-interval '1 second' WHERE device_code_sha256=$1`, hash[:]); execErr != nil {
		t.Fatal(execErr)
	}
	_, err = cli.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: expired.GetDeviceCode()})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, iampub.CodeDeviceExpiredToken)
}
