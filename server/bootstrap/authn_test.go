package bootstrap_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type stubActivityResolver struct {
	ac                authctx.AuthContext
	activityResult    iampub.SessionActivityResult
	activityErr       error
	returnNilRecorder bool
	resolveCalls      int
	recorderInvoked   int
}

type stubMachineAuthenticator struct {
	matches      func(string) bool
	authenticate func(context.Context, string) (authctx.AuthContext, error)
}

func TestAuthCeremonyCookiesRegisteredOnPublicRouter(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.Edge.AllowLocalPlainHTTP = true
	asm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{})
	if err != nil {
		t.Fatalf("bootstrap.Assemble: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	var (
		gotRawCookie   string
		gotHostTicket  string
		gotLocalTicket string
	)
	spyIC := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if info, ok := connect.CallInfoForServerContext(ctx); ok {
				gotRawCookie = info.RequestHeader().Get(httpkit.HeaderCookie)
			}
			gotHostTicket = ""
			gotLocalTicket = ""
			for _, pair := range [][2]string{
				{iampub.HostMFATicketCookieName, iampub.LocalMFATicketCookieName},
				{iampub.HostSignupTicketCookieName, iampub.LocalSignupTicketCookieName},
				{iampub.HostOneTapNonceCookieName, iampub.LocalOneTapNonceCookieName},
			} {
				if v, ok := httpkit.CeremonyCookie(ctx, pair[0]); ok {
					gotHostTicket = v
				}
				if v, ok := httpkit.CeremonyCookie(ctx, pair[1]); ok {
					gotLocalTicket = v
				}
			}
			return next(ctx, spec, stream)
		}
	}
	// Mount a fresh router with the same IAM handlers + spy interceptor after EdgeMiddleware so we
	// observe the exact CeremonyCookie values captured by Router.RegisterCeremonyCookies.
	asm.PublicRegistrar.Use(spyIC)
	probeRouter := httpkit.NewRouter()
	asm.IAM.RegisterPublic(asm.PublicRegistrar, probeRouter)

	edgeCfg := httpkit.DefaultEdgeConfig()
	edgeCfg.AllowLocalPlainHTTP = true
	handler := httpkit.EdgeMiddleware(probeRouter, edgeCfg, nil, nil)

	cases := []struct {
		name      string
		procs     []string
		hostName  string
		localName string
	}{
		{
			name: "mfa",
			procs: []string{
				iamv1connect.AuthServiceVerifyMFAChallengeProcedure,
				iamv1connect.AuthServiceBeginPasskeyMFAChallengeProcedure,
				iamv1connect.AuthServiceFinishPasskeyMFAChallengeProcedure,
			},
			hostName:  iampub.HostMFATicketCookieName,
			localName: iampub.LocalMFATicketCookieName,
		},
		{
			name: "signup",
			procs: []string{
				iamv1connect.AuthServiceGetPendingSignupProcedure,
				iamv1connect.AuthServiceCompleteSignupProcedure,
				iamv1connect.AuthServiceCancelPendingSignupProcedure,
			},
			hostName:  iampub.HostSignupTicketCookieName,
			localName: iampub.LocalSignupTicketCookieName,
		},
		{
			name: "one_tap",
			procs: []string{
				iamv1connect.AuthServiceBeginGoogleOneTapProcedure,
				iamv1connect.AuthServiceCompleteGoogleOneTapProcedure,
			},
			hostName:  iampub.HostOneTapNonceCookieName,
			localName: iampub.LocalOneTapNonceCookieName,
		},
	}

	for _, tc := range cases {
		for _, proc := range tc.procs {
			// 1. Single TLS __Host-* ceremony cookie survives EdgeMiddleware scrubbing on POST.
			gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://api.example.com")
			req.Header.Set(httpkit.HeaderCookie, tc.hostName+"=tok_tls")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if gotRawCookie != "" || gotHostTicket != "tok_tls" {
				t.Fatalf("%s %s single TLS cookie: status=%d rawCookie=%q host=%q", tc.name, proc, rec.Code, gotRawCookie, gotHostTicket)
			}

			// 2. Single local plain HTTP ceremony cookie also survives EdgeMiddleware scrubbing.
			gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
			reqLocal := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18080"+proc, strings.NewReader(`{}`))
			reqLocal.Header.Set("Content-Type", "application/json")
			reqLocal.Header.Set("Origin", "http://127.0.0.1:18080")
			reqLocal.Header.Set(httpkit.HeaderCookie, tc.localName+"=tok_local")
			recLocal := httptest.NewRecorder()
			handler.ServeHTTP(recLocal, reqLocal)
			if gotRawCookie != "" || gotLocalTicket != "tok_local" {
				t.Fatalf("%s %s single local cookie: status=%d rawCookie=%q local=%q", tc.name, proc, recLocal.Code, gotRawCookie, gotLocalTicket)
			}

			// 3. Duplicate cookie headers (len == 2) MUST be rejected and NOT captured.
			gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
			reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, strings.NewReader(`{}`))
			reqDup.Header.Set("Content-Type", "application/json")
			reqDup.Header.Set("Origin", "https://api.example.com")
			reqDup.Header.Set(httpkit.HeaderCookie, tc.hostName+"=first; "+tc.hostName+"=second")
			recDup := httptest.NewRecorder()
			handler.ServeHTTP(recDup, reqDup)
			if gotRawCookie != "" || gotHostTicket != "" {
				t.Fatalf("%s %s duplicate cookie must be rejected: status=%d rawCookie=%q host=%q", tc.name, proc, recDup.Code, gotRawCookie, gotHostTicket)
			}
		}
	}

	// 4. Non-ceremony POST procedures do NOT capture ceremony cookies.
	gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
	reqOther := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+iamv1connect.AuthServiceVerifyEmailOTPProcedure, strings.NewReader(`{}`))
	reqOther.Header.Set("Content-Type", "application/json")
	reqOther.Header.Set("Origin", "https://api.example.com")
	reqOther.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=tok_other")
	recOther := httptest.NewRecorder()
	handler.ServeHTTP(recOther, reqOther)
	if gotRawCookie != "" || gotHostTicket != "" {
		t.Fatalf("non-ceremony procedure must not capture signup cookie: status=%d rawCookie=%q host=%q", recOther.Code, gotRawCookie, gotHostTicket)
	}
}

func (s *stubActivityResolver) ResolveCredential(_ context.Context, _ iampub.CredentialRequest) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	s.resolveCalls++
	if s.returnNilRecorder {
		return s.ac, nil, nil
	}
	return s.ac, func(_ context.Context) (iampub.SessionActivityResult, error) {
		s.recorderInvoked++
		return s.activityResult, s.activityErr
	}, nil
}

func TestPublicAuthenticatorSessionActivity(t *testing.T) {
	t.Parallel()

	userID := uuid.NewV7()
	defaultTenantID := uuid.NewV7()
	otherTenantID := uuid.NewV7()
	rawSession, err := crypto.RandomBase62(iampub.SessionTokenLength)
	if err != nil {
		t.Fatal(err)
	}
	rawPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		t.Fatal(err)
	}
	renewedExp := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	t.Run("tls_renewed_session_refreshes_host_cookie", func(t *testing.T) {
		t.Parallel()
		res := &stubActivityResolver{
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        userID,
				SessionID:      iampub.FormatSessionID(uuid.NewV4()),
				Permissions:    []authctx.Permission{authctx.SelfRead},
			},
			activityResult: iampub.SessionActivityResult{Renewed: true, ExpiresAt: renewedExp},
		}
		cfg := bootstrap.DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		auth := bootstrap.NewPublicAuthenticator(cfg, res)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com/memoh.iam.v1.AccountService/GetMe", nil)
		req.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+rawSession)
		req = req.WithContext(httpkit.WithRequestMeta(req.Context(), httpkit.RequestMeta{LocalPlainHTTP: false}))

		authRes, authErr := auth.Authenticate(req)
		if authErr != nil || authRes.Context.ActorID != userID || authRes.Activity == nil || res.resolveCalls != 1 || res.recorderInvoked != 0 {
			t.Fatalf("Authenticate = (%+v, activity=%v, err=%v), calls=%d/%d", authRes.Context, authRes.Activity != nil, authErr, res.resolveCalls, res.recorderInvoked)
		}
		outcome, recErr := authRes.Activity(t.Context())
		if recErr != nil || !outcome.Renewed || len(outcome.Cookies) != 1 || res.recorderInvoked != 1 {
			t.Fatalf("Activity = (%+v, %v), invoked=%d", outcome, recErr, res.recorderInvoked)
		}
		ck := outcome.Cookies[0]
		if ck.Name != iampub.HostSessionCookieName || ck.Value != rawSession || !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" || !ck.Expires.Equal(renewedExp) {
			t.Fatalf("unexpected refreshed TLS cookie: %+v", ck)
		}
	})

	t.Run("local_plain_http_refreshes_local_and_clears_host_cookie", func(t *testing.T) {
		t.Parallel()
		res := &stubActivityResolver{
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        userID,
				SessionID:      iampub.FormatSessionID(uuid.NewV4()),
				Permissions:    []authctx.Permission{authctx.SelfRead},
			},
			activityResult: iampub.SessionActivityResult{Renewed: true, ExpiresAt: renewedExp},
		}
		cfg := bootstrap.DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		auth := bootstrap.NewPublicAuthenticator(cfg, res)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18080/memoh.iam.v1.AccountService/GetMe", nil)
		req.Header.Set(httpkit.HeaderCookie, iampub.LocalSessionCookieName+"="+rawSession)
		req = req.WithContext(httpkit.WithRequestMeta(req.Context(), httpkit.RequestMeta{LocalPlainHTTP: true}))

		authRes, authErr := auth.Authenticate(req)
		if authErr != nil || authRes.Activity == nil {
			t.Fatalf("Authenticate local = (activity=%v, err=%v)", authRes.Activity != nil, authErr)
		}
		outcome, recErr := authRes.Activity(t.Context())
		if recErr != nil || !outcome.Renewed || len(outcome.Cookies) != 2 {
			t.Fatalf("Activity local = (%+v, %v)", outcome, recErr)
		}
		localCk, hostCk := outcome.Cookies[0], outcome.Cookies[1]
		if localCk.Name != iampub.LocalSessionCookieName || localCk.Value != rawSession || localCk.Secure || !localCk.HttpOnly || !localCk.Expires.Equal(renewedExp) {
			t.Fatalf("unexpected local refreshed cookie: %+v", localCk)
		}
		if hostCk.Name != iampub.HostSessionCookieName || hostCk.Value != "" || !hostCk.Secure || hostCk.MaxAge != -1 {
			t.Fatalf("expected shadowing __Host cookie to be cleared, got %+v", hostCk)
		}
	})

	t.Run("touch_only_returns_empty_outcome_and_pat_never_attaches_activity", func(t *testing.T) {
		t.Parallel()
		res := &stubActivityResolver{
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        userID,
				SessionID:      iampub.FormatSessionID(uuid.NewV4()),
				Permissions:    []authctx.Permission{authctx.SelfRead},
			},
			activityResult: iampub.SessionActivityResult{Renewed: false},
		}
		cfg := bootstrap.DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		auth := bootstrap.NewPublicAuthenticator(cfg, res)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com/memoh.iam.v1.AccountService/GetMe", nil)
		req.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+rawSession)
		authRes, authErr := auth.Authenticate(req)
		if authErr != nil || authRes.Activity == nil {
			t.Fatalf("touch-only Authenticate = (activity=%v, err=%v)", authRes.Activity != nil, authErr)
		}
		outcome, recErr := authRes.Activity(t.Context())
		if recErr != nil || outcome.Renewed || len(outcome.Cookies) != 0 {
			t.Fatalf("touch-only Activity = (%+v, %v)", outcome, recErr)
		}

		patRes := &stubActivityResolver{
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        userID,
				Permissions:    []authctx.Permission{authctx.SelfRead},
			},
		}
		patAuth := bootstrap.NewPublicAuthenticator(cfg, patRes)
		patReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com/memoh.iam.v1.AccountService/GetMe", nil)
		patReq.Header.Set(httpkit.HeaderAuthorization, "Bearer "+rawPAT)
		patAuthRes, patErr := patAuth.Authenticate(patReq)
		if patErr != nil || patAuthRes.Activity != nil || patRes.resolveCalls != 1 {
			t.Fatalf("PAT Authenticate = (activity=%v, err=%v, resolve=%d)", patAuthRes.Activity != nil, patErr, patRes.resolveCalls)
		}
	})

	t.Run("single_tenant_mismatched_header_discards_activity", func(t *testing.T) {
		t.Parallel()
		res := &stubActivityResolver{
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        userID,
				SessionID:      iampub.FormatSessionID(uuid.NewV4()),
				Permissions:    []authctx.Permission{authctx.SelfRead},
			},
			activityResult: iampub.SessionActivityResult{Renewed: true, ExpiresAt: renewedExp},
		}
		cfg := bootstrap.DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeSingle
		auth := bootstrap.NewPublicAuthenticator(cfg, res, bootstrap.WithDefaultTenantResolver(func(context.Context) (uuid.UUID, bool, error) {
			return defaultTenantID, true, nil
		}))

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com/memoh.iam.v1.TenantService/GetCurrentTenant", nil)
		req.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+rawSession)
		req.Header.Set(httpkit.DefaultTenantHeader, iampub.TenantIDFromUUID(otherTenantID).String())

		authRes, authErr := auth.Authenticate(req)
		_ = apperrtest.RequireError(t, authErr, apperr.KindPermissionDenied, iampub.CodeTenantForbidden)
		if authRes.Activity != nil || res.recorderInvoked != 0 {
			t.Fatalf("expected mismatched single-tenant 403 to discard activity, got activity=%v invoked=%d", authRes.Activity != nil, res.recorderInvoked)
		}
	})
}

func (s stubMachineAuthenticator) Matches(token string) bool {
	return s.matches(token)
}

func (s stubMachineAuthenticator) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	return s.authenticate(ctx, token)
}

func TestPublicAuthenticatorRoutesMachineCredentials(t *testing.T) {
	t.Parallel()
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_live", 0)
	if err != nil {
		t.Fatal(err)
	}
	tenantID, credentialID := uuid.NewV7(), uuid.NewV7()
	iamResolver := &stubActivityResolver{}
	machineAuth := stubMachineAuthenticator{
		matches: func(got string) bool { return strings.HasPrefix(got, "mc_wk_") },
		authenticate: func(_ context.Context, got string) (authctx.AuthContext, error) {
			if got != token {
				t.Errorf("machine authenticator got another token")
			}
			return authctx.AuthContext{
				Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialMachine,
				ActorID: credentialID, TenantID: tenantID, Permissions: []authctx.Permission{"workspace:connect"},
			}, nil
		},
	}
	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	authenticate := func(header string, opts ...bootstrap.PublicAuthOption) (authctx.AuthContext, error) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/memoh.workspace.link.v1.LinkService/Connect", nil)
		req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+token)
		if header != "" {
			req.Header.Set(httpkit.DefaultTenantHeader, header)
		}
		res, authErr := bootstrap.NewPublicAuthenticator(cfg, iamResolver, opts...).Authenticate(req)
		return res.Context, authErr
	}

	ac, err := authenticate("", bootstrap.WithMachineAuthenticator(machineAuth))
	if err != nil || ac.TenantID != tenantID || ac.ActorID != credentialID || len(ac.Permissions) != 1 {
		t.Fatalf("Authenticate = (%+v, %v), want the credential's tenant and permission", ac, err)
	}
	ac, err = authenticate(iampub.TenantIDFromUUID(uuid.NewV7()).String(), bootstrap.WithMachineAuthenticator(machineAuth))
	if err != nil || ac.TenantID != uuid.Nil() || len(ac.Permissions) != 0 {
		t.Fatalf("Authenticate with another tenant's header = (%+v, %v), want no tenant and no permission", ac, err)
	}
	_, err = authenticate("")
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	if iamResolver.resolveCalls != 0 {
		t.Fatalf("IAM resolved a machine credential %d times", iamResolver.resolveCalls)
	}
}
