package cliapp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

type foregroundBindingServer struct {
	workspacev1connect.UnimplementedWorkspaceServiceHandler
	workspacev1connect.UnimplementedWorkspaceNativeBindingServiceHandler
	bind atomic.Pointer[workspacev1.BindWorkspaceNativeSessionRequest]
}

type foregroundBindingOutput struct {
	bound chan struct{}
}

func (*foregroundBindingServer) GetWorkspace(context.Context, *workspacev1.GetWorkspaceRequest) (*workspacev1.GetWorkspaceResponse, error) {
	return &workspacev1.GetWorkspaceResponse{Workspace: &workspacev1.Workspace{
		Id:         replaceNewWS,
		Lifecycle:  workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED,
		OwnerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
	}}, nil
}

func (*foregroundBindingServer) GetWorkspaceNativeBinding(context.Context, *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
	return &workspacev1.GetWorkspaceNativeBindingResponse{WorkspaceId: replaceNewWS}, nil
}

func (s *foregroundBindingServer) BindWorkspaceNativeSession(_ context.Context, req *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
	s.bind.Store(req)
	return &workspacev1.BindWorkspaceNativeSessionResponse{Bound: true, WorkspaceId: replaceNewWS, CredentialId: "wcr_new"}, nil
}

func (o foregroundBindingOutput) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("Workspace: Bound")) {
		close(o.bound)
	}
	return len(p), nil
}

func (o foregroundBindingOutput) run(ctx context.Context, inst *installation, r registration, cfg config, _ string, _ io.Writer, _ func(string) (string, bool)) error {
	inst.close()
	host, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir: cfg.serviceDir, defaultServer: r.Server, tenantID: r.TenantID, ownerScope: r.OwnerScope,
		remote: staticTicketRemote{token: "synthetic-ticket"},
		localWorkspace: &owneripc.LocalWorkspaceInfo{
			WorkspaceID: r.Workspace, APIBase: r.Server, ConnectorBase: r.Connector,
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = host.Close(context.WithoutCancel(ctx)) }()
	changed := host.LinkBindingChangedChan()
	if err := host.PublishIPC(nil); err != nil { //nolint:contextcheck // PublishIPC takes no context; the foreground runner closes the host on exit.
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		gen := host.beginLinkAttempt("wcr_new")
		host.markLinkConnected(gen)
		host.markLinkReady(gen, "wcr_new")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.bound:
		return nil
	}
}

func TestForegroundReplacementBindsConfirmedSession(t *testing.T) {
	f := newLinuxHostingFixture(t)
	pair := &fakePairingServer{onRedeem: func(req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
		return &workspacev1.RedeemWorkspaceEnrollmentResponse{
			WorkspaceId: replaceNewWS, WorkspaceName: req.GetName(), TenantId: "tnt_1",
			OwnerScope: req.GetOwnerScope(), AttemptId: req.GetAttemptId(),
		}, nil
	}}
	binding := &foregroundBindingServer{}
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, pair)
	workspacev1connect.RegisterWorkspaceServiceHandler(rpc, binding)
	workspacev1connect.RegisterWorkspaceNativeBindingServiceHandler(rpc, binding)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	old := registration{Server: srv.URL, Connector: srv.URL, Workspace: replaceOldWS, Workdir: f.project}
	if err := f.local.write(old); err != nil {
		t.Fatal(err)
	}
	seedTestOwnerLinkBinding(t, f.serviceDir, srv.URL, replaceOldWS, "wcr_old")
	f.local.confirm = func(context.Context, replacementSummary) error { return nil }
	f.local.purgeLegacyTarget = func(context.Context, string, string) (vault.PurgeResult, error) {
		return vault.PurgeResult{}, nil
	}
	out := foregroundBindingOutput{bound: make(chan struct{})}
	f.local.hosting.runForeground = out.run
	p := pairing{
		authorization: &setupAuthorization{sessionID: "ses_1", teamID: "tnt_1"},
		scope:         workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:        srv.URL, connector: srv.URL, name: "foreground", workdir: f.project, foreground: true,
	}
	f.local.confirmedSession = p.authorization.sessionID
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var diag bytes.Buffer
	active, outcome, err := f.local.setupMachineReopen(ctx, p, credentialPipe(t, enrollmentToken(t)+"\n"), out, &diag)
	if active != nil {
		active.close()
	}
	if err != nil {
		t.Fatalf("foreground setup: %v: %s", err, diag.String())
	}
	if !outcome.wasForeground || !outcome.wasReplacement || pair.calls.Load() != 1 {
		t.Fatal("expected one foreground replacement")
	}
	req := binding.bind.Load()
	if req.GetWorkspaceId() != replaceNewWS || req.GetNativeSessionId() != p.authorization.sessionID ||
		req.GetReplaceSessionWorkspaceId() != replaceOldWS || req.GetReplaceSessionCredentialId() != "wcr_old" {
		t.Fatal("foreground binding did not submit the confirmed replacement IDs")
	}
}

func TestHostingRejectsPortalEnrollmentSecrets(t *testing.T) {
	t.Parallel()
	const path = "/tmp/mc_penr_test_example/bin"
	if !containsSecretMaterial(path) || safeRuntimeText(path, 256) {
		t.Fatal("hosting accepted a portal enrollment code in runtime text")
	}
	values := map[string]string{"PATH": "/tmp/MC_PENR_test_example/bin", "LANG": "C"}
	env := detachedChildEnv(func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	})
	if !slices.Equal(env, []string{"LANG=C"}) {
		t.Fatal("detached environment must omit portal codes and preserve safe values")
	}
}
