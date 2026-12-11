package transport_test

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/domains/iam/spi"
	"github.com/felinics/memoh/v2/kernel/apperr"
	"github.com/felinics/memoh/v2/kernel/authctx"
	"github.com/felinics/memoh/v2/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/kernel/crypto"
	"github.com/felinics/memoh/v2/kernel/httpkit"
	"github.com/felinics/memoh/v2/kernel/rpckit"
	"github.com/felinics/memoh/v2/kernel/rpckit/rpckittest"
)

func TestTransferTeamOwnershipForbidsPATAndAllowsBrowserSession(t *testing.T) {
	t.Parallel()

	stub := &stubTransportService{}
	h := transport.New(stub.services(nil), transport.Options{})

	teamID := public.NewTeamID()
	ownerID := public.NewUserID()
	targetID := public.NewUserID()
	browserAC := authctxtest.Customer(ownerID.UUID(), teamID.UUID(), public.PermissionsForRole(public.RoleOwner)...)
	browserAC.SessionID = uuid.NewV7().String()
	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer pat":     authctxtest.Machine(ownerID.UUID(), teamID.UUID(), authctx.CredentialPAT, public.PermissionsForRole(public.RoleOwner)...),
			"Bearer browser": browserAC,
		}),
	)

	client := iamv1connect.NewTeamServiceClient(srv.ConnectClient())

	patCtx, patInfo := connect.NewClientContext(t.Context())
	patInfo.RequestHeader().Set("Authorization", "Bearer pat")
	_, err := client.TransferTeamOwnership(patCtx, &iamv1.TransferTeamOwnershipRequest{UserId: targetID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	if stub.transferCalls != 0 {
		t.Fatalf("expected 0 service calls for PAT, got %d", stub.transferCalls)
	}

	browserCtx, browserInfo := connect.NewClientContext(t.Context())
	browserInfo.RequestHeader().Set("Authorization", "Bearer browser")
	resp, err := client.TransferTeamOwnership(browserCtx, &iamv1.TransferTeamOwnershipRequest{UserId: targetID.String()})
	if err != nil || resp.GetMember().GetUserId() != targetID.String() || stub.transferCalls != 1 {
		t.Fatalf("browser TransferTeamOwnership failed: resp=%+v calls=%d err=%v", resp, stub.transferCalls, err)
	}
}

func TestEmailChangeCancelGetIsNonMutatingAndPostCancels(t *testing.T) {
	t.Parallel()

	validToken, _, _, err := crypto.GenerateStructuredToken("mc_ecc", 32)
	if err != nil {
		t.Fatal(err)
	}
	stub := &stubTransportService{}
	h := transport.New(stub.services(nil), transport.Options{
		FrontendBaseURL:    "https://app.example.com",
		EmailChangeEnabled: true,
	})
	srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER))
	noRedirect := &http.Client{
		Transport:     srv.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// 1. GET without token redirects to frontend confirmation page without mutating DB.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+public.EmailChangeCancelPath, nil)
	res, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "https://app.example.com/settings/email-change?status=confirm" || res.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("unexpected fragment-preview GET response: status=%d location=%q", res.StatusCode, res.Header.Get("Location"))
	}
	if stub.cancelCalls != 0 {
		t.Fatalf("GET without token mutated state: cancelCalls=%d", stub.cancelCalls)
	}

	// 2. GET with malformed token returns 400 without mutating DB.
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+public.EmailChangeCancelPath+"?token=bad-token", nil)
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest || stub.cancelCalls != 0 {
		t.Fatalf("GET invalid token status=%d cancelCalls=%d, want 400 and 0", res.StatusCode, stub.cancelCalls)
	}

	// 3. GET with valid token renders HTML POST confirmation form WITHOUT mutating DB.
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+public.EmailChangeCancelPath+"?token="+url.QueryEscape(validToken), nil)
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	body := string(bodyBytes)
	if res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Content-Type"), "text/html") ||
		!strings.Contains(body, `<form method="post"`) || !strings.Contains(body, validToken) {
		t.Fatalf("GET valid token unexpected response: status=%d ct=%q body=%q", res.StatusCode, res.Header.Get("Content-Type"), body)
	}
	if stub.cancelCalls != 0 {
		t.Fatalf("GET with valid token MUST NOT revoke sessions or mutate state: cancelCalls=%d", stub.cancelCalls)
	}

	// 4. POST form-urlencoded executes CancelEmailChange and redirects 303 to canceled result page.
	form := url.Values{"token": {validToken}}.Encode()
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+public.EmailChangeCancelPath, strings.NewReader(form))
	req.Header.Set("Content-Type", httpkit.MediaTypeFormURLEncoded)
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "https://app.example.com/settings/email-change?status=canceled" {
		t.Fatalf("POST form unexpected response: status=%d location=%q", res.StatusCode, res.Header.Get("Location"))
	}
	if stub.cancelCalls != 1 || stub.lastCancelToken != validToken {
		t.Fatalf("POST form did not invoke CancelEmailChange with token: calls=%d token=%q", stub.cancelCalls, stub.lastCancelToken)
	}

	// 5. POST JSON executes CancelEmailChange and returns 200 JSON.
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+public.EmailChangeCancelPath, strings.NewReader(`{"token":"`+validToken+`"}`))
	req.Header.Set("Content-Type", httpkit.MediaTypeJSON)
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var jsonOut map[string]string
	if decErr := json.UnmarshalRead(res.Body, &jsonOut); decErr != nil {
		t.Fatal(decErr)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || jsonOut["status"] != "canceled" || stub.cancelCalls != 2 {
		t.Fatalf("POST JSON unexpected response: status=%d body=%+v calls=%d", res.StatusCode, jsonOut, stub.cancelCalls)
	}

	// 6. POST form with invalid/failing service redirects to ?status=invalid; POST JSON returns error status.
	stub.cancelErr = apperr.FieldError(public.CodeInvalidInput, "invalid email change cancel token", "token", apperr.ViolationInvalidFormat, "invalid email change cancel token")
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+public.EmailChangeCancelPath, strings.NewReader(url.Values{"token": {"bad"}}.Encode()))
	req.Header.Set("Content-Type", httpkit.MediaTypeFormURLEncoded)
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "https://app.example.com/settings/email-change?status=invalid" {
		t.Fatalf("POST invalid form unexpected response: status=%d location=%q", res.StatusCode, res.Header.Get("Location"))
	}

	req, _ = http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+public.EmailChangeCancelPath, strings.NewReader(`{"token":"bad"}`))
	req.Header.Set("Content-Type", httpkit.MediaTypeJSON)
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST invalid JSON status = %d, want 400", res.StatusCode)
	}
}

func TestDynamicSPIOAuthRoutesAndMFATicketCookieFallback(t *testing.T) {
	t.Parallel()

	mfaTicket, _, _, err := crypto.GenerateStructuredToken("mc_mfa", 32)
	if err != nil {
		t.Fatal(err)
	}
	user := public.User{ID: public.NewUserID(), Email: "mfa@example.com"}
	sessionToken := strings.Repeat("M", public.SessionTokenLength)

	providers, err := iamspi.NewIdentityProviderRegistry(
		&iamtest.StubIdentityProvider{
			ProviderName:  "custom_oidc",
			IdentityPlane: iamspi.IdentityPlaneCustomer,
			Method:        http.MethodGet,
			AuthEmail:     true,
			AutoLink:      true,
			Origins:       []string{"https://idp.example.test"},
		},
		&iamtest.StubIdentityProvider{
			ProviderName:  "form_post_idp",
			IdentityPlane: iamspi.IdentityPlaneCustomer,
			Method:        http.MethodPost,
			CrossSitePost: true,
			AuthEmail:     true,
			AutoLink:      true,
			Origins:       []string{"https://form.example.test"},
			HintsFn: func(params map[string]string) map[string]string {
				return map[string]string{iamspi.CallbackHintDisplayName: params["profile_name"]}
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name           string
		tls            bool
		wantCookieName string
	}{
		{"https_host_cookie", true, public.HostMFATicketCookieName},
		{"local_http_cookie", false, public.LocalMFATicketCookieName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubTransportService{
				oauthResult: public.OAuthLogin{
					LoginResult: public.LoginResult{
						Outcome:    public.AuthOutcomeMFARequired,
						MFATicket:  mfaTicket,
						MFAMethods: []string{"totp", "passkey"},
					},
				},
				loginResult: public.LoginResult{
					Outcome:      public.AuthOutcomeAuthenticated,
					User:         user,
					Session:      public.Session{ID: uuid.NewV7(), ExpiresAt: time.Now().UTC().Add(time.Hour)},
					SessionToken: sessionToken,
				},
			}
			h := transport.New(stub.services(providers), transport.Options{
				FrontendBaseURL: "https://app.example.com",
				MFATicketTTL:    5 * time.Minute,
			})

			edgeCfg := httpkit.DefaultEdgeConfig()
			edgeCfg.AllowLocalPlainHTTP = !tc.tls
			srvOpts := []rpckittest.Option{
				rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
				rpckittest.WithEdgeConfig(edgeCfg),
			}
			if tc.tls {
				srvOpts = append(srvOpts, rpckittest.WithTLS())
			}
			srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, srvOpts...)

			noRedirect := &http.Client{
				Transport:     srv.Client().Transport,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}

			// 1. GET SPI provider redirects to /login/mfa?methods=totp%2Cpasskey with HttpOnly MFA ticket cookie.
			cbReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+transport.CustomerOAuthPath+"/custom_oidc/callback?state=st&code=cd", nil)
			cbRes, cbErr := noRedirect.Do(cbReq)
			if cbErr != nil {
				t.Fatal(cbErr)
			}
			_ = cbRes.Body.Close()

			if cbRes.StatusCode != http.StatusSeeOther {
				t.Fatalf("callback status = %d, want 303", cbRes.StatusCode)
			}
			loc, parseErr := url.Parse(cbRes.Header.Get("Location"))
			if parseErr != nil || loc.Path != "/login/mfa" || loc.Query().Get("methods") != "totp,passkey" || strings.Contains(loc.RawQuery, mfaTicket) {
				t.Fatalf("unexpected OAuth MFA redirect: %q", cbRes.Header.Get("Location"))
			}

			var mfaCookie *http.Cookie
			for _, c := range cbRes.Cookies() {
				if c.Name == tc.wantCookieName {
					mfaCookie = c
					break
				}
			}
			if mfaCookie == nil || mfaCookie.Value != mfaTicket || !mfaCookie.HttpOnly ||
				mfaCookie.Secure != tc.tls || mfaCookie.SameSite != http.SameSiteLaxMode ||
				mfaCookie.Path != "/" || mfaCookie.MaxAge != 300 {
				t.Fatalf("unexpected MFA ticket cookie: %+v", mfaCookie)
			}

			// 2. Cross-site form_post SPI provider extracts DisplayName hint polymorphically without vendor branching.
			formBody := url.Values{"state": {"st2"}, "code": {"cd2"}, "profile_name": {"Grace Hopper"}}.Encode()
			postReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+transport.CustomerOAuthPath+"/form_post_idp/callback", strings.NewReader(formBody))
			postReq.Header.Set("Content-Type", httpkit.MediaTypeFormURLEncoded)
			postReq.Header.Set("Origin", "https://form.example.test")
			postRes, postErr := noRedirect.Do(postReq)
			if postErr != nil {
				t.Fatal(postErr)
			}
			_ = postRes.Body.Close()
			if postRes.StatusCode != http.StatusSeeOther || stub.lastOAuthIn.Provider != "form_post_idp" || stub.lastOAuthIn.DisplayName != "Grace Hopper" {
				t.Fatalf("form_post SPI callback failed: status=%d input=%+v", postRes.StatusCode, stub.lastOAuthIn)
			}

			// Mount raw ConnectRPC router (without EdgeMiddleware Cookie scrubbing) to test raw Cookie header fallback + Set-Cookie clearing.
			rawReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
			rawRouter := httpkit.NewRouter()
			h.RegisterPublic(rawReg, rawRouter)
			rawSrv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r = r.WithContext(httpkit.WithRequestMeta(r.Context(), httpkit.RequestMeta{LocalPlainHTTP: !tc.tls}))
				rawRouter.ServeHTTP(w, r)
			}))
			rawSrv.Start()
			authClient := iamv1connect.NewAuthServiceClient(rpckit.NewClient(rawSrv.Client(), rawSrv.URL))

			// 3. VerifyMFAChallenge reads ticket from CeremonyCookie context fallback without panicking outside connect.Server.
			ctx := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{LocalPlainHTTP: !tc.tls})
			ctx = httpkit.WithCeremonyCookies(ctx, map[string]string{tc.wantCookieName: mfaTicket})
			if _, verifyErr := h.Auth.VerifyMFAChallenge(ctx, &iamv1.VerifyMFAChallengeRequest{TotpCode: "123456"}); verifyErr != nil || stub.lastMFATicket != mfaTicket {
				t.Fatalf("VerifyMFAChallenge cookie fallback failed: ticket=%q err=%v", stub.lastMFATicket, verifyErr)
			}

			// 4. VerifyMFAChallenge also reads ticket from raw Cookie header via connect.Server and clears cookie on consume.
			stub.lastMFATicket = ""
			hdrCtx, hdrInfo := connect.NewClientContext(t.Context())
			hdrInfo.RequestHeader().Set(httpkit.HeaderCookie, tc.wantCookieName+"="+mfaTicket)
			if _, hdrErr := authClient.VerifyMFAChallenge(hdrCtx, &iamv1.VerifyMFAChallengeRequest{TotpCode: "123456"}); hdrErr != nil || stub.lastMFATicket != mfaTicket {
				t.Fatalf("VerifyMFAChallenge raw Cookie header fallback failed: ticket=%q err=%v", stub.lastMFATicket, hdrErr)
			}
			cleared := (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: hdrInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies()
			var clearedMFA bool
			for _, c := range cleared {
				if c.Name == tc.wantCookieName && c.Value == "" && c.MaxAge == -1 {
					clearedMFA = true
				}
			}
			if !clearedMFA {
				t.Fatalf("VerifyMFAChallenge did not clear MFA ticket cookie on consume: %+v", cleared)
			}

			// 5. Explicit request body mfa_ticket continues to work for API callers without emitting MFA cookie.
			stub.lastMFATicket = ""
			bodyCtx, bodyInfo := connect.NewClientContext(t.Context())
			if _, bodyErr := authClient.VerifyMFAChallenge(bodyCtx, &iamv1.VerifyMFAChallengeRequest{
				MfaTicket: mfaTicket, TotpCode: "123456",
			}); bodyErr != nil || stub.lastMFATicket != mfaTicket {
				t.Fatalf("VerifyMFAChallenge explicit body failed: ticket=%q err=%v", stub.lastMFATicket, bodyErr)
			}
			for _, c := range (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: bodyInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies() {
				if c.Name == tc.wantCookieName {
					t.Fatalf("explicit body VerifyMFAChallenge unexpectedly emitted MFA cookie header: %+v", c)
				}
			}

			// 6. BeginPasskeyMFAChallenge & FinishPasskeyMFAChallenge honor both CeremonyCookie fallback and raw Cookie header clearing.
			if _, bpErr := h.Auth.BeginPasskeyMFAChallenge(ctx, &iamv1.BeginPasskeyMFAChallengeRequest{}); bpErr != nil || stub.lastPasskeyMFATk != mfaTicket {
				t.Fatalf("BeginPasskeyMFAChallenge cookie fallback failed: ticket=%q err=%v", stub.lastPasskeyMFATk, bpErr)
			}
			stub.lastPasskeyMFATk = ""
			fpCtx, fpInfo := connect.NewClientContext(t.Context())
			fpInfo.RequestHeader().Set(httpkit.HeaderCookie, tc.wantCookieName+"="+mfaTicket)
			if _, fpErr := authClient.FinishPasskeyMFAChallenge(fpCtx, &iamv1.FinishPasskeyMFAChallengeRequest{
				ChallengeId: uuid.NewV4().String(), AssertionJson: `{}`,
			}); fpErr != nil || stub.lastPasskeyMFATk != mfaTicket {
				t.Fatalf("FinishPasskeyMFAChallenge cookie fallback failed: ticket=%q err=%v", stub.lastPasskeyMFATk, fpErr)
			}
			var clearedPasskeyMFA bool
			for _, c := range (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: fpInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies() {
				if c.Name == tc.wantCookieName && c.Value == "" && c.MaxAge == -1 {
					clearedPasskeyMFA = true
				}
			}
			if !clearedPasskeyMFA {
				t.Fatalf("FinishPasskeyMFAChallenge did not clear MFA ticket cookie on consume")
			}
		})
	}
}

func TestCustomerFormPostMaxBodyBytesAndRestrictedSignupRedirect(t *testing.T) {
	t.Parallel()

	providers, err := iamspi.NewIdentityProviderRegistry(
		&iamtest.StubIdentityProvider{
			ProviderName:  "form_post_customer",
			IdentityPlane: iamspi.IdentityPlaneCustomer,
			Method:        http.MethodPost,
			CrossSitePost: true,
			AuthEmail:     true,
			AutoLink:      true,
			Origins:       []string{"https://cust-form.example.test"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	stub := &stubTransportService{
		oauthResult: public.OAuthLogin{
			LoginResult: public.LoginResult{Outcome: public.AuthOutcomeInviteRequired},
		},
	}
	h := transport.New(stub.services(providers), transport.Options{
		FrontendBaseURL:      "https://app.example.com",
		RestrictedSignupPath: "/waitlist",
	})
	pubSrv := rpckittest.NewEdgeServer(t, h.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER), rpckittest.WithTLS())
	noRedirectPub := &http.Client{
		Transport:     pubSrv.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// 1. Restricted signup outcome redirects to RestrictedSignupPath.
	validReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, pubSrv.URL()+transport.CustomerOAuthPath+"/form_post_customer/callback", strings.NewReader("state=st&code=cd"))
	validReq.Header.Set("Content-Type", httpkit.MediaTypeFormURLEncoded)
	validReq.Header.Set("Origin", "https://cust-form.example.test")
	validRes, err := noRedirectPub.Do(validReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = validRes.Body.Close()
	if validRes.StatusCode != http.StatusSeeOther || validRes.Header.Get("Location") != "https://app.example.com/waitlist?outcome=INVITE_REQUIRED" {
		t.Fatalf("unexpected restricted signup redirect: status=%d location=%q", validRes.StatusCode, validRes.Header.Get("Location"))
	}

	// 2. RedirectSpec.MaxBodyBytes natively enforces the 32 KiB cap and returns HTTP 413.
	oversized := "state=st&code=" + strings.Repeat("A", 33<<10)
	custBigReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, pubSrv.URL()+transport.CustomerOAuthPath+"/form_post_customer/callback", strings.NewReader(oversized))
	custBigReq.Header.Set("Content-Type", httpkit.MediaTypeFormURLEncoded)
	custBigReq.Header.Set("Origin", "https://cust-form.example.test")
	custBigRes, err := noRedirectPub.Do(custBigReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = custBigRes.Body.Close()
	if custBigRes.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized customer POST callback status = %d, want 413", custBigRes.StatusCode)
	}
}
