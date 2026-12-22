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
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestTransferTenantOwnershipForbidsPATAndAllowsBrowserSession(t *testing.T) {
	t.Parallel()

	stub := &stubTransportService{}
	h := transport.New(stub.services(nil), transport.Options{})

	tenantID := public.NewTenantID()
	ownerID := public.NewUserID()
	targetID := public.NewUserID()
	browserAC := authctxtest.Customer(ownerID.UUID(), tenantID.UUID(), public.PermissionsForRole(public.RoleOwner)...)
	browserAC.SessionID = public.NewSessionID().String()
	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer pat":     authctxtest.Machine(ownerID.UUID(), tenantID.UUID(), authctx.CredentialPAT, public.PermissionsForRole(public.RoleOwner)...),
			"Bearer browser": browserAC,
		}),
	)

	client := iamv1connect.NewTenantServiceClient(srv.ConnectClient())

	patCtx, patInfo := connect.NewClientContext(t.Context())
	patInfo.RequestHeader().Set("Authorization", "Bearer pat")
	_, err := client.TransferTenantOwnership(patCtx, &iamv1.TransferTenantOwnershipRequest{UserId: targetID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	if stub.transferCalls != 0 {
		t.Fatalf("expected 0 service calls for PAT, got %d", stub.transferCalls)
	}

	browserCtx, browserInfo := connect.NewClientContext(t.Context())
	browserInfo.RequestHeader().Set("Authorization", "Bearer browser")
	resp, err := client.TransferTenantOwnership(browserCtx, &iamv1.TransferTenantOwnershipRequest{UserId: targetID.String()})
	if err != nil || resp.GetMember().GetUserId() != targetID.String() || stub.transferCalls != 1 {
		t.Fatalf("browser TransferTenantOwnership failed: resp=%+v calls=%d err=%v", resp, stub.transferCalls, err)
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
				ChallengeId: public.NewChallengeID().String(), AssertionJson: `{}`,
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

			// 7. Password and Email-OTP MFA_REQUIRED responses also set the HttpOnly MFA ticket cookie.
			savedLogin := stub.loginResult
			stub.loginResult = public.LoginResult{
				Outcome:    public.AuthOutcomeMFARequired,
				MFATicket:  mfaTicket,
				MFAMethods: []string{"totp", "recovery_code"},
			}
			for _, label := range []string{"password", "email_otp"} {
				mfaCtx, mfaInfo := connect.NewClientContext(t.Context())
				var callErr error
				if label == "password" {
					_, callErr = authClient.LoginWithPassword(mfaCtx, &iamv1.LoginWithPasswordRequest{Email: "ada@example.com", Password: "secret"})
				} else {
					_, callErr = authClient.VerifyEmailOTP(mfaCtx, &iamv1.VerifyEmailOTPRequest{Email: "ada@example.com", ChallengeId: public.NewChallengeID().String(), Code: "123456"})
				}
				if callErr != nil {
					t.Fatalf("%s MFA_REQUIRED failed: %v", label, callErr)
				}
				var gotCookie *http.Cookie
				for _, c := range (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: mfaInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies() {
					if c.Name == tc.wantCookieName {
						gotCookie = c
					}
				}
				if gotCookie == nil || gotCookie.Value != mfaTicket || !gotCookie.HttpOnly || gotCookie.Secure != tc.tls {
					t.Fatalf("%s MFA_REQUIRED missing expected MFA cookie: %+v", label, gotCookie)
				}
			}
			stub.loginResult = savedLogin
			stub.loginResult.UsedRecoveryCode = true
			stub.loginResult.RecoveryCodesRemaining = 2

			// 8. CodeMFAInvalid preserves the MFA cookie for retries; terminal CodeMFAExpired clears it.
			stub.verifyMFAErr = apperr.New(apperr.KindUnauthenticated, public.CodeMFAInvalid, "wrong code")
			invCtx, invInfo := connect.NewClientContext(t.Context())
			invInfo.RequestHeader().Set(httpkit.HeaderCookie, tc.wantCookieName+"="+mfaTicket)
			if _, invErr := authClient.VerifyMFAChallenge(invCtx, &iamv1.VerifyMFAChallengeRequest{TotpCode: "000000"}); invErr == nil {
				t.Fatal("expected VerifyMFAChallenge to fail on CodeMFAInvalid")
			}
			for _, c := range (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: invInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies() {
				if c.Name == tc.wantCookieName {
					t.Fatalf("CodeMFAInvalid must keep MFA ticket cookie for retries, got %+v", c)
				}
			}

			stub.verifyMFAErr = apperr.New(apperr.KindUnauthenticated, public.CodeMFAExpired, "expired ticket")
			expCtx, expInfo := connect.NewClientContext(t.Context())
			expInfo.RequestHeader().Set(httpkit.HeaderCookie, tc.wantCookieName+"="+mfaTicket)
			if _, expErr := authClient.VerifyMFAChallenge(expCtx, &iamv1.VerifyMFAChallengeRequest{TotpCode: "123456"}); expErr == nil {
				t.Fatal("expected VerifyMFAChallenge to fail on CodeMFAExpired")
			}
			var clearedOnExpired bool
			for _, c := range (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: expInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies() {
				if c.Name == tc.wantCookieName && c.Value == "" && c.MaxAge == -1 {
					clearedOnExpired = true
				}
			}
			if !clearedOnExpired {
				t.Fatal("CodeMFAExpired did not clear the dead MFA ticket cookie")
			}
			stub.verifyMFAErr = nil

			// 9. Recovery-code MFA completion returns recovery_codes_remaining and used_recovery_code.
			recCtx, recInfo := connect.NewClientContext(t.Context())
			recInfo.RequestHeader().Set(httpkit.HeaderCookie, tc.wantCookieName+"="+mfaTicket)
			recResp, recErr := authClient.VerifyMFAChallenge(recCtx, &iamv1.VerifyMFAChallengeRequest{RecoveryCode: "AAAA-BBBB"})
			if recErr != nil || !recResp.GetUsedRecoveryCode() || recResp.GetRecoveryCodesRemaining() != 2 {
				t.Fatalf("VerifyMFAChallenge recovery metadata = (%+v, %v), want used=true remaining=2", recResp, recErr)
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

func TestSignupCeremonyCookiesRedirectAndRetryablePreservation(t *testing.T) {
	t.Parallel()

	rawTicket, _, _, err := crypto.GenerateStructuredToken(public.SignupTicketTokenPrefix, 32)
	if err != nil {
		t.Fatal(err)
	}
	sessionTok, err := crypto.RandomBase62(public.SessionTokenLength)
	if err != nil {
		t.Fatal(err)
	}
	providers, err := iamspi.NewIdentityProviderRegistry(&iamtest.StubIdentityProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		Method:        http.MethodGet,
		AuthEmail:     true,
		AutoLink:      true,
		Origins:       []string{"https://accounts.google.com"},
	})
	if err != nil {
		t.Fatal(err)
	}

	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	stub := &stubTransportService{
		loginResult: public.LoginResult{
			Outcome:      public.AuthOutcomeSignupRequired,
			SignupTicket: rawTicket,
		},
		oauthResult: public.OAuthLogin{
			LoginResult: public.LoginResult{
				Outcome:      public.AuthOutcomeSignupRequired,
				SignupTicket: rawTicket,
			},
		},
		pendingSignup: public.PendingSignup{
			Email:      "signup@example.com",
			AuthMethod: "EMAIL_OTP",
			TenantMode: public.SignupTenantModeCreatePersonal,
			ReturnTo:   "/dashboard",
			RequiredLegalDocuments: []public.LegalDocument{
				{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
			},
			ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
		},
		completeSignupRes: public.CompleteSignupResult{
			LoginResult: public.LoginResult{
				Outcome:      public.AuthOutcomeAuthenticated,
				User:         public.User{ID: userID, Email: "signup@example.com", DisplayName: "Signup User", Status: public.UserActive},
				Tenants:      []public.Membership{{Tenant: public.Tenant{ID: tenantID, Slug: "personal", DisplayName: "Personal", Status: public.TenantActive}, Member: public.TenantMember{TenantID: tenantID, UserID: userID, Role: public.RoleOwner}}},
				Session:      public.Session{ID: uuid.NewV7(), UserID: userID, ExpiresAt: time.Now().UTC().Add(time.Hour)},
				SessionToken: sessionTok,
			},
			ReturnTo: "/dashboard",
		},
	}

	h := transport.New(stub.services(providers), transport.Options{
		FrontendBaseURL:    "https://app.example.com",
		SignupCompletePath: "/signup/complete",
		SignupTicketTTL:    15 * time.Minute,
	})
	srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER), rpckittest.WithTLS())
	noRedirect := &http.Client{
		Transport:     srv.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// 1. OAuth callback redirects 303 to /signup/complete with zero query params/PII and sets HttpOnly __Host-memoh_signup_ticket.
	cbReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+transport.CustomerOAuthPath+"/google/callback?state=st&code=cd", nil)
	cbRes, err := noRedirect.Do(cbReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = cbRes.Body.Close()
	if cbRes.StatusCode != http.StatusSeeOther || cbRes.Header.Get("Location") != "https://app.example.com/signup/complete" {
		t.Fatalf("unexpected OAuth signup redirect: status=%d location=%q", cbRes.StatusCode, cbRes.Header.Get("Location"))
	}
	var signupCookie *http.Cookie
	for _, c := range cbRes.Cookies() {
		if c.Name == public.HostSignupTicketCookieName {
			signupCookie = c
		}
	}
	if signupCookie == nil || !signupCookie.HttpOnly || !signupCookie.Secure || signupCookie.Path != "/" || signupCookie.SameSite != http.SameSiteLaxMode || signupCookie.Value != rawTicket {
		t.Fatalf("unexpected OAuth signup cookie: %+v", signupCookie)
	}

	// 2. VerifyEmailOTP sets HttpOnly cookie and Cache-Control: no-store on AUTH_OUTCOME_SIGNUP_REQUIRED.
	authClient := iamv1connect.NewAuthServiceClient(srv.ConnectClient())
	otpCtx, otpInfo := connect.NewClientContext(t.Context())
	otpResp, err := authClient.VerifyEmailOTP(otpCtx, &iamv1.VerifyEmailOTPRequest{
		ChallengeId: public.NewChallengeID().String(),
		Email:       "signup@example.com",
		Code:        "123456",
	})
	if err != nil {
		t.Fatalf("VerifyEmailOTP: %v", err)
	}
	if otpResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_SIGNUP_REQUIRED {
		t.Fatalf("VerifyEmailOTP outcome = %v, want SIGNUP_REQUIRED", otpResp.GetOutcome())
	}
	if cc := otpInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("VerifyEmailOTP Cache-Control = %q, want no-store", cc)
	}
	if !strings.Contains(strings.Join(otpInfo.ResponseHeader().Values(httpkit.HeaderSetCookie), ";"), public.HostSignupTicketCookieName+"="+rawTicket) {
		t.Fatalf("VerifyEmailOTP missing signup ticket Set-Cookie: %v", otpInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}

	// Mount raw ConnectRPC router (without EdgeMiddleware Cookie scrubbing) so steps 3-5
	// exercise raw Cookie header extraction + Set-Cookie / Cache-Control headers end-to-end.
	rawReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	rawRouter := httpkit.NewRouter()
	h.RegisterPublic(rawReg, rawRouter)
	rawSrv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(httpkit.WithRequestMeta(r.Context(), httpkit.RequestMeta{LocalPlainHTTP: false}))
		rawRouter.ServeHTTP(w, r)
	}))
	rawSrv.Start()
	rawAuthClient := iamv1connect.NewAuthServiceClient(rpckit.NewClient(rawSrv.Client(), rawSrv.URL))

	// Direct CeremonyCookie context delivery also reaches AuthHandler without raw Cookie header.
	ctxCeremony := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{LocalPlainHTTP: false})
	ctxCeremony = httpkit.WithCeremonyCookies(ctxCeremony, map[string]string{public.HostSignupTicketCookieName: rawTicket})
	if _, err = h.Auth.GetPendingSignup(ctxCeremony, &iamv1.GetPendingSignupRequest{}); err != nil || stub.lastSignupTicket != rawTicket {
		t.Fatalf("GetPendingSignup CeremonyCookie fallback: ticket=%q err=%v", stub.lastSignupTicket, err)
	}

	assertSignupCeremonyPendingAndCancel(t, rawAuthClient, stub, rawTicket)
	assertSignupCeremonyCompleteOutcomes(t, rawAuthClient, stub, rawTicket, sessionTok)
}

func assertSignupCeremonyPendingAndCancel(
	t *testing.T,
	authClient iamv1connect.AuthServiceClient,
	stub *stubTransportService,
	rawTicket string,
) {
	t.Helper()
	cookieHeader := public.HostSignupTicketCookieName + "=" + rawTicket

	// 3a. GetPendingSignup extracts ticket from cookie and emits Cache-Control: no-store.
	stub.lastSignupTicket = ""
	stub.pendingSignupErr = nil
	ctxOK, infoOK := connect.NewClientContext(t.Context())
	infoOK.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	resp, err := authClient.GetPendingSignup(ctxOK, &iamv1.GetPendingSignupRequest{})
	if err != nil || stub.lastSignupTicket != rawTicket || resp.GetPendingSignup().GetEmail() != "signup@example.com" {
		t.Fatalf("GetPendingSignup ok: ticket=%q resp=%+v err=%v", stub.lastSignupTicket, resp, err)
	}
	if cc := infoOK.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("GetPendingSignup ok Cache-Control = %q, want no-store", cc)
	}

	// 3b. Duplicate raw Cookie header is rejected (empty ticket passed to service).
	stub.lastSignupTicket = "sentinel"
	ctxDup, ctxDupInfo := connect.NewClientContext(t.Context())
	ctxDupInfo.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader+"; "+cookieHeader)
	if _, err = authClient.GetPendingSignup(ctxDup, &iamv1.GetPendingSignupRequest{}); err != nil {
		t.Fatalf("GetPendingSignup duplicate cookie call: %v", err)
	}
	if stub.lastSignupTicket != "" {
		t.Fatalf("duplicate raw signup cookie must resolve empty ticket, got %q", stub.lastSignupTicket)
	}

	// 3c. GetPendingSignup preserves cookie on retryable rate-limit error while still setting Cache-Control: no-store.
	stub.lastSignupTicket = ""
	stub.pendingSignupErr = apperr.New(apperr.KindRateLimited, public.CodeRateLimited, "slow down")
	ctxRL, infoRL := connect.NewClientContext(t.Context())
	infoRL.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	_, err = authClient.GetPendingSignup(ctxRL, &iamv1.GetPendingSignupRequest{})
	rpckittest.RequireCode(t, err, connect.CodeResourceExhausted, public.CodeRateLimited)
	if stub.lastSignupTicket != rawTicket {
		t.Fatalf("GetPendingSignup rate-limited ticket = %q, want %q", stub.lastSignupTicket, rawTicket)
	}
	if cc := infoRL.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("GetPendingSignup rate-limited Cache-Control = %q, want no-store", cc)
	}
	if len(infoRL.ResponseHeader().Values(httpkit.HeaderSetCookie)) != 0 {
		t.Fatalf("GetPendingSignup rate-limited must NOT clear signup cookie: %v", infoRL.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}

	// 3d. GetPendingSignup clears cookie and emits Cache-Control: no-store on iam.signup_ticket_invalid.
	stub.lastSignupTicket = ""
	stub.pendingSignupErr = apperr.New(apperr.KindPermissionDenied, public.CodeSignupTicketInvalid, "invalid")
	ctxInv, infoInv := connect.NewClientContext(t.Context())
	infoInv.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	_, err = authClient.GetPendingSignup(ctxInv, &iamv1.GetPendingSignupRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, public.CodeSignupTicketInvalid)
	if stub.lastSignupTicket != rawTicket {
		t.Fatalf("GetPendingSignup invalid ticket = %q, want %q", stub.lastSignupTicket, rawTicket)
	}
	if cc := infoInv.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("GetPendingSignup invalid Cache-Control = %q, want no-store", cc)
	}
	if !strings.Contains(strings.Join(infoInv.ResponseHeader().Values(httpkit.HeaderSetCookie), ";"), public.HostSignupTicketCookieName+"=;") {
		t.Fatalf("GetPendingSignup invalid must clear signup cookie: %v", infoInv.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}
	stub.pendingSignupErr = nil

	// 5a. CancelPendingSignup extracts ticket, sets Cache-Control: no-store, and clears signup cookie.
	stub.cancelSignupTicket = ""
	stub.cancelSignupCalls = 0
	stub.cancelSignupErr = nil
	ctxCancel, infoCancel := connect.NewClientContext(t.Context())
	infoCancel.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	if _, err = authClient.CancelPendingSignup(ctxCancel, &iamv1.CancelPendingSignupRequest{}); err != nil {
		t.Fatalf("CancelPendingSignup: %v", err)
	}
	if stub.cancelSignupCalls != 1 || stub.cancelSignupTicket != rawTicket {
		t.Fatalf("CancelPendingSignup calls=%d ticket=%q, want 1 / %q", stub.cancelSignupCalls, stub.cancelSignupTicket, rawTicket)
	}
	if cc := infoCancel.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("CancelPendingSignup ok Cache-Control = %q, want no-store", cc)
	}
	if !strings.Contains(strings.Join(infoCancel.ResponseHeader().Values(httpkit.HeaderSetCookie), ";"), public.HostSignupTicketCookieName+"=;") {
		t.Fatalf("CancelPendingSignup must clear signup cookie: %v", infoCancel.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}

	// 5b. CancelPendingSignup still emits Cache-Control: no-store on backend error.
	stub.cancelSignupErr = apperr.New(apperr.KindDependency, public.CodeStoreFailed, "store down")
	ctxCancelErr, infoCancelErr := connect.NewClientContext(t.Context())
	infoCancelErr.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	_, err = authClient.CancelPendingSignup(ctxCancelErr, &iamv1.CancelPendingSignupRequest{})
	rpckittest.RequireCode(t, err, connect.CodeUnavailable, public.CodeStoreFailed)
	if cc := infoCancelErr.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("CancelPendingSignup error Cache-Control = %q, want no-store", cc)
	}
	stub.cancelSignupErr = nil
}

func assertSignupCeremonyCompleteOutcomes(
	t *testing.T,
	authClient iamv1connect.AuthServiceClient,
	stub *stubTransportService,
	rawTicket, sessionTok string,
) {
	t.Helper()
	cookieHeader := public.HostSignupTicketCookieName + "=" + rawTicket

	// 4a. CompleteSignup preserves cookie on pre-GetDel retryable iam.legal_acceptance_required and sets Cache-Control: no-store.
	stub.lastCompleteSignup = public.CompleteSignupInput{}
	stub.completeSignupConsumed = false
	stub.completeSignupErr = apperr.FieldError(public.CodeLegalAcceptanceRequired, "accept legal docs", "accepted_agreements", apperr.ViolationRequired, "required")
	ctxRetry, infoRetry := connect.NewClientContext(t.Context())
	infoRetry.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	_, err := authClient.CompleteSignup(ctxRetry, &iamv1.CompleteSignupRequest{})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeLegalAcceptanceRequired)
	if stub.lastCompleteSignup.SignupTicket != rawTicket {
		t.Fatalf("CompleteSignup retryable ticket = %q, want %q", stub.lastCompleteSignup.SignupTicket, rawTicket)
	}
	if cc := infoRetry.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("CompleteSignup retryable Cache-Control = %q, want no-store", cc)
	}
	if len(infoRetry.ResponseHeader().Values(httpkit.HeaderSetCookie)) != 0 {
		t.Fatalf("pre-GetDel retryable failure must NOT clear signup ticket cookie: %v", infoRetry.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}

	// 4b. CompleteSignup clears cookie on ANY post-GetDel terminal error (even non-allowlisted codes) so no dead cookie remains.
	stub.lastCompleteSignup = public.CompleteSignupInput{}
	stub.completeSignupConsumed = true
	stub.completeSignupErr = apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "admission rejected")
	ctxConsumedErr, infoConsumedErr := connect.NewClientContext(t.Context())
	infoConsumedErr.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	_, err = authClient.CompleteSignup(ctxConsumedErr, &iamv1.CompleteSignupRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, public.CodeTenantForbidden)
	if stub.lastCompleteSignup.SignupTicket != rawTicket {
		t.Fatalf("CompleteSignup consumed error ticket = %q, want %q", stub.lastCompleteSignup.SignupTicket, rawTicket)
	}
	if cc := infoConsumedErr.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("CompleteSignup consumed error Cache-Control = %q, want no-store", cc)
	}
	if !strings.Contains(strings.Join(infoConsumedErr.ResponseHeader().Values(httpkit.HeaderSetCookie), ";"), public.HostSignupTicketCookieName+"=;") {
		t.Fatalf("post-GetDel terminal error must clear signup ticket cookie: %v", infoConsumedErr.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}

	// 4c. CompleteSignup clears signup cookie on pre-GetDel iam.signup_ticket_invalid and sets Cache-Control: no-store.
	stub.lastCompleteSignup = public.CompleteSignupInput{}
	stub.completeSignupConsumed = false
	stub.completeSignupErr = apperr.New(apperr.KindPermissionDenied, public.CodeSignupTicketInvalid, "invalid")
	ctxTerm, infoTerm := connect.NewClientContext(t.Context())
	infoTerm.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	_, err = authClient.CompleteSignup(ctxTerm, &iamv1.CompleteSignupRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, public.CodeSignupTicketInvalid)
	if stub.lastCompleteSignup.SignupTicket != rawTicket {
		t.Fatalf("CompleteSignup invalid ticket = %q, want %q", stub.lastCompleteSignup.SignupTicket, rawTicket)
	}
	if cc := infoTerm.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("CompleteSignup invalid Cache-Control = %q, want no-store", cc)
	}
	if !strings.Contains(strings.Join(infoTerm.ResponseHeader().Values(httpkit.HeaderSetCookie), ";"), "Max-Age=0") {
		t.Fatalf("terminal signup error must clear signup ticket cookie: %v", infoTerm.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}

	// 4d. CompleteSignup clears signup cookie, sets session cookie, and sets Cache-Control: no-store on success.
	stub.lastCompleteSignup = public.CompleteSignupInput{}
	stub.completeSignupErr = nil
	ctxOK, infoOK := connect.NewClientContext(t.Context())
	infoOK.RequestHeader().Set(httpkit.HeaderCookie, cookieHeader)
	compResp, err := authClient.CompleteSignup(ctxOK, &iamv1.CompleteSignupRequest{
		AcceptedAgreements: []*iamv1.AcceptedLegalDocument{{Type: "terms_of_service", Version: "2026-12-01"}},
	})
	if err != nil {
		t.Fatalf("CompleteSignup success: %v", err)
	}
	if stub.lastCompleteSignup.SignupTicket != rawTicket {
		t.Fatalf("CompleteSignup success ticket = %q, want %q", stub.lastCompleteSignup.SignupTicket, rawTicket)
	}
	if compResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || compResp.GetReturnTo() != "/dashboard" {
		t.Fatalf("unexpected CompleteSignup response: %+v", compResp)
	}
	if cc := infoOK.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("CompleteSignup success Cache-Control = %q, want no-store", cc)
	}
	joinedCookies := strings.Join(infoOK.ResponseHeader().Values(httpkit.HeaderSetCookie), "\n")
	if !strings.Contains(joinedCookies, public.HostSessionCookieName+"="+sessionTok) || !strings.Contains(joinedCookies, public.HostSignupTicketCookieName+"=;") {
		t.Fatalf("expected session Set-Cookie + cleared signup cookie, got: %s", joinedCookies)
	}
}

func TestCustomerOAuthPreservesReturnToAcrossIntermediateOutcomes(t *testing.T) {
	t.Parallel()

	mfaTicket, _, _, err := crypto.GenerateStructuredToken("mc_mfa", 32)
	if err != nil {
		t.Fatal(err)
	}
	providers, err := iamspi.NewIdentityProviderRegistry(&iamtest.StubIdentityProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		Method:        http.MethodGet,
		AuthEmail:     true,
		AutoLink:      true,
		Origins:       []string{"https://accounts.google.com"},
	})
	if err != nil {
		t.Fatal(err)
	}

	const deepReturnTo = "/settings/team?modal=invite&team_id=tnt_0195#team.members"

	cases := []struct {
		name             string
		restrictedPath   string
		oauthResult      public.OAuthLogin
		wantPath         string
		wantQueryKey     string
		wantQueryVal     string
		wantReturnTo     string
		wantNoQueryParam bool
	}{
		{
			name: "mfa_required_preserves_return_to",
			oauthResult: public.OAuthLogin{
				LoginResult: public.LoginResult{
					Outcome:    public.AuthOutcomeMFARequired,
					MFATicket:  mfaTicket,
					MFAMethods: []string{"totp", "passkey"},
				},
				ReturnTo: deepReturnTo,
			},
			wantPath:     "/login/mfa",
			wantQueryKey: "methods",
			wantQueryVal: "totp,passkey",
			wantReturnTo: deepReturnTo,
		},
		{
			name: "link_required_preserves_return_to",
			oauthResult: public.OAuthLogin{
				LinkRequired: true,
				ReturnTo:     deepReturnTo,
			},
			wantPath:     "/login",
			wantQueryKey: "error",
			wantQueryVal: public.CodeOAuthLinkRequired,
			wantReturnTo: deepReturnTo,
		},
		{
			name:           "waitlist_required_preserves_return_to_and_deduplicates_query",
			restrictedPath: "/login?outcome=WAITLIST_REQUIRED",
			oauthResult: public.OAuthLogin{
				LoginResult: public.LoginResult{Outcome: public.AuthOutcomeWaitlistRequired},
				ReturnTo:    deepReturnTo,
			},
			wantPath:     "/login",
			wantQueryKey: "outcome",
			wantQueryVal: string(public.AuthOutcomeWaitlistRequired),
			wantReturnTo: deepReturnTo,
		},
		{
			name:           "invite_required_preserves_return_to_and_overrides_existing_outcome",
			restrictedPath: "/login?outcome=WAITLIST_REQUIRED",
			oauthResult: public.OAuthLogin{
				LoginResult: public.LoginResult{Outcome: public.AuthOutcomeInviteRequired},
				ReturnTo:    deepReturnTo,
			},
			wantPath:     "/login",
			wantQueryKey: "outcome",
			wantQueryVal: string(public.AuthOutcomeInviteRequired),
			wantReturnTo: deepReturnTo,
		},
		{
			name: "malicious_return_to_is_omitted_on_mfa_redirect",
			oauthResult: public.OAuthLogin{
				LoginResult: public.LoginResult{
					Outcome:    public.AuthOutcomeMFARequired,
					MFATicket:  mfaTicket,
					MFAMethods: []string{"totp"},
				},
				ReturnTo: "https://evil.example/phish",
			},
			wantPath:         "/login/mfa",
			wantQueryKey:     "methods",
			wantQueryVal:     "totp",
			wantNoQueryParam: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubTransportService{oauthResult: tc.oauthResult}
			h := transport.New(stub.services(providers), transport.Options{
				FrontendBaseURL:      "https://app.example.com",
				RestrictedSignupPath: tc.restrictedPath,
				MFATicketTTL:         5 * time.Minute,
			})
			srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER), rpckittest.WithTLS())
			noRedirect := &http.Client{
				Transport:     srv.Client().Transport,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}

			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+transport.CustomerOAuthPath+"/google/callback?state=st&code=cd", nil)
			res, doErr := noRedirect.Do(req)
			if doErr != nil {
				t.Fatal(doErr)
			}
			_ = res.Body.Close()

			if res.StatusCode != http.StatusSeeOther {
				t.Fatalf("status = %d, want 303", res.StatusCode)
			}
			locRaw := res.Header.Get("Location")
			if strings.Count(locRaw, "?") > 1 {
				t.Fatalf("duplicate '?' in Location %q", locRaw)
			}
			loc, parseErr := url.Parse(locRaw)
			if parseErr != nil {
				t.Fatalf("parse Location %q: %v", locRaw, parseErr)
			}
			if loc.Scheme != "https" || loc.Host != "app.example.com" || loc.Path != tc.wantPath {
				t.Fatalf("Location = %q, want path %q on app.example.com", locRaw, tc.wantPath)
			}
			q := loc.Query()
			if got := q.Get(tc.wantQueryKey); got != tc.wantQueryVal {
				t.Fatalf("Location %q: %s = %q, want %q", locRaw, tc.wantQueryKey, got, tc.wantQueryVal)
			}
			if tc.wantNoQueryParam {
				if q.Has("return_to") {
					t.Fatalf("Location %q unexpectedly carried return_to=%q", locRaw, q.Get("return_to"))
				}
				return
			}
			if got := q.Get("return_to"); got != tc.wantReturnTo {
				t.Fatalf("Location %q: return_to = %q, want %q", locRaw, got, tc.wantReturnTo)
			}
		})
	}
}

func TestOAuthCallbackErrorRedirectsAndLinkSuccessParam(t *testing.T) {
	t.Parallel()

	providers, err := iamspi.NewIdentityProviderRegistry(&iamtest.StubIdentityProvider{
		ProviderName:  "github",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		Method:        http.MethodGet,
		AuthEmail:     false,
		AutoLink:      false,
		Origins:       []string{"https://github.com"},
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		query        string
		result       public.OAuthLogin
		consumed     bool
		err          error
		wantPath     string
		wantParamKey string
		wantParamVal string
		wantReturnTo string
	}{
		{
			name:         "idp_cancel_without_state",
			query:        "?error=access_denied",
			wantPath:     "/login",
			wantParamKey: "error",
			wantParamVal: public.CodeOAuthCanceled,
		},
		{
			name:         "idp_cancel_on_link",
			query:        "?error=access_denied&state=st1",
			result:       public.OAuthLogin{ReturnTo: "/settings/account", LinkIntent: true, Provider: "github"},
			consumed:     true,
			err:          apperr.New(apperr.KindPermissionDenied, public.CodeOAuthCanceled, "canceled"),
			wantPath:     "/settings/account",
			wantParamKey: "error",
			wantParamVal: public.CodeOAuthCanceled,
		},
		{
			name:         "link_already_linked_defaults_to_account_settings",
			query:        "?state=st2&code=cd2",
			result:       public.OAuthLogin{ReturnTo: "/", LinkIntent: true, Provider: "github"},
			consumed:     true,
			err:          apperr.New(apperr.KindConflict, public.CodeOAuthAlreadyLinked, "already linked"),
			wantPath:     "/settings/account",
			wantParamKey: "error",
			wantParamVal: public.CodeOAuthAlreadyLinked,
		},
		{
			name:         "login_email_unverified_preserves_return_to",
			query:        "?state=st3&code=cd3",
			result:       public.OAuthLogin{ReturnTo: "/projects/demo", Provider: "github"},
			consumed:     true,
			err:          apperr.New(apperr.KindPermissionDenied, public.CodeOAuthEmailUnverified, "unverified"),
			wantPath:     "/login",
			wantParamKey: "error",
			wantParamVal: public.CodeOAuthEmailUnverified,
			wantReturnTo: "/projects/demo",
		},
		{
			name:         "invalid_state_does_not_clear_ceremony_cookie",
			query:        "?state=bad&code=cd4",
			consumed:     false,
			err:          apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidState, "invalid state"),
			wantPath:     "/login",
			wantParamKey: "error",
			wantParamVal: public.CodeOAuthInvalidState,
		},
		{
			name:         "link_success_appends_oauth_linked",
			query:        "?state=st5&code=cd5",
			result:       public.OAuthLogin{ReturnTo: "/settings/account", Provider: "github", Linked: true, LinkIntent: true},
			consumed:     true,
			wantPath:     "/settings/account",
			wantParamKey: "oauth_linked",
			wantParamVal: "github",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			consumed := tc.consumed
			stub := &stubTransportService{
				oauthResult:   tc.result,
				oauthConsumed: &consumed,
				oauthErr:      tc.err,
			}
			h := transport.New(stub.services(providers), transport.Options{
				FrontendBaseURL: "https://app.example.com",
			})
			srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER), rpckittest.WithTLS())
			noRedirect := &http.Client{
				Transport: srv.Client().Transport,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+transport.CustomerOAuthPath+"/github/callback"+tc.query, nil)
			res, doErr := noRedirect.Do(req)
			if doErr != nil {
				t.Fatal(doErr)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusSeeOther {
				t.Fatalf("status = %d, want 303", res.StatusCode)
			}
			loc, parseErr := url.Parse(res.Header.Get("Location"))
			if parseErr != nil {
				t.Fatalf("parse Location: %v", parseErr)
			}
			if loc.Path != tc.wantPath || loc.Query().Get(tc.wantParamKey) != tc.wantParamVal || loc.Query().Get("return_to") != tc.wantReturnTo {
				t.Fatalf("Location = %q, want path=%q %s=%q return_to=%q", res.Header.Get("Location"), tc.wantPath, tc.wantParamKey, tc.wantParamVal, tc.wantReturnTo)
			}
			var clearedCeremony bool
			for _, c := range res.Cookies() {
				if c.Name == httpkit.SecureCookiePrefix+"memoh_oauth_ctx" && c.MaxAge < 0 {
					clearedCeremony = true
				}
			}
			if clearedCeremony != tc.consumed {
				t.Fatalf("cleared ceremony cookie = %v, want %v", clearedCeremony, tc.consumed)
			}
		})
	}
}

func TestAdmissionTicketCookieIssuedOnlyOnVerifiedWaitlistOutcomes(t *testing.T) {
	t.Parallel()

	const rawTicket = "opaque_admission_ticket_1234567890abcdef123456"
	providers, err := iamspi.NewIdentityProviderRegistry(&iamtest.StubIdentityProvider{
		ProviderName:  "github",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		Method:        http.MethodGet,
		AuthEmail:     true,
		AutoLink:      true,
		Origins:       []string{"https://github.com"},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name           string
		tls            bool
		wantCookieName string
	}{
		{"https_host_cookie", true, public.HostAdmissionTicketCookieName},
		{"local_http_cookie", false, public.LocalAdmissionTicketCookieName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubTransportService{
				loginResult: public.LoginResult{
					Outcome:         public.AuthOutcomeWaitlistRequired,
					AdmissionTicket: rawTicket,
				},
				completeSignupRes: public.CompleteSignupResult{
					LoginResult: public.LoginResult{
						Outcome:         public.AuthOutcomeWaitlistRequired,
						AdmissionTicket: rawTicket,
					},
					ReturnTo: "/",
				},
				oauthResult: public.OAuthLogin{
					LoginResult: public.LoginResult{
						Outcome:         public.AuthOutcomeWaitlistRequired,
						AdmissionTicket: rawTicket,
					},
					ReturnTo: "/",
				},
			}
			h := transport.New(stub.services(providers), transport.Options{
				FrontendBaseURL:      "https://app.example.com",
				AdmissionTicketTTL:   15 * time.Minute,
				LocalPasswordEnabled: true,
			})
			edgeCfg := httpkit.DefaultEdgeConfig()
			edgeCfg.AllowLocalPlainHTTP = !tc.tls
			opts := []rpckittest.Option{
				rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
				rpckittest.WithEdgeConfig(edgeCfg),
			}
			if tc.tls {
				opts = append(opts, rpckittest.WithTLS())
			}
			srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, opts...)
			client := iamv1connect.NewAuthServiceClient(srv.ConnectClient())

			assertTicketCookie := func(t *testing.T, setCookies []string) {
				t.Helper()
				res := &http.Response{Header: http.Header{httpkit.HeaderSetCookie: setCookies}}
				var found *http.Cookie
				for _, ck := range res.Cookies() {
					if ck.Name == tc.wantCookieName {
						found = ck
					}
				}
				if found == nil || found.Value != rawTicket || !found.HttpOnly || found.SameSite != http.SameSiteLaxMode || found.Path != "/" || found.Secure != tc.tls || found.MaxAge != 900 {
					t.Fatalf("unexpected admission ticket cookie %+v (all=%v)", found, res.Cookies())
				}
			}

			// 1. VerifyEmailOTP sets admission ticket cookie.
			otpCtx, otpInfo := connect.NewClientContext(t.Context())
			otpResp, otpErr := client.VerifyEmailOTP(otpCtx, &iamv1.VerifyEmailOTPRequest{ChallengeId: public.NewChallengeID().String(), Email: "a@example.com", Code: "123456"})
			if otpErr != nil || otpResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED {
				t.Fatalf("VerifyEmailOTP = (%+v, %v)", otpResp, otpErr)
			}
			assertTicketCookie(t, otpInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))

			// 2. VerifyEmailMagicLink sets admission ticket cookie.
			mlCtx, mlInfo := connect.NewClientContext(t.Context())
			mlResp, mlErr := client.VerifyEmailMagicLink(mlCtx, &iamv1.VerifyEmailMagicLinkRequest{MagicToken: "mc_mlk_test"})
			if mlErr != nil || mlResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED {
				t.Fatalf("VerifyEmailMagicLink = (%+v, %v)", mlResp, mlErr)
			}
			assertTicketCookie(t, mlInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))

			// 3. CompleteGoogleOneTap sets admission ticket cookie.
			otCtx, otInfo := connect.NewClientContext(t.Context())
			otResp, otErr := client.CompleteGoogleOneTap(otCtx, &iamv1.CompleteGoogleOneTapRequest{Credential: "cred"})
			if otErr != nil || otResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED {
				t.Fatalf("CompleteGoogleOneTap = (%+v, %v)", otResp, otErr)
			}
			assertTicketCookie(t, otInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))

			// 4. CompleteSignup sets admission ticket cookie when admission tightens to WAITLIST_REQUIRED.
			csCtx, csInfo := connect.NewClientContext(t.Context())
			csResp, csErr := client.CompleteSignup(csCtx, &iamv1.CompleteSignupRequest{})
			if csErr != nil || csResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED {
				t.Fatalf("CompleteSignup = (%+v, %v)", csResp, csErr)
			}
			assertTicketCookie(t, csInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))

			// 5. RegisterWithPassword MUST NEVER set an admission ticket cookie even if result carries one.
			pwCtx, pwInfo := connect.NewClientContext(t.Context())
			pwResp, pwErr := client.RegisterWithPassword(pwCtx, &iamv1.RegisterWithPasswordRequest{Email: "a@example.com", Password: "strong password"})
			if pwErr != nil || pwResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED {
				t.Fatalf("RegisterWithPassword = (%+v, %v)", pwResp, pwErr)
			}
			for _, ck := range (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: pwInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies() {
				if ck.Name == public.HostAdmissionTicketCookieName || ck.Name == public.LocalAdmissionTicketCookieName {
					t.Fatalf("RegisterWithPassword unexpectedly set admission ticket cookie: %+v", ck)
				}
			}

			// 6. OAuth callback 303 redirect sets admission ticket cookie alongside redirect to WAITLIST_REQUIRED.
			noRedirect := &http.Client{
				Transport:     srv.Client().Transport,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+transport.CustomerOAuthPath+"/github/callback?state=st1&code=cd1", nil)
			res, doErr := noRedirect.Do(req)
			if doErr != nil {
				t.Fatal(doErr)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusSeeOther {
				t.Fatalf("OAuth callback status = %d, want 303", res.StatusCode)
			}
			assertTicketCookie(t, res.Header.Values(httpkit.HeaderSetCookie))
		})
	}
}

func TestOAuthCeremonyCookieMaxAgeFollowsOAuthStateTTLAndAdmissionTicketTTLOverride(t *testing.T) {
	t.Parallel()

	providers, err := iamspi.NewIdentityProviderRegistry(&iamtest.StubIdentityProvider{
		ProviderName:  "github",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		Method:        http.MethodGet,
		AuthEmail:     true,
		AutoLink:      true,
		Origins:       []string{"https://github.com"},
	})
	if err != nil {
		t.Fatal(err)
	}

	const rawTicket = "opaque_admission_ticket_ttl_override_1234567890"
	const overrideTTL = 7 * time.Minute
	const oauthTTL = 25 * time.Minute

	userID := public.NewUserID()
	sessID := uuid.NewV4()
	browserAC := authctxtest.Customer(userID.UUID(), uuid.Nil(), authctx.SelfRead)
	browserAC.SessionID = public.FormatSessionID(sessID)

	for _, tc := range []struct {
		name              string
		tls               bool
		wantCeremonyName  string
		wantAdmissionName string
	}{
		{"https", true, httpkit.SecureCookiePrefix + "memoh_oauth_ctx", public.HostAdmissionTicketCookieName},
		{"local_http", false, "memoh_oauth_ctx", public.LocalAdmissionTicketCookieName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubTransportService{
				loginResult: public.LoginResult{
					Outcome:            public.AuthOutcomeWaitlistRequired,
					AdmissionTicket:    rawTicket,
					AdmissionTicketTTL: overrideTTL,
				},
				completeSignupRes: public.CompleteSignupResult{
					LoginResult: public.LoginResult{
						Outcome:            public.AuthOutcomeWaitlistRequired,
						AdmissionTicket:    rawTicket,
						AdmissionTicketTTL: overrideTTL,
					},
					ReturnTo: "/",
				},
				oauthResult: public.OAuthLogin{
					LoginResult: public.LoginResult{
						Outcome:            public.AuthOutcomeWaitlistRequired,
						AdmissionTicket:    rawTicket,
						AdmissionTicketTTL: overrideTTL,
					},
					ReturnTo: "/",
				},
			}
			h := transport.New(stub.services(providers), transport.Options{
				FrontendBaseURL:    "https://app.example.com",
				OAuthStateTTL:      oauthTTL,
				AdmissionTicketTTL: 15 * time.Minute,
			})
			edgeCfg := httpkit.DefaultEdgeConfig()
			edgeCfg.AllowLocalPlainHTTP = !tc.tls
			opts := []rpckittest.Option{
				rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
				rpckittest.WithEdgeConfig(edgeCfg),
				rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
					"Bearer browser": browserAC,
				}),
			}
			if tc.tls {
				opts = append(opts, rpckittest.WithTLS())
			}
			srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, opts...)
			noRedirect := &http.Client{
				Transport:     srv.Client().Transport,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}

			// 1. StartOAuth ceremony cookie MaxAge tracks Options.OAuthStateTTL (1500s, not hardcoded 600s).
			startReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+transport.CustomerOAuthPath+"/github/start", nil)
			startRes, doErr := noRedirect.Do(startReq)
			if doErr != nil {
				t.Fatal(doErr)
			}
			_ = startRes.Body.Close()
			if startRes.StatusCode != http.StatusFound {
				t.Fatalf("StartOAuth status = %d, want 302", startRes.StatusCode)
			}
			var ceremonyCk *http.Cookie
			for _, ck := range startRes.Cookies() {
				if ck.Name == tc.wantCeremonyName {
					ceremonyCk = ck
				}
			}
			if ceremonyCk == nil || ceremonyCk.MaxAge != int(oauthTTL/time.Second) || ceremonyCk.Secure != tc.tls {
				t.Fatalf("StartOAuth ceremony cookie = %+v, want name=%s maxAge=%d", ceremonyCk, tc.wantCeremonyName, int(oauthTTL/time.Second))
			}

			// 2. BeginOAuthLink ceremony cookie MaxAge also tracks Options.OAuthStateTTL.
			accountClient := iamv1connect.NewAccountServiceClient(srv.ConnectClient())
			linkCtx, linkInfo := connect.NewClientContext(t.Context())
			linkInfo.RequestHeader().Set("Authorization", "Bearer browser")
			if _, linkErr := accountClient.BeginOAuthLink(linkCtx, &iamv1.BeginOAuthLinkRequest{Provider: "github"}); linkErr != nil {
				t.Fatalf("BeginOAuthLink failed: %v", linkErr)
			}
			linkRes := &http.Response{Header: http.Header{httpkit.HeaderSetCookie: linkInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}
			var linkCk *http.Cookie
			for _, ck := range linkRes.Cookies() {
				if ck.Name == tc.wantCeremonyName {
					linkCk = ck
				}
			}
			if linkCk == nil || linkCk.MaxAge != int(oauthTTL/time.Second) || linkCk.Secure != tc.tls {
				t.Fatalf("BeginOAuthLink ceremony cookie = %+v, want name=%s maxAge=%d", linkCk, tc.wantCeremonyName, int(oauthTTL/time.Second))
			}

			// 3. LoginResult.AdmissionTicketTTL overrides fallback Options.AdmissionTicketTTL across OTP, CompleteSignup, and OAuth callback.
			assertOverrideTTL := func(t *testing.T, setCookies []string) {
				t.Helper()
				res := &http.Response{Header: http.Header{httpkit.HeaderSetCookie: setCookies}}
				var found *http.Cookie
				for _, ck := range res.Cookies() {
					if ck.Name == tc.wantAdmissionName {
						found = ck
					}
				}
				if found == nil || found.Value != rawTicket || found.MaxAge != int(overrideTTL/time.Second) {
					t.Fatalf("admission ticket cookie = %+v, want maxAge=%d", found, int(overrideTTL/time.Second))
				}
			}

			authClient := iamv1connect.NewAuthServiceClient(srv.ConnectClient())
			otpCtx, otpInfo := connect.NewClientContext(t.Context())
			if _, otpErr := authClient.VerifyEmailOTP(otpCtx, &iamv1.VerifyEmailOTPRequest{ChallengeId: public.NewChallengeID().String(), Email: "a@example.com", Code: "123456"}); otpErr != nil {
				t.Fatalf("VerifyEmailOTP failed: %v", otpErr)
			}
			assertOverrideTTL(t, otpInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))

			csCtx, csInfo := connect.NewClientContext(t.Context())
			if _, csErr := authClient.CompleteSignup(csCtx, &iamv1.CompleteSignupRequest{}); csErr != nil {
				t.Fatalf("CompleteSignup failed: %v", csErr)
			}
			assertOverrideTTL(t, csInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))

			cbReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+transport.CustomerOAuthPath+"/github/callback?state=st1&code=cd1", nil)
			cbRes, cbErr := noRedirect.Do(cbReq)
			if cbErr != nil {
				t.Fatal(cbErr)
			}
			_ = cbRes.Body.Close()
			assertOverrideTTL(t, cbRes.Header.Values(httpkit.HeaderSetCookie))
		})
	}
}
