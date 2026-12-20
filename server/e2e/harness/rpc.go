package harness

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/jackc/pgx/v5"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

var otpPattern = regexp.MustCompile(`Your verification code is: ([0-9]{6})`)

// PublicClients bundles the customer-plane IAM and Site ConnectRPC clients over one HTTP client.
type PublicClients struct {
	// AuthServiceClient invokes customer authentication procedures.
	iamv1connect.AuthServiceClient
	// AccountServiceClient invokes customer account management procedures.
	iamv1connect.AccountServiceClient
	// TenantServiceClient invokes tenant membership and lifecycle procedures.
	iamv1connect.TenantServiceClient
	// CredentialServiceClient invokes customer credential and API key procedures.
	iamv1connect.CredentialServiceClient
	// SiteServiceClient invokes public site metadata and capability discovery procedures.
	sitev1connect.SiteServiceClient
}

// Browser drives the production HTTP handler with a real TLS session and cookie jar.
type Browser struct {
	// PublicClients provides customer-plane IAM ConnectRPC clients bound to this browser session.
	PublicClients
	// Client is the underlying HTTP client configured with Cookies and test TLS trust.
	Client *http.Client
	// Cookies stores the browser session cookies for Origin.
	Cookies http.CookieJar
	// Origin is the parsed base URL of the target test server.
	Origin *url.URL
}

// NewPublicClients constructs all customer-plane IAM and Site ConnectRPC clients bound to client and baseURL.
func NewPublicClients(client connecthttp.HTTPClient, baseURL string, opts ...connecthttp.Option) PublicClients {
	cli := rpckit.NewClient(client, baseURL, opts...)
	return PublicClients{
		AuthServiceClient:       iamv1connect.NewAuthServiceClient(cli),
		AccountServiceClient:    iamv1connect.NewAccountServiceClient(cli),
		TenantServiceClient:     iamv1connect.NewTenantServiceClient(cli),
		CredentialServiceClient: iamv1connect.NewCredentialServiceClient(cli),
		SiteServiceClient:       sitev1connect.NewSiteServiceClient(cli),
	}
}

// NewBrowser returns an independent browser session on the given test server.
func NewBrowser(t *testing.T, srv *httptest.Server) Browser {
	t.Helper()
	origin, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := *srv.Client()
	client.Jar = jar
	client.Timeout = 15 * time.Second
	return Browser{PublicClients: NewPublicClients(&client, srv.URL), Client: &client, Cookies: jar, Origin: origin}
}

// IssueCustomerSessionCookie provisions a real database-backed customer session via appPool and returns "<cookieName>=<token>".
func IssueCustomerSessionCookie(t *testing.T, appPool *db.Pool, userID iampub.UserID, cookieName string) string {
	t.Helper()
	if strings.TrimSpace(cookieName) == "" {
		cookieName = iampub.HostSessionCookieName
	}
	rawToken, err := crypto.RandomBase62(iampub.SessionTokenLength)
	if err != nil {
		t.Fatalf("generate customer session token: %v", err)
	}
	digest := crypto.SHA256Sum(rawToken)
	now := time.Now().UTC()
	if _, err := appPool.RawPool().Exec(
		t.Context(),
		`INSERT INTO iam_sessions (id, user_id, token_sha256, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, aal)
		 VALUES ($1, $2, $3, 'harness', '127.0.0.1', $4, $4, $5, 'AAL1')`,
		uuid.NewV4(),
		userID.UUID(),
		digest[:],
		now,
		now.Add(time.Hour),
	); err != nil {
		t.Fatalf("insert test customer session: %v", err)
	}
	return cookieName + "=" + rawToken
}

// Challenge requests an OTP, then reads the code delivered through River and TCP SMTP.
func Challenge(t *testing.T, b Browser, snapshot func() []string, email, invite string) *iamv1.VerifyEmailOTPRequest {
	t.Helper()
	before := len(snapshot())
	resp, err := b.SendEmailOTP(BrowserContext(t.Context(), b), &iamv1.SendEmailOTPRequest{Email: email, TenantInvitationToken: invite, Locale: "en-US"})
	sent := Must(t, resp, err)
	if sent.GetChallengeId() == "" || !sent.GetExpiresAt().AsTime().After(time.Now()) {
		t.Fatal("SendEmailOTP did not return a live challenge")
	}
	return &iamv1.VerifyEmailOTPRequest{Email: email, TenantInvitationToken: invite, ChallengeId: sent.GetChallengeId(), Code: WaitMail(t, snapshot, before, email, otpPattern)}
}

// Login completes a new OTP challenge and requires an authenticated TLS session cookie.
func Login(t *testing.T, b Browser, snapshot func() []string, email, invite string) *iamv1.VerifyEmailOTPResponse {
	t.Helper()
	return Complete(t, b, Challenge(t, b, snapshot, email, invite))
}

// ChallengeWithMailer requests an OTP and reads the verification code captured through River by mailer.
func ChallengeWithMailer(t *testing.T, b Browser, mailer *MemoryMailer, email, invite string) *iamv1.VerifyEmailOTPRequest {
	t.Helper()
	before := mailer.Count()
	resp, err := b.SendEmailOTP(BrowserContext(t.Context(), b), &iamv1.SendEmailOTPRequest{Email: email, TenantInvitationToken: invite, Locale: "en-US"})
	sent := Must(t, resp, err)
	if sent.GetChallengeId() == "" || !sent.GetExpiresAt().AsTime().After(time.Now()) {
		t.Fatal("SendEmailOTP did not return a live challenge")
	}
	captured := mailer.WaitAuthOTP(t, before, email)
	return &iamv1.VerifyEmailOTPRequest{
		Email:                 email,
		TenantInvitationToken: invite,
		ChallengeId:           sent.GetChallengeId(),
		Code:                  captured.Code,
	}
}

// LoginWithMailer completes a new OTP challenge captured by mailer and verifies the TLS session cookie.
func LoginWithMailer(t *testing.T, b Browser, mailer *MemoryMailer, email, invite string) *iamv1.VerifyEmailOTPResponse {
	t.Helper()
	return Complete(t, b, ChallengeWithMailer(t, b, mailer, email, invite))
}

// Complete verifies a challenge (automatically completing pre-signup consent when AUTH_OUTCOME_SIGNUP_REQUIRED is returned)
// and checks the secure session cookie was accepted by the browser.
func Complete(t *testing.T, b Browser, challenge *iamv1.VerifyEmailOTPRequest) *iamv1.VerifyEmailOTPResponse {
	t.Helper()
	ctx, info := connect.NewClientContext(t.Context())
	resp, err := b.VerifyEmailOTP(BrowserContext(ctx, b), challenge)
	login := Must(t, resp, err)
	if login.GetOutcome() == iamv1.AuthOutcome_AUTH_OUTCOME_SIGNUP_REQUIRED {
		verifySignupTicketCookie(t, b, ResponseCookies(info))
		completed := CompletePendingSignup(t, b, challenge.GetUserDisplayName(), challenge.GetTenantDisplayName())
		return &iamv1.VerifyEmailOTPResponse{
			Outcome:        completed.GetOutcome(),
			User:           completed.GetUser(),
			Tenants:        completed.GetTenants(),
			ActiveTenantId: completed.GetActiveTenantId(),
		}
	}
	if login.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || login.GetUser().GetId() == "" || login.GetActiveTenantId() == "" {
		t.Fatalf("unexpected authenticated OTP result: %v", login.GetOutcome())
	}
	verifySessionCookie(t, b, ResponseCookies(info))
	return login
}

// CompletePendingSignup inspects the pending signup ceremony bound to b's HttpOnly cookie, accepts all server-required
// legal documents, submits CompleteSignup, and verifies the resulting TLS session cookie and cleared signup ticket cookie.
func CompletePendingSignup(t *testing.T, b Browser, displayName, tenantDisplayName string) *iamv1.CompleteSignupResponse {
	t.Helper()
	pendingResp, err := b.GetPendingSignup(BrowserContext(t.Context(), b), &iamv1.GetPendingSignupRequest{})
	pending := Must(t, pendingResp, err).GetPendingSignup()
	if pending == nil || pending.GetEmail() == "" {
		t.Fatal("GetPendingSignup did not return a valid pending signup payload")
	}
	ctx, info := connect.NewClientContext(t.Context())
	resp, err := b.CompleteSignup(BrowserContext(ctx, b), &iamv1.CompleteSignupRequest{
		DisplayName:        displayName,
		TenantDisplayName:  tenantDisplayName,
		AcceptedAgreements: AcceptRequiredAgreements(pending.GetRequiredLegalDocuments()),
	})
	completed := Must(t, resp, err)
	if completed.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || completed.GetUser().GetId() == "" || completed.GetActiveTenantId() == "" {
		t.Fatalf("unexpected CompleteSignup outcome: %v", completed.GetOutcome())
	}
	verifyCompletedSignupCookies(t, b, ResponseCookies(info))
	return completed
}

// AcceptRequiredAgreements converts server-advertised LegalDocuments into AcceptedLegalDocument payloads.
func AcceptRequiredAgreements(docs []*iamv1.LegalDocument) []*iamv1.AcceptedLegalDocument {
	if len(docs) == 0 {
		return nil
	}
	out := make([]*iamv1.AcceptedLegalDocument, 0, len(docs))
	for _, doc := range docs {
		out = append(out, &iamv1.AcceptedLegalDocument{
			Type:    doc.GetType(),
			Version: doc.GetVersion(),
		})
	}
	return out
}

func verifySessionCookieFlags(t *testing.T, c *http.Cookie) {
	t.Helper()
	if c == nil || !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteLaxMode || c.Value == "" {
		t.Fatalf("session cookie has incorrect flags or no value: %+v", c)
	}
}

func verifySessionCookie(t *testing.T, b Browser, cookies []*http.Cookie) {
	t.Helper()
	if len(cookies) != 1 || len(b.Cookies.Cookies(b.Origin)) != 1 {
		t.Fatal("expected one TLS session cookie stored by the browser")
	}
	verifySessionCookieFlags(t, cookies[0])
}

func verifySignupTicketCookie(t *testing.T, b Browser, cookies []*http.Cookie) {
	t.Helper()
	if len(cookies) != 1 || len(b.Cookies.Cookies(b.Origin)) != 1 {
		t.Fatalf("expected one TLS signup ticket cookie stored by the browser, got response=%d jar=%d", len(cookies), len(b.Cookies.Cookies(b.Origin)))
	}
	c := cookies[0]
	if c.Name != iampub.HostSignupTicketCookieName || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteLaxMode || !iampub.IsSignupTicketShape(c.Value) {
		t.Fatalf("signup ticket cookie has incorrect flags or value: %+v", c)
	}
}

func verifyCompletedSignupCookies(t *testing.T, b Browser, cookies []*http.Cookie) {
	t.Helper()
	var sessionCookie, clearedTicket *http.Cookie
	for _, c := range cookies {
		if c.Name == iampub.HostSignupTicketCookieName {
			clearedTicket = c
		} else if strings.HasPrefix(c.Name, "__Host-") && c.Value != "" {
			sessionCookie = c
		}
	}
	verifySessionCookieFlags(t, sessionCookie)
	if clearedTicket == nil || clearedTicket.MaxAge >= 0 || clearedTicket.Value != "" {
		t.Fatalf("expected cleared signup ticket cookie after CompleteSignup, got cookies=%+v", cookies)
	}
	if jarCookies := b.Cookies.Cookies(b.Origin); len(jarCookies) != 1 || jarCookies[0].Name != sessionCookie.Name {
		t.Fatalf("expected only TLS session cookie remaining in browser jar, got %+v", jarCookies)
	}
}

// WaitMail waits for a text/plain message to the given recipient and extracts a single capture.
func WaitMail(t *testing.T, snapshot func() []string, before int, email string, pattern *regexp.Regexp) string {
	t.Helper()
	var value string
	Eventually(t, "SMTP delivery to "+email, func() bool {
		for _, raw := range snapshot()[before:] {
			if match, ok := extractMailPattern(t, raw, email, pattern); ok {
				value = match
				return true
			}
		}
		return false
	})
	return value
}

func extractMailPattern(t *testing.T, raw, email string, pattern *regexp.Regexp) (string, bool) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse delivered SMTP message: %v", err)
	}
	to, err := msg.Header.AddressList("To")
	if err != nil {
		t.Fatalf("parse SMTP recipient: %v", err)
	}
	if len(to) != 1 || to[0].Address != email {
		return "", false
	}
	media, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || media != "multipart/alternative" {
		t.Fatalf("expected multipart SMTP mail, got %q: %v", media, err)
	}
	return scanTextPlainPart(t, msg.Body, params["boundary"], pattern)
}

func scanTextPlainPart(t *testing.T, body io.Reader, boundary string, pattern *regexp.Regexp) (string, bool) {
	t.Helper()
	r := multipart.NewReader(body, boundary)
	for {
		part, err := r.NextPart()
		if errors.Is(err, io.EOF) {
			return "", false
		}
		if err != nil {
			t.Fatalf("read SMTP MIME part: %v", err)
		}
		if !strings.HasPrefix(part.Header.Get("Content-Type"), "text/plain") {
			continue
		}
		text, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("read SMTP text body: %v", err)
		}
		if match := pattern.FindStringSubmatch(string(text)); len(match) == 2 {
			return match[1], true
		}
	}
}

// Eventually polls a real asynchronous dependency with a bounded deadline.
func Eventually(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(12 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		if ready() {
			return
		}
		select {
		case <-poll.C:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", description)
		case <-t.Context().Done():
			t.Fatalf("canceled waiting for %s", description)
		}
	}
}

func ensureClientContext(ctx context.Context) (context.Context, *connect.CallInfo) {
	if info, ok := connect.CallInfoForClientContext(ctx); ok {
		return ctx, info
	}
	return connect.NewClientContext(ctx)
}

// TenantContext sets the same explicit tenant context used by a real browser or machine client.
func TenantContext(ctx context.Context, tenant string) context.Context {
	ctx, info := ensureClientContext(ctx)
	if tenant != "" {
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenant)
	}
	return ctx
}

// BrowserContext attaches the browser's Origin header for CSRF-protected browser RPC calls.
func BrowserContext(ctx context.Context, b Browser) context.Context {
	ctx, info := ensureClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderOrigin, b.Origin.String())
	return ctx
}

// BrowserTenantContext attaches both X-Memoh-Tenant-ID (when non-empty) and the browser's Origin header.
func BrowserTenantContext(ctx context.Context, b Browser, tenant string) context.Context {
	ctx = TenantContext(ctx, tenant)
	return BrowserContext(ctx, b)
}

// MachineContext attaches a Bearer machine credential and optional X-Memoh-Tenant-ID header.
func MachineContext(ctx context.Context, token, tenant string) context.Context {
	ctx = TenantContext(ctx, tenant)
	ctx, info := ensureClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+token)
	return ctx
}

// CookieContext attaches a single HTTP Cookie header derived from cookie.
func CookieContext(ctx context.Context, cookie *http.Cookie) context.Context {
	ctx, info := ensureClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderCookie, cookie.Name+"="+cookie.Value)
	return ctx
}

// ResponseCookies parses Set-Cookie headers from a completed ConnectRPC v2 client CallInfo.
func ResponseCookies(info *connect.CallInfo) []*http.Cookie {
	if info == nil {
		return nil
	}
	raw := info.ResponseHeader().Values(httpkit.HeaderSetCookie)
	if len(raw) == 0 {
		return nil
	}
	return (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: raw}}).Cookies()
}

// AssertCount scans a single integer count or scalar value from row and fails t when it differs from want.
func AssertCount(t *testing.T, row pgx.Row, want int) {
	t.Helper()
	var count int
	if err := row.Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("row count/value = %d, want %d", count, want)
	}
}

// Must fails the test on a Connect error and otherwise unwraps the response.
func Must[T any](t *testing.T, resp *T, err error) *T {
	t.Helper()
	return rpckittest.Must(t, resp, err)
}

// AssertCode checks both the Connect and, when supplied, domain error codes.
func AssertCode(t *testing.T, err error, code connect.Code, detail string) {
	t.Helper()
	rpckittest.RequireCode(t, err, code, detail)
}
