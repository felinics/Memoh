package transport_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestGoogleOneTapMagicLinkAndPasskeyMetadataTransport(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	uid := public.NewUserID()
	sid := uuid.NewV7()
	stub := &stubTransportService{
		loginResult: public.LoginResult{
			Outcome:      public.AuthOutcomeAuthenticated,
			User:         public.User{ID: uid, Email: "ada@example.com", Status: public.UserActive, CreatedAt: now},
			Session:      public.Session{ID: sid, UserID: uid, ExpiresAt: now.Add(time.Hour)},
			SessionToken: strings.Repeat("a", public.SessionTokenLength),
		},
		oneTapConfig: public.GoogleOneTapConfig{
			Enabled:        true,
			ClientID:       "google-cid",
			Nonce:          "nonce-hash-val",
			BrowserBinding: "secret-cookie-val",
		},
	}

	h := transport.New(stub.services(nil), transport.Options{
		SessionCookieName: public.HostSessionCookieName,
		OneTapNonceTTL:    10 * time.Minute,
		FrontendBaseURL:   "https://app.example.com",
	})
	sessAC := authctxtest.Customer(uid.UUID(), uuid.Nil())
	sessAC.SessionID = public.FormatSessionID(sid)
	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer sess": sessAC,
		}),
	)

	authCli := iamv1connect.NewAuthServiceClient(srv.ConnectClient())
	acctCli := iamv1connect.NewAccountServiceClient(srv.ConnectClient())

	// 1. BeginGoogleOneTap returns client_id + nonce, sets HttpOnly ceremony cookie, and emits no-store.
	beginCtx, beginInfo := connect.NewClientContext(t.Context())
	beginResp, err := authCli.BeginGoogleOneTap(beginCtx, &iamv1.BeginGoogleOneTapRequest{})
	if err != nil {
		t.Fatalf("BeginGoogleOneTap: %v", err)
	}
	if !beginResp.GetEnabled() || beginResp.GetClientId() != "google-cid" || beginResp.GetNonce() != "nonce-hash-val" {
		t.Fatalf("unexpected BeginGoogleOneTapResponse: %+v", beginResp)
	}
	if beginInfo.ResponseHeader().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
		t.Fatalf("BeginGoogleOneTap Cache-Control = %q, want no-store", beginInfo.ResponseHeader().Get(httpkit.HeaderCacheControl))
	}
	setCookies := beginInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)
	if !slices.ContainsFunc(setCookies, func(c string) bool {
		return strings.Contains(c, public.HostOneTapNonceCookieName+"=secret-cookie-val") &&
			strings.Contains(c, "HttpOnly") && strings.Contains(c, "SameSite=Lax")
	}) {
		t.Fatalf("BeginGoogleOneTap missing expected nonce cookie in %v", setCookies)
	}

	// 2. CompleteGoogleOneTap succeeds, clears nonce cookie, sets session cookie, and emits no-store.
	compCtx, compInfo := connect.NewClientContext(t.Context())
	compResp, err := authCli.CompleteGoogleOneTap(compCtx, &iamv1.CompleteGoogleOneTapRequest{
		Credential: "google-id-token",
		Locale:     "en-US",
	})
	if err != nil {
		t.Fatalf("CompleteGoogleOneTap: %v", err)
	}
	if compResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || stub.lastCompleteOneTapIn.Credential != "google-id-token" {
		t.Fatalf("unexpected CompleteGoogleOneTap: resp=%+v in=%+v", compResp, stub.lastCompleteOneTapIn)
	}
	if compInfo.ResponseHeader().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
		t.Fatalf("CompleteGoogleOneTap Cache-Control = %q, want no-store", compInfo.ResponseHeader().Get(httpkit.HeaderCacheControl))
	}
	compCookies := compInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)
	if !slices.ContainsFunc(compCookies, func(c string) bool {
		return strings.Contains(c, public.HostOneTapNonceCookieName+"=;") && strings.Contains(c, "Max-Age=0")
	}) {
		t.Fatalf("CompleteGoogleOneTap did not clear nonce cookie on success: %v", compCookies)
	}

	// 3. CompleteGoogleOneTap STILL clears nonce cookie on error!
	stub.completeOneTapErr = apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity, "invalid token")
	errCtx, errInfo := connect.NewClientContext(t.Context())
	_, err = authCli.CompleteGoogleOneTap(errCtx, &iamv1.CompleteGoogleOneTapRequest{Credential: "bad"})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, public.CodeOAuthInvalidIdentity)
	errCookies := errInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)
	if !slices.ContainsFunc(errCookies, func(c string) bool {
		return strings.Contains(c, public.HostOneTapNonceCookieName+"=;") && strings.Contains(c, "Max-Age=0")
	}) {
		t.Fatalf("CompleteGoogleOneTap did not clear nonce cookie on error: %v", errCookies)
	}

	// 4. VerifyEmailMagicLink forwards token, sets session cookie, and emits no-store.
	mlkCtx, mlkInfo := connect.NewClientContext(t.Context())
	mlkResp, err := authCli.VerifyEmailMagicLink(mlkCtx, &iamv1.VerifyEmailMagicLinkRequest{
		MagicToken:      "mc_mlk_0123456789abcdef0123456789ABCDEF",
		UserDisplayName: "Ada",
	})
	if err != nil {
		t.Fatalf("VerifyEmailMagicLink: %v", err)
	}
	if mlkResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || stub.lastVerifyMagicIn.MagicToken != "mc_mlk_0123456789abcdef0123456789ABCDEF" {
		t.Fatalf("unexpected VerifyEmailMagicLink: resp=%+v in=%+v", mlkResp, stub.lastVerifyMagicIn)
	}
	if mlkInfo.ResponseHeader().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
		t.Fatalf("VerifyEmailMagicLink Cache-Control = %q, want no-store", mlkInfo.ResponseHeader().Get(httpkit.HeaderCacheControl))
	}

	// 5. ListPasskeys maps credential_id, aaguid, and webauthn_user_id to proto response.
	pkCtx, pkInfo := connect.NewClientContext(t.Context())
	pkInfo.RequestHeader().Set("Authorization", "Bearer sess")
	pkResp, err := acctCli.ListPasskeys(pkCtx, &iamv1.ListPasskeysRequest{})
	if err != nil {
		t.Fatalf("ListPasskeys: %v", err)
	}
	if pkResp.GetWebauthnUserId() != "AAAAAAAAAAAAAAAAAAAAAA" || len(pkResp.GetItems()) != 1 ||
		pkResp.GetItems()[0].GetCredentialId() != "Y3JlZC0x" ||
		pkResp.GetItems()[0].GetAaguid() != "08987058-cadc-4b81-b6e1-30de50dcbe96" {
		t.Fatalf("unexpected ListPasskeysResponse: %+v", pkResp)
	}
}

func TestWellKnownEndpointsMountedConditionally(t *testing.T) {
	t.Parallel()

	// 1. All 3 endpoints mounted when WebAuthn + RelatedOrigins + LocalPassword are enabled.
	enabledRouter := httpkit.NewRouter()
	enabledReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	stub := &stubTransportService{}
	transport.New(stub.services(nil), transport.Options{
		FrontendBaseURL:        "https://app.example.com",
		WebAuthnEnabled:        true,
		WebAuthnRelatedOrigins: []string{"https://portal.example.org", "https://login.example.net"},
		LocalPasswordEnabled:   true,
	}).RegisterPublic(enabledReg, enabledRouter)

	// /.well-known/webauthn
	recWA := httptest.NewRecorder()
	enabledRouter.ServeHTTP(recWA, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/.well-known/webauthn", nil))
	if recWA.Code != http.StatusOK || recWA.Header().Get(httpkit.HeaderContentType) != httpkit.MediaTypeJSON || recWA.Header().Get(httpkit.HeaderCacheControl) != "public, max-age=300" {
		t.Fatalf("/.well-known/webauthn status=%d ct=%q cc=%q", recWA.Code, recWA.Header().Get(httpkit.HeaderContentType), recWA.Header().Get(httpkit.HeaderCacheControl))
	}
	var waBody struct {
		Origins []string `json:"origins"`
	}
	if err := json.Unmarshal(recWA.Body.Bytes(), &waBody); err != nil || !slices.Equal(waBody.Origins, []string{"https://portal.example.org", "https://login.example.net"}) {
		t.Fatalf("/.well-known/webauthn body=%q err=%v", recWA.Body.String(), err)
	}

	// /.well-known/passkey-endpoints
	recPK := httptest.NewRecorder()
	enabledRouter.ServeHTTP(recPK, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/.well-known/passkey-endpoints", nil))
	if recPK.Code != http.StatusOK || recPK.Header().Get(httpkit.HeaderContentType) != httpkit.MediaTypeJSON || recPK.Header().Get(httpkit.HeaderCacheControl) != "public, max-age=3600" {
		t.Fatalf("/.well-known/passkey-endpoints status=%d ct=%q cc=%q", recPK.Code, recPK.Header().Get(httpkit.HeaderContentType), recPK.Header().Get(httpkit.HeaderCacheControl))
	}
	var pkBody struct {
		Enroll string `json:"enroll"`
		Manage string `json:"manage"`
	}
	wantPasskeysURL := "https://app.example.com/settings/account#account.security.passkeys"
	if err := json.Unmarshal(recPK.Body.Bytes(), &pkBody); err != nil || pkBody.Enroll != wantPasskeysURL || pkBody.Manage != wantPasskeysURL {
		t.Fatalf("/.well-known/passkey-endpoints body=%q err=%v", recPK.Body.String(), err)
	}

	// /.well-known/change-password
	recPW := httptest.NewRecorder()
	enabledRouter.ServeHTTP(recPW, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/.well-known/change-password", nil))
	wantPWURL := "https://app.example.com/settings/account#account.security.password"
	if recPW.Code != http.StatusFound || recPW.Header().Get("Location") != wantPWURL {
		t.Fatalf("/.well-known/change-password status=%d location=%q want 302 -> %q", recPW.Code, recPW.Header().Get("Location"), wantPWURL)
	}

	// 2. Endpoints are NOT mounted when their feature toggles are disabled.
	disabledRouter := httpkit.NewRouter()
	disabledReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	transport.New(stub.services(nil), transport.Options{
		FrontendBaseURL:      "https://app.example.com",
		WebAuthnEnabled:      false,
		LocalPasswordEnabled: false,
	}).RegisterPublic(disabledReg, disabledRouter)

	for _, p := range []string{"/.well-known/webauthn", "/.well-known/passkey-endpoints", "/.well-known/change-password"} {
		rec := httptest.NewRecorder()
		disabledRouter.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com"+p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("disabled %s status=%d, want 404", p, rec.Code)
		}
	}

	// 3. WebAuthn enabled WITHOUT RelatedOrigins mounts passkey-endpoints but NOT /.well-known/webauthn.
	noRORRouter := httpkit.NewRouter()
	noRORReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	transport.New(stub.services(nil), transport.Options{
		FrontendBaseURL: "https://app.example.com",
		WebAuthnEnabled: true,
	}).RegisterPublic(noRORReg, noRORRouter)
	recNoROR := httptest.NewRecorder()
	noRORRouter.ServeHTTP(recNoROR, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/.well-known/webauthn", nil))
	if recNoROR.Code != http.StatusNotFound {
		t.Fatalf("/.well-known/webauthn without RelatedOrigins status=%d, want 404", recNoROR.Code)
	}
	recHasPK := httptest.NewRecorder()
	noRORRouter.ServeHTTP(recHasPK, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/.well-known/passkey-endpoints", nil))
	if recHasPK.Code != http.StatusOK {
		t.Fatalf("/.well-known/passkey-endpoints status=%d, want 200", recHasPK.Code)
	}
}
