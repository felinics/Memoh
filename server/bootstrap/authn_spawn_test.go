package bootstrap_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestScriptSpawnAuthenticatesOnce(t *testing.T) {
	t.Parallel()
	// Stop at missing persistence after authentication and command parsing.
	module, err := workspace.New(workspace.DefaultConfig(), workspace.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = module.Close() })
	router := httpkit.NewRouter()
	module.RegisterPublic(rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER), router)
	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	ac := terminalCustomer()
	ac.TenantStatus = string(iampub.TenantActive)
	for _, script := range []string{"true", "echo hello | cat"} {
		t.Run(script, func(t *testing.T) {
			resolver := &stubActivityResolver{ac: ac}
			auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
				SessionCookieName: cfg.IAM.SessionCookieName,
				TenantHeader:      cfg.Edge.TenantHeader,
			}, resolver)
			edge := httpkit.EdgeMiddleware(router, cfg.Edge, auth, nil)
			body := `{"workspaceId":"` + workspacepub.NewWorkspaceID().String() + `","script":"` + script + `"}`
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, terminalOrigin+workspacev1connect.ProcessControlServiceSpawnProcessProcedure, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(httpkit.HeaderOrigin, terminalOrigin)
			req.Header.Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(ac.TenantID))
			req.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+strings.Repeat("A", iampub.SessionTokenLength))
			rec := httptest.NewRecorder()
			edge.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError || resolver.resolveCalls != 1 || resolver.recorderInvoked != 0 {
				t.Fatalf("status=%d, login checks=%d, activity=%d", rec.Code, resolver.resolveCalls, resolver.recorderInvoked)
			}
		})
	}
}

func TestSpawnLoginDefersSessionActivity(t *testing.T) {
	t.Parallel()
	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	resolver := &stubActivityResolver{ac: terminalCustomer()}
	auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		SessionCookieName: cfg.IAM.SessionCookieName,
		TenantHeader:      cfg.Edge.TenantHeader,
	}, resolver)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, workspacev1connect.ProcessControlServiceSpawnProcessProcedure, nil)
	req.Header.Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(resolver.ac.TenantID))
	req.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+strings.Repeat("A", iampub.SessionTokenLength))
	result, err := auth.Authenticate(req)
	if err != nil || result.Activity == nil || result.Context.SessionID != resolver.ac.SessionID {
		t.Fatalf("expected only the authenticated browser session and deferred activity: %v", err)
	}
	cancel()
	if resolver.resolveCalls != 1 || resolver.recorderInvoked != 0 {
		t.Fatal("spawn reused or renewed the original login")
	}
}
