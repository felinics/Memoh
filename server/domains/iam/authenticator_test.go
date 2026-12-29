package iam_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam"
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

type authResolverFunc func(ctx context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error)

type stubMachineAuthenticator struct {
	matches      func(string) bool
	authenticate func(context.Context, string) (authctx.AuthContext, error)
}

type stubScopedMachineAuthenticator struct {
	matches      func(string) bool
	authenticate func(context.Context, string) (authctx.AuthContext, error)
	method       string
	path         string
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

func (f authResolverFunc) ResolveCredential(ctx context.Context, in iampub.CredentialRequest) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	ac, err := f(ctx, in)
	return ac, nil, err
}

func (s stubMachineAuthenticator) Matches(token string) bool { return s.matches(token) }

func (s stubMachineAuthenticator) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	return s.authenticate(ctx, token)
}

func (s stubScopedMachineAuthenticator) Matches(token string) bool { return s.matches(token) }

func (s stubScopedMachineAuthenticator) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	return s.authenticate(ctx, token)
}

func (s stubScopedMachineAuthenticator) AllowedRoute() (string, string) { return s.method, s.path }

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
		auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, res)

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
		auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, res)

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
		auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, res)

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
		patAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, patRes)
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
		auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
			SingleTenant: true,
			DefaultTenantID: func(context.Context) (uuid.UUID, bool, error) {
				return defaultTenantID, true, nil
			},
		}, res)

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

func TestPublicAuthenticatorRoutesMachineAndScopedCredentials(t *testing.T) {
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
	authenticate := func(header string, machines ...iam.MachineAuthenticator) (authctx.AuthContext, error) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/memoh.workspace.link.v1.LinkService/Connect", nil)
		req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+token)
		if header != "" {
			req.Header.Set(httpkit.DefaultTenantHeader, header)
		}
		res, authErr := iam.NewPublicAuthenticator(iam.PublicAuthConfig{MachineAuths: machines}, iamResolver).Authenticate(req)
		return res.Context, authErr
	}

	ac, err := authenticate("", machineAuth)
	if err != nil || ac.TenantID != tenantID || ac.ActorID != credentialID || len(ac.Permissions) != 1 {
		t.Fatalf("Authenticate = (%+v, %v), want the credential's tenant and permission", ac, err)
	}
	ac, err = authenticate(iampub.TenantIDFromUUID(uuid.NewV7()).String(), machineAuth)
	if err != nil || ac.TenantID != uuid.Nil() || len(ac.Permissions) != 0 {
		t.Fatalf("Authenticate with another tenant's header = (%+v, %v), want no tenant and no permission", ac, err)
	}
	_, err = authenticate("")
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	if iamResolver.resolveCalls != 0 {
		t.Fatalf("IAM resolved a machine credential %d times", iamResolver.resolveCalls)
	}

	// Route-scoped machine credentials must bind strictly to their declared method and canonical path.
	const scopedPath = "/memoh.example.v1.ScopedService/Run"
	grant := authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialMachine,
		ActorID: uuid.NewV7(), TenantID: tenantID, Permissions: []authctx.Permission{"scoped:run"},
	}
	calls := 0
	scoped := stubScopedMachineAuthenticator{
		method:  http.MethodPost,
		path:    scopedPath,
		matches: func(s string) bool { return s == "scoped-tok" },
		authenticate: func(context.Context, string) (authctx.AuthContext, error) {
			calls++
			return grant, nil
		},
	}
	daemon := stubMachineAuthenticator{
		matches: func(s string) bool { return s == "daemon" },
		authenticate: func(context.Context, string) (authctx.AuthContext, error) {
			t.Fatal("scoped route reached general machine resolver")
			return authctx.AuthContext{}, nil
		},
	}
	auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		MachineAuths: []iam.MachineAuthenticator{daemon},
		ScopedAuths:  []iam.RouteScopedMachineAuthenticator{scoped},
	}, iamResolver)
	for _, tc := range []struct{ method, route, tok string }{
		{http.MethodPost, scopedPath, ""},
		{http.MethodPost, scopedPath, "daemon"},
		{http.MethodGet, scopedPath, "scoped-tok"},
		{http.MethodPost, strings.Replace(scopedPath, "/Run", "%2FRun", 1), "scoped-tok"},
		{http.MethodPost, "/memoh.example.v1.OtherService/Call", "scoped-tok"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), tc.method, "https://api.example.com"+tc.route, nil)
		r.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+strings.Repeat("A", iampub.SessionTokenLength))
		if tc.tok != "" {
			r.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+tc.tok)
		}
		if _, authErr := auth.Authenticate(r); authErr == nil || calls != 0 || iamResolver.resolveCalls != 0 {
			t.Fatalf("unexpected credential resolution for %s %s", tc.method, tc.route)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+scopedPath, nil)
	r.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+"scoped-tok")
	res, authErr := auth.Authenticate(r)
	if authErr != nil || calls != 1 || res.Activity != nil || res.Context.TenantID != grant.TenantID ||
		res.Context.ActorID != grant.ActorID || !slices.Equal(res.Context.Permissions, grant.Permissions) {
		t.Fatalf("scoped identity not preserved: (%+v, %v)", res, authErr)
	}
}

func TestPublicAuthenticatorMalformedTenantHeaderAndSingleTenantGuard(t *testing.T) {
	t.Parallel()

	authn := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	req.Header.Add("X-Memoh-Tenant-Id", iampub.NewTenantID().String())
	req.Header.Add("X-Memoh-Tenant-Id", iampub.NewTenantID().String())
	_, err := authn.Authenticate(req)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, "auth.invalid_tenant_header")
	apperrtest.RequireViolation(t, err, "x_memoh_tenant_id", apperr.ViolationDuplicate)

	emptyReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	emptyReq.Header.Set("X-Memoh-Tenant-Id", "   ")
	_, err = authn.Authenticate(emptyReq)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, "auth.invalid_tenant_header")
	apperrtest.RequireViolation(t, err, "x_memoh_tenant_id", apperr.ViolationRequired)

	for _, bad := range []string{
		"not-a-tenant-id",
		uuid.NewV4().String(),
		iampub.NewUserID().String(),
		"tnt_00000000000000000000000000",
	} {
		badReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		badReq.Header.Set("X-Memoh-Tenant-Id", bad)
		_, err = authn.Authenticate(badReq)
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, "auth.invalid_tenant_header")
		apperrtest.RequireViolation(t, err, "x_memoh_tenant_id", apperr.ViolationInvalidFormat)
	}

	defaultTenant := uuid.NewV7()
	foreignTenant := uuid.NewV7()
	actorID := uuid.NewV7()
	validSession := strings.Repeat("S", iampub.SessionTokenLength)

	initialized := true
	var observedReq iampub.CredentialRequest
	resolver := authResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		observedReq = in
		if in.Token != validSession {
			return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid session")
		}
		ac := authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			ActorID:        actorID,
			CredentialKind: authctx.CredentialSession,
			Permissions:    []authctx.Permission{authctx.SelfRead},
		}
		if in.TenantSupplied && in.TenantID == defaultTenant {
			ac.TenantID = defaultTenant
			ac.Permissions = append(ac.Permissions, iampub.PermTenantRead)
		}
		return ac, nil
	})
	singleAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		SingleTenant: true,
		DefaultTenantID: func(context.Context) (uuid.UUID, bool, error) {
			return defaultTenant, initialized, nil
		},
	}, resolver)

	reqOmitted := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqOmitted.Header.Set("Cookie", "__Host-memoh_sid="+validSession)
	resOmitted, err := singleAuth.Authenticate(reqOmitted)
	if err != nil || !observedReq.TenantSupplied || observedReq.TenantID != defaultTenant || resOmitted.Context.TenantID != defaultTenant {
		t.Fatalf("omitted tenant header = (%+v, observed=%+v, err=%v)", resOmitted.Context, observedReq, err)
	}

	reqMatching := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqMatching.Header.Set("Cookie", "__Host-memoh_sid="+validSession)
	reqMatching.Header.Set(httpkit.DefaultTenantHeader, iampub.TenantIDFromUUID(defaultTenant).String())
	resMatch, err := singleAuth.Authenticate(reqMatching)
	if err != nil || resMatch.Context.TenantID != defaultTenant {
		t.Fatalf("matching tenant header = (%+v, err=%v), want TenantID=%s", resMatch.Context, err, defaultTenant)
	}

	reqForeign := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqForeign.Header.Set("Cookie", "__Host-memoh_sid="+validSession)
	reqForeign.Header.Set(httpkit.DefaultTenantHeader, iampub.TenantIDFromUUID(foreignTenant).String())
	_, err = singleAuth.Authenticate(reqForeign)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied {
		t.Fatalf("expected PermissionDenied for foreign tenant header in single_tenant, got %v", err)
	}

	reqStaleForeign := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqStaleForeign.Header.Set("Cookie", "__Host-memoh_sid="+strings.Repeat("Z", iampub.SessionTokenLength))
	reqStaleForeign.Header.Set(httpkit.DefaultTenantHeader, iampub.TenantIDFromUUID(foreignTenant).String())
	_, err = singleAuth.Authenticate(reqStaleForeign)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindUnauthenticated {
		t.Fatalf("expected Unauthenticated for stale cookie with foreign tenant header, got %v", err)
	}

	initialized = false
	resPreInit, err := singleAuth.Authenticate(reqOmitted)
	if err != nil || resPreInit.Context.TenantID != uuid.Nil() {
		t.Fatalf("pre-init omitted header = (%+v, %v), want nil TenantID", resPreInit.Context, err)
	}
	_, err = singleAuth.Authenticate(reqMatching)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied {
		t.Fatalf("expected PermissionDenied for explicit tenant header before single-tenant init, got %v", err)
	}
}

func TestPublicAuthenticatorRejectsSyntheticDevTokens(t *testing.T) {
	t.Parallel()

	pubAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, nil)

	const (
		actorUUID  = "01950000-0000-7000-8000-000000000001"
		tenantUUID = "01950000-0000-7000-8000-000000000010"
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	req.Header.Set("Authorization", "Bearer dev:"+actorUUID+":"+tenantUUID+":OWNER")
	if _, err := pubAuth.Authenticate(req); err == nil {
		t.Fatal("expected synthetic Bearer dev:... customer token to be rejected")
	}

	staffReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	staffReq.Header.Set("Authorization", "Bearer dev-staff:"+actorUUID+":SUPERADMIN")
	if _, err := pubAuth.Authenticate(staffReq); err == nil {
		t.Fatal("expected synthetic Bearer dev-staff:... token to be rejected on public plane")
	}
}

func TestPublicAuthenticatorHonorsConfiguredTenantHeader(t *testing.T) {
	t.Parallel()

	pat, _, _, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()

	authn := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		TenantHeader: "X-Custom-Tenant-Id",
	}, authResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		if !in.TenantSupplied || in.TenantID != tenantID {
			t.Errorf("expected custom tenant header to resolve tenant %s, got supplied=%v id=%s", tenantID, in.TenantSupplied, in.TenantID)
		}
		return authctx.AuthContext{
			Plane:          authctx.PlaneMachine,
			ActorID:        actorID,
			TenantID:       tenantID,
			CredentialKind: authctx.CredentialPAT,
			Permissions:    []authctx.Permission{iampub.PermTenantRead},
		}, nil
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	req.Header.Set("Authorization", "Bearer "+pat)
	req.Header.Set("X-Custom-Tenant-Id", iampub.TenantIDFromUUID(tenantID).String())
	authRes, err := authn.Authenticate(req)
	if err != nil {
		t.Fatalf("Authenticate with custom TenantHeader failed: %v", err)
	}
	if authRes.Context.TenantID != tenantID {
		t.Fatalf("resolved TenantID = %s, want %s", authRes.Context.TenantID, tenantID)
	}
}

func TestPublicAuthCredentialSourcesAndTenantBinding(t *testing.T) {
	t.Parallel()
	key, _, _, err := crypto.GenerateStructuredToken("mc_tk_live", 0)
	if err != nil {
		t.Fatal(err)
	}
	pat, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	invite, _, _, err := crypto.GenerateStructuredToken(iampub.TenantInvitationTokenPrefix, 0)
	if err != nil {
		t.Fatal(err)
	}
	tampered := "xc" + key[2:]
	const secure = "__Host-memoh_sid"
	const local = "memoh_sid"
	session := strings.Repeat("A", iampub.SessionTokenLength)
	localSession := strings.Repeat("b", iampub.SessionTokenLength)
	tenant := uuid.NewV4()
	mismatch := uuid.NewV4()
	actor := uuid.NewV4()

	for _, tc := range []struct {
		name, auth, cookie, header       string
		local, supplied, reject          bool
		kind                             authctx.CredentialKind
		token                            string
		requestedTenant, effectiveTenant uuid.UUID
	}{
		{name: "none"},
		{name: "secure cookie", cookie: secure + "=" + session, kind: authctx.CredentialSession, token: session},
		{name: "local cookie", cookie: local + "=" + localSession, local: true, kind: authctx.CredentialSession, token: localSession},
		{name: "prefer secure cookie locally", cookie: local + "=" + localSession + "; " + secure + "=" + session, local: true, kind: authctx.CredentialSession, token: session},
		{name: "ignore local cookie on HTTPS", cookie: local + "=" + localSession},
		{name: "opaque bearer", auth: "Bearer " + session, cookie: secure + "=" + session, reject: true},
		{name: "machine cookie", cookie: secure + "=" + key, reject: true},
		{name: "explicit empty bearer", auth: "Bearer", cookie: secure + "=" + session, reject: true},
		{name: "malformed bearer", auth: "Bearer " + tampered, cookie: secure + "=" + session, reject: true},
		{name: "invalid tenant key CRC skips resolver", auth: "Bearer " + corruptCredentialCRC(key), reject: true},
		{name: "invalid PAT CRC skips resolver", auth: "Bearer " + corruptCredentialCRC(pat), reject: true},
		{name: "unrecognized structured token", auth: "Bearer " + invite, reject: true},
		{name: "key bearer overrides cookie", auth: "bEaReR " + key, cookie: secure + "=" + session, kind: authctx.CredentialTenantAPIKey, token: key, effectiveTenant: tenant},
		{name: "key mismatched tenant", auth: "Bearer " + key, header: iampub.FormatTenantID(mismatch), supplied: true, requestedTenant: mismatch, kind: authctx.CredentialTenantAPIKey, token: key},
		{name: "key bare UUID tenant rejected", auth: "Bearer " + key, header: tenant.String(), supplied: true, reject: true},
		{name: "key wrong prefix tenant rejected", auth: "Bearer " + key, header: iampub.FormatUserID(tenant), supplied: true, reject: true},
		{name: "key malformed tenant rejected", auth: "Bearer " + key, header: "bad", supplied: true, reject: true},
		{name: "key explicit empty tenant rejected", auth: "Bearer " + key, header: " ", supplied: true, reject: true},
		{name: "PAT matching tenant", auth: "Bearer " + pat, header: iampub.FormatTenantID(tenant), supplied: true, requestedTenant: tenant, effectiveTenant: tenant, kind: authctx.CredentialPAT, token: pat},
		{name: "PAT bare UUID tenant rejected", auth: "Bearer " + pat, header: tenant.String(), supplied: true, reject: true},
		{name: "PAT no implicit tenant", auth: "Bearer " + pat, kind: authctx.CredentialPAT, token: pat},
		{name: "tenant ID returned by RPC", auth: "Bearer " + pat, header: iampub.TenantIDFromUUID(tenant).String(), supplied: true, requestedTenant: tenant, effectiveTenant: tenant, kind: authctx.CredentialPAT, token: pat},
		{name: "session explicit tenant", cookie: secure + "=" + session, header: iampub.FormatTenantID(tenant), supplied: true, requestedTenant: tenant, effectiveTenant: tenant, kind: authctx.CredentialSession, token: session},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls int
			authn := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, authResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
				calls++
				if in.Kind != tc.kind || in.Token != tc.token || in.TenantSupplied != tc.supplied || in.TenantID != tc.requestedTenant {
					t.Error("resolver received incorrect credential source, kind, or requested tenant")
				}
				plane := authctx.PlaneMachine
				if in.Kind == authctx.CredentialSession {
					plane = authctx.PlaneCustomer
				}
				return authctx.AuthContext{Plane: plane, ActorID: actor, TenantID: tenant, CredentialKind: in.Kind, Permissions: []authctx.Permission{iampub.PermTenantRead}}, nil
			}))
			ctx := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{LocalPlainHTTP: tc.local})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
			if tc.cookie != "" {
				req.Header.Set("Cookie", tc.cookie)
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.supplied {
				req.Header.Set("X-Memoh-Tenant-Id", tc.header)
			}
			authRes, err := authn.Authenticate(req)
			if tc.reject {
				if err == nil || calls != 0 {
					t.Fatalf("precheck error = %v, resolver calls = %d", err, calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			ac := authRes.Context
			if tc.kind == "" {
				if ac.Plane != authctx.PlaneAnonymous || calls != 0 {
					t.Fatal("no credential should resolve anonymously without I/O")
				}
				return
			}
			if calls != 1 || ac.CredentialKind != tc.kind || ac.TenantID != tc.effectiveTenant || (ac.TenantID == uuid.Nil() && len(ac.Permissions) != 0) {
				t.Fatalf("unexpected resolved context: %+v, calls=%d", ac, calls)
			}
		})
	}
}

func corruptCredentialCRC(token string) string {
	last := "0"
	if token[len(token)-1] == '0' {
		last = "1"
	}
	return token[:len(token)-1] + last
}
