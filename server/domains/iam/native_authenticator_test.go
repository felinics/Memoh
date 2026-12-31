package iam_test

import (
	"context"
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

func TestPublicAuthenticatorNativeRootGrantAndShortTicketIsolation(t *testing.T) {
	t.Parallel()

	mint := func(prefix string) string {
		t.Helper()
		tok, _, _, err := crypto.GenerateStructuredToken(prefix, 32)
		if err != nil {
			t.Fatalf("GenerateStructuredToken(%q): %v", prefix, err)
		}
		return tok
	}

	rootGrant := mint("mc_ng_live")
	apiTicket := mint("mc_nta_live")
	connTicket := mint("mc_ntc_live")
	linkTicket := mint("mc_ntl_live")
	browserSess := strings.Repeat("S", iampub.SessionTokenLength)

	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	nativeSessionID := iampub.NewSessionID().String()

	// 1. Native root grant is allowed ONLY on the 3 exact POST NativeSessionService manage RPCs,
	// never on any business RPC, GET, escaped path, or browser cookie.
	var resolverCalls int
	rootResolver := authResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		resolverCalls++
		if !in.NativeRootGrant || in.Kind != authctx.CredentialMachine || in.TenantSupplied {
			t.Errorf("unexpected root grant request: %+v", in)
		}
		return authctx.AuthContext{
			Plane:          authctx.PlaneMachine,
			CredentialKind: authctx.CredentialMachine,
			CredentialID:   nativeSessionID,
			SessionID:      nativeSessionID,
			ActorID:        userID,
			Permissions:    []authctx.Permission{iampub.PermNativeSessionManage},
		}, nil
	})
	apiAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{}, rootResolver)

	for _, proc := range []string{
		iamv1connect.NativeSessionServiceIssueNativeTicketProcedure,
		iamv1connect.NativeSessionServiceSwitchNativeTeamProcedure,
		iamv1connect.NativeSessionServiceRevokeNativeSessionProcedure,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+proc, nil)
		req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+rootGrant)
		req.Header.Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(tenantID))
		res, err := apiAuth.Authenticate(req)
		if err != nil {
			t.Fatalf("root grant on %s failed: %v", proc, err)
		}
		if res.Activity != nil {
			t.Fatalf("root grant on %s must never attach browser session activity", proc)
		}
		if res.Context.Plane != authctx.PlaneMachine || res.Context.CredentialKind != authctx.CredentialMachine ||
			res.Context.SessionID != nativeSessionID || !slices.Equal(res.Context.Permissions, []authctx.Permission{iampub.PermNativeSessionManage}) {
			t.Fatalf("root grant AuthContext on %s = %+v", proc, res.Context)
		}
	}

	callsBeforeRejects := resolverCalls
	for _, tc := range []struct {
		name   string
		method string
		path   string
		cookie string
		bearer string
	}{
		{name: "root_on_get_me", method: http.MethodPost, path: iamv1connect.AccountServiceGetMeProcedure, bearer: rootGrant},
		{name: "root_on_get_tenant", method: http.MethodPost, path: iamv1connect.TenantServiceGetCurrentTenantProcedure, bearer: rootGrant},
		{name: "root_on_approve_native", method: http.MethodPost, path: iamv1connect.NativeSessionServiceApproveNativeLoginProcedure, bearer: rootGrant},
		{name: "root_on_get_method", method: http.MethodGet, path: iamv1connect.NativeSessionServiceIssueNativeTicketProcedure, bearer: rootGrant},
		{name: "root_on_escaped_path", method: http.MethodPost, path: strings.Replace(iamv1connect.NativeSessionServiceIssueNativeTicketProcedure, "/IssueNativeTicket", "%2FIssueNativeTicket", 1), bearer: rootGrant},
		{name: "root_in_browser_cookie", method: http.MethodPost, path: iamv1connect.AccountServiceGetMeProcedure, cookie: rootGrant},
		{name: "api_ticket_in_browser_cookie", method: http.MethodPost, path: iamv1connect.AccountServiceGetMeProcedure, cookie: apiTicket},
		{name: "connector_ticket_in_browser_cookie", method: http.MethodPost, path: iamv1connect.AccountServiceGetMeProcedure, cookie: connTicket},
		{name: "link_ticket_in_browser_cookie", method: http.MethodPost, path: iamv1connect.AccountServiceGetMeProcedure, cookie: linkTicket},
		{name: "connector_ticket_on_api_plane", method: http.MethodPost, path: iamv1connect.TenantServiceGetCurrentTenantProcedure, bearer: connTicket},
		{name: "link_ticket_on_api_plane", method: http.MethodPost, path: iamv1connect.TenantServiceGetCurrentTenantProcedure, bearer: linkTicket},
		{name: "browser_token_as_bearer", method: http.MethodPost, path: iamv1connect.AccountServiceGetMeProcedure, bearer: browserSess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, "https://api.example.com"+tc.path, nil)
			if tc.bearer != "" {
				req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+tc.bearer)
			}
			if tc.cookie != "" {
				req.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+tc.cookie)
			}
			_, err := apiAuth.Authenticate(req)
			_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
		})
	}
	if resolverCalls != callsBeforeRejects {
		t.Fatalf("expected zero DB resolver calls on rejected tokens/routes, got %d extra calls", resolverCalls-callsBeforeRejects)
	}

	// 2. Native API ticket projects to PlaneCustomer + CredentialSession with frontend-equivalent MEMBER permissions
	// and NEVER attaches a browser session cookie renewal callback even if a resolver returns an activity recorder.
	memberPerms := append([]authctx.Permission{authctx.SelfRead}, iampub.PermissionsForRole(iampub.RoleMember)...)
	ticketRes := &stubActivityResolver{
		ac: authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			CredentialID:   nativeSessionID,
			SessionID:      nativeSessionID,
			ActorID:        userID,
			TenantID:       tenantID,
			Permissions:    memberPerms,
		},
		activityResult: iampub.SessionActivityResult{Renewed: true, ExpiresAt: time.Now().UTC().Add(time.Hour)},
	}
	apiTicketAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		NativeTicketAudiences: []iampub.NativeTicketAudience{iampub.NativeTicketAudienceAPI, iampub.NativeTicketAudienceLink}, // LINK must still be ignored!
	}, ticketRes)

	apiReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	apiReq.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+apiTicket)
	apiReq.Header.Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(tenantID))
	authRes, err := apiTicketAuth.Authenticate(apiReq)
	if err != nil {
		t.Fatalf("API native ticket Authenticate failed: %v", err)
	}
	if authRes.Activity != nil {
		t.Fatal("API native ticket must never attach browser session activity or set Set-Cookie")
	}
	if authRes.Context.Plane != authctx.PlaneCustomer || authRes.Context.CredentialKind != authctx.CredentialSession ||
		authRes.Context.ActorID != userID || authRes.Context.SessionID != nativeSessionID || authRes.Context.CredentialID != nativeSessionID ||
		authRes.Context.TenantID != tenantID {
		t.Fatalf("unexpected API native ticket AuthContext: %+v", authRes.Context)
	}
	if slices.Contains(authRes.Context.Permissions, iampub.PermTenantWrite) || slices.Contains(authRes.Context.Permissions, iampub.PermNativeSessionManage) {
		t.Fatalf("MEMBER native ticket must not gain admin or root permissions: %v", authRes.Context.Permissions)
	}

	// Even if LINK was passed in config, LINK must NEVER be accepted as a user business ticket.
	linkReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com"+iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	linkReq.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+linkTicket)
	_, err = apiTicketAuth.Authenticate(linkReq)
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// 3. Connector-only plane accepts CONNECTOR tickets and rejects API tickets and root grants.
	var observedAudience iampub.NativeTicketAudience
	connAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		NativeTicketAudiences: []iampub.NativeTicketAudience{iampub.NativeTicketAudienceConnector},
	}, authResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		observedAudience = in.NativeTicketAudience
		return authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			CredentialID:   nativeSessionID,
			SessionID:      nativeSessionID,
			ActorID:        userID,
			TenantID:       tenantID,
			Permissions:    memberPerms,
		}, nil
	}))

	connReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://conn.example.com/memoh.workspace.v1.WorkspaceService/Watch", nil)
	connReq.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+connTicket)
	connReq.Header.Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(tenantID))
	connRes, err := connAuth.Authenticate(connReq)
	if err != nil || observedAudience != iampub.NativeTicketAudienceConnector || connRes.Activity != nil {
		t.Fatalf("CONNECTOR ticket on connector plane = (%+v, aud=%q, err=%v)", connRes, observedAudience, err)
	}

	apiOnConnReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://conn.example.com/memoh.workspace.v1.WorkspaceService/Watch", nil)
	apiOnConnReq.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+apiTicket)
	_, err = connAuth.Authenticate(apiOnConnReq)
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// 4. Route-aware NativeTicketAudienceResolver separates API vs CONNECTOR routes on AllInOne hosts.
	allInOneAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		NativeTicketAudienceResolver: func(r *http.Request) iampub.NativeTicketAudience {
			if strings.HasPrefix(r.URL.Path, "/memoh.workspace.v1.StreamService/") {
				return iampub.NativeTicketAudienceConnector
			}
			return iampub.NativeTicketAudienceAPI
		},
	}, ticketRes)
	streamWithAPI := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://app.example.com/memoh.workspace.v1.StreamService/Attach", nil)
	streamWithAPI.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+apiTicket)
	_, err = allInOneAuth.Authenticate(streamWithAPI)
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	streamWithConn := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://app.example.com/memoh.workspace.v1.StreamService/Attach", nil)
	streamWithConn.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+connTicket)
	streamWithConn.Header.Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(tenantID))
	if _, err := allInOneAuth.Authenticate(streamWithConn); err != nil {
		t.Fatalf("CONNECTOR ticket on stream route failed: %v", err)
	}
}
