package bootstrap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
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

func TestWithAuthCeremonyCookiesEdgeScrubSingleAndDuplicateRejection(t *testing.T) {
	t.Parallel()

	signupProcedures := []string{
		iamv1connect.AuthServiceGetPendingSignupProcedure,
		iamv1connect.AuthServiceCompleteSignupProcedure,
		iamv1connect.AuthServiceCancelPendingSignupProcedure,
	}

	var gotRawCookie string
	var gotHostTicket string
	var gotLocalTicket string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawCookie = r.Header.Get(httpkit.HeaderCookie)
		gotHostTicket, _ = httpkit.CeremonyCookie(r.Context(), iampub.HostSignupTicketCookieName)
		gotLocalTicket, _ = httpkit.CeremonyCookie(r.Context(), iampub.LocalSignupTicketCookieName)
		w.WriteHeader(http.StatusOK)
	})

	edgeCfg := httpkit.DefaultEdgeConfig()
	edgeCfg.AllowLocalPlainHTTP = true
	handler := withAuthCeremonyCookies(httpkit.EdgeMiddleware(inner, edgeCfg, nil, nil))

	for _, proc := range signupProcedures {
		// 1. Single __Host-memoh_signup_ticket cookie survives EdgeMiddleware scrubbing on POST.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		req.Header.Set("Origin", "https://api.example.com")
		req.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_single_tls")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "mc_sgt_single_tls" {
			t.Fatalf("%s single TLS cookie: status=%d rawCookie=%q host=%q", proc, rec.Code, gotRawCookie, gotHostTicket)
		}

		// 2. Single local plain HTTP memoh_signup_ticket cookie also survives EdgeMiddleware scrubbing.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		reqLocal := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18080"+proc, nil)
		reqLocal.Header.Set("Origin", "http://127.0.0.1:18080")
		reqLocal.Header.Set(httpkit.HeaderCookie, iampub.LocalSignupTicketCookieName+"=mc_sgt_single_local")
		recLocal := httptest.NewRecorder()
		handler.ServeHTTP(recLocal, reqLocal)
		if recLocal.Code != http.StatusOK || gotRawCookie != "" || gotLocalTicket != "mc_sgt_single_local" {
			t.Fatalf("%s single local cookie: status=%d rawCookie=%q local=%q", proc, recLocal.Code, gotRawCookie, gotLocalTicket)
		}

		// 3. Duplicate cookie headers (len == 2) MUST be rejected and NOT captured into CeremonyCookie context.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		reqDup.Header.Set("Origin", "https://api.example.com")
		reqDup.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_first; "+iampub.HostSignupTicketCookieName+"=mc_sgt_second")
		recDup := httptest.NewRecorder()
		handler.ServeHTTP(recDup, reqDup)
		if recDup.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "" {
			t.Fatalf("%s duplicate cookie must be rejected: status=%d rawCookie=%q host=%q", proc, recDup.Code, gotRawCookie, gotHostTicket)
		}

		// 4. GET requests NEVER capture signup ceremony cookies.
		gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
		reqGet := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com"+proc, nil)
		reqGet.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_get_ignored")
		recGet := httptest.NewRecorder()
		handler.ServeHTTP(recGet, reqGet)
		if recGet.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "" {
			t.Fatalf("%s GET must not capture signup cookie: status=%d rawCookie=%q host=%q", proc, recGet.Code, gotRawCookie, gotHostTicket)
		}
	}

	// 5. Non-ceremony POST procedures do NOT capture signup ceremony cookies.
	gotRawCookie, gotHostTicket, gotLocalTicket = "sentinel", "", ""
	reqOther := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+iamv1connect.AuthServiceVerifyEmailOTPProcedure, nil)
	reqOther.Header.Set("Origin", "https://api.example.com")
	reqOther.Header.Set(httpkit.HeaderCookie, iampub.HostSignupTicketCookieName+"=mc_sgt_other_ignored")
	recOther := httptest.NewRecorder()
	handler.ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusOK || gotRawCookie != "" || gotHostTicket != "" {
		t.Fatalf("non-ceremony procedure must not capture signup cookie: status=%d rawCookie=%q host=%q", recOther.Code, gotRawCookie, gotHostTicket)
	}

	// 6. Google One Tap ceremony procedures capture __Host-memoh_one_tap_nonce / memoh_one_tap_nonce before edge scrubbing.
	var gotHostOneTap, gotLocalOneTap string
	oneTapInner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawCookie = r.Header.Get(httpkit.HeaderCookie)
		gotHostOneTap, _ = httpkit.CeremonyCookie(r.Context(), iampub.HostOneTapNonceCookieName)
		gotLocalOneTap, _ = httpkit.CeremonyCookie(r.Context(), iampub.LocalOneTapNonceCookieName)
		w.WriteHeader(http.StatusOK)
	})
	oneTapHandler := withAuthCeremonyCookies(httpkit.EdgeMiddleware(oneTapInner, edgeCfg, nil, nil))
	for _, proc := range []string{
		iamv1connect.AuthServiceBeginGoogleOneTapProcedure,
		iamv1connect.AuthServiceCompleteGoogleOneTapProcedure,
	} {
		gotRawCookie, gotHostOneTap, gotLocalOneTap = "sentinel", "", ""
		reqTLS := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		reqTLS.Header.Set("Origin", "https://api.example.com")
		reqTLS.Header.Set(httpkit.HeaderCookie, iampub.HostOneTapNonceCookieName+"=secret-tls")
		recTLS := httptest.NewRecorder()
		oneTapHandler.ServeHTTP(recTLS, reqTLS)
		if recTLS.Code != http.StatusOK || gotRawCookie != "" || gotHostOneTap != "secret-tls" {
			t.Fatalf("%s TLS one-tap cookie: status=%d rawCookie=%q host=%q", proc, recTLS.Code, gotRawCookie, gotHostOneTap)
		}

		gotRawCookie, gotHostOneTap, gotLocalOneTap = "sentinel", "", ""
		reqLoc := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18080"+proc, nil)
		reqLoc.Header.Set("Origin", "http://127.0.0.1:18080")
		reqLoc.Header.Set(httpkit.HeaderCookie, iampub.LocalOneTapNonceCookieName+"=secret-local")
		recLoc := httptest.NewRecorder()
		oneTapHandler.ServeHTTP(recLoc, reqLoc)
		if recLoc.Code != http.StatusOK || gotRawCookie != "" || gotLocalOneTap != "secret-local" {
			t.Fatalf("%s local one-tap cookie: status=%d rawCookie=%q local=%q", proc, recLoc.Code, gotRawCookie, gotLocalOneTap)
		}

		gotRawCookie, gotHostOneTap, gotLocalOneTap = "sentinel", "", ""
		reqDup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		reqDup.Header.Set("Origin", "https://api.example.com")
		reqDup.Header.Set(httpkit.HeaderCookie, iampub.HostOneTapNonceCookieName+"=first; "+iampub.HostOneTapNonceCookieName+"=second")
		recDup := httptest.NewRecorder()
		oneTapHandler.ServeHTTP(recDup, reqDup)
		if recDup.Code != http.StatusOK || gotRawCookie != "" || gotHostOneTap != "" {
			t.Fatalf("%s duplicate one-tap cookie must be rejected: status=%d rawCookie=%q host=%q", proc, recDup.Code, gotRawCookie, gotHostOneTap)
		}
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
		cfg := DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		auth := NewPublicAuthenticator(cfg, res)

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
		cfg := DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		auth := NewPublicAuthenticator(cfg, res)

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
		cfg := DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		auth := NewPublicAuthenticator(cfg, res)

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
		patAuth := NewPublicAuthenticator(cfg, patRes)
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
		cfg := DefaultAPIConfig()
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeSingle
		auth := NewPublicAuthenticator(cfg, res, WithDefaultTenantResolver(func(context.Context) (uuid.UUID, bool, error) {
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
