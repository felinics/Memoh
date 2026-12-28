package bootstrap_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const terminalOrigin = "https://terminal.example.com"

type processTransport func(*http.Request) (*http.Response, error)

func terminalCustomer() authctx.AuthContext {
	session := iampub.NewSessionID().String()
	return authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession, CredentialID: session, SessionID: session,
		ActorID: uuid.NewV7(), TenantID: uuid.NewV7(), Permissions: []authctx.Permission{workspacepub.PermUse},
	}
}

func TestToolCredentialRoute(t *testing.T) {
	t.Parallel()
	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	user := &stubActivityResolver{ac: terminalCustomer()}
	grant := authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialMachine,
		ActorID: uuid.NewV7(), TenantID: user.ac.TenantID, Permissions: []authctx.Permission{workspacepub.PermTool},
	}
	const path = workspacev1connect.ToolServiceRunProcedure
	calls := 0
	tool := stubMachineAuthenticator{
		matches: func(s string) bool { return s == "terminal" },
		authenticate: func(context.Context, string) (authctx.AuthContext, error) {
			calls++
			return grant, nil
		},
	}
	machine := stubMachineAuthenticator{
		matches: func(s string) bool { return s == "daemon" },
		authenticate: func(context.Context, string) (authctx.AuthContext, error) {
			t.Fatal("tool request reached the daemon resolver")
			return authctx.AuthContext{}, nil
		},
	}
	auth := bootstrap.NewPublicAuthenticator(cfg, user, bootstrap.WithToolAuthenticator(tool), bootstrap.WithMachineAuthenticator(machine))
	for _, tc := range []struct{ method, route, token string }{
		{http.MethodPost, path, ""},
		{http.MethodPost, path, "daemon"},
		{http.MethodGet, path, "terminal"},
		{http.MethodPost, strings.Replace(path, "/Run", "%2FRun", 1), "terminal"},
		{http.MethodPost, workspacev1connect.ProcessControlServiceSpawnProcessProcedure, "terminal"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), tc.method, terminalOrigin+tc.route, nil)
		r.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+strings.Repeat("A", iampub.SessionTokenLength))
		if tc.token != "" {
			r.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+tc.token)
		}
		if _, err := auth.Authenticate(r); err == nil || calls != 0 || user.resolveCalls != 0 {
			t.Fatalf("unexpected credential resolution for %s %s", tc.method, tc.route)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, terminalOrigin+path, nil)
	r.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+"terminal")
	result, err := auth.Authenticate(r)
	if err != nil || calls != 1 || result.Activity != nil || result.Context.TenantID != grant.TenantID ||
		result.Context.ActorID != grant.ActorID || !slices.Equal(result.Context.Permissions, grant.Permissions) {
		t.Fatalf("tool identity not preserved: %v", err)
	}
}

func (f processTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func requireProcessHTTP(ctx context.Context, t *testing.T, method string, status int) {
	t.Helper()
	info, ok := connecthttp.ClientInfoForContext(ctx)
	if !ok || info.HTTPMethod() != method || info.ResponseStatus() != status {
		t.Fatalf("expected %s HTTP %d, got %v", method, status, info)
	}
}

func TestConnectorProcessControlTransport(t *testing.T) {
	t.Parallel()
	cfg, asm := bootstrap.NewTestConnector(t)
	ac := terminalCustomer()
	session := strings.Repeat("A", iampub.SessionTokenLength)
	resolver := credentialResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		if in.Token != session || in.Kind != ac.CredentialKind || !in.TenantSupplied || in.TenantID != ac.TenantID || in.AllowPendingDeletionTenant {
			t.Error("unexpected credential or tenant sent to IAM")
		}
		return ac, nil
	})
	srv := httptest.NewTestServer(t, bootstrap.NewHTTPServersWithCredentialResolver(cfg, asm, nil, resolver).Public.Handler)
	client := &http.Client{Transport: processTransport(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Header.Set(httpkit.HeaderCookie, iampub.HostSessionCookieName+"="+session)
		r.Header.Set(httpkit.HeaderOrigin, terminalOrigin)
		r.Header.Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(ac.TenantID))
		return srv.Client().Transport.RoundTrip(r)
	})}
	ws := rpckit.NewClient(client, terminalOrigin, connecthttp.WithWebSocket())
	post := rpckit.NewClient(client, terminalOrigin)
	for _, path := range bootstrap.UnaryProcessProcedures() {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, _ = connect.NewClientContext(ctx)
			stream, err := ws.CallClientStream(ctx, connect.Spec{Procedure: path, StreamType: connect.StreamTypeBidi})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			if err = stream.SendHeaders(); err == nil {
				t.Fatal("unary procedure accepted a WebSocket upgrade")
			}
			requireProcessHTTP(ctx, t, http.MethodGet, http.StatusBadRequest)
			var req proto.Message = &emptypb.Empty{}
			if path == workspacev1connect.ProcessControlServiceSendInputProcedure {
				req = &workspacev1.SendInputRequest{Data: make([]byte, (128<<10)+1)}
			}
			ctx, _ = connect.NewClientContext(ctx)
			err = post.CallUnary(ctx, connect.Spec{Procedure: path, StreamType: connect.StreamTypeUnary}, req, &emptypb.Empty{})
			rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, workspacepub.CodeInvalidInput)
			requireProcessHTTP(ctx, t, http.MethodPost, http.StatusBadRequest)
		})
	}
}
