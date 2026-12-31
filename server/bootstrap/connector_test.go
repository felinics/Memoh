package bootstrap

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/grpcreflect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/clientconnector"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type (
	workspaceScanReader struct{ calls int }

	stubWorkspaceOps struct{ sessionpub.WorkspaceOperations }

	fakeACPBridge struct {
		open func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error)
	}

	fakeACPSession struct {
		inCh    chan string
		outCh   chan string
		closed  chan struct{}
		once    sync.Once
		closes  atomic.Int32
		onClose func(context.Context) error
	}
)

func (r *workspaceScanReader) WithinSystemRead(context.Context, func(context.Context, db.GlobalReader) error) error {
	r.calls++
	return nil
}

func TestWorkspaceDoesNotScanTenantsAtStartup(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		deps InfraDeps
	}{
		{name: "API with system reader", deps: InfraDeps{Pool: new(db.Pool), SystemReader: new(workspaceScanReader)}},
		{name: "application pool only", deps: InfraDeps{Pool: new(db.Pool)}},
		{name: "API without application pool", deps: InfraDeps{SystemReader: new(workspaceScanReader)}},
		{name: "dedicated worker pool", deps: InfraDeps{WorkerPool: new(db.Pool), SystemReader: new(workspaceScanReader)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := resolveCoreInfra(tc.deps).systemReader
			if reader != tc.deps.SystemReader {
				t.Fatal("unexpected system reader selection")
			}
			mod, err := resolveWorkspaceModule(coreConfigs{}, tc.deps, &liveIAMPort{}, &liveIAMPort{}, events.NewTxPublisher(nil), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := mod.Close(); err != nil {
				t.Fatal(err)
			}
			if probe, ok := reader.(*workspaceScanReader); ok && probe.calls != 0 {
				t.Errorf("unexpected cross-tenant scans = %d", probe.calls)
			}
		})
	}
}

func TestEveryHostChecksWorkspaceBindings(t *testing.T) {
	t.Parallel()
	for _, role := range []app.Role{app.RoleCombined, app.RoleBusinessAPI, app.RoleClientConnector} {
		cfgs := coreConfigs{role: role}
		mod, err := resolveWorkspaceModule(cfgs, InfraDeps{}, &liveIAMPort{}, &liveIAMPort{}, events.NewTxPublisher(nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mod.Close() })
		deps := agentSessionDependencies(cfgs, InfraDeps{}, nil, Extension{}.AgentSession, mod)
		if deps.Role != role || deps.CheckWorkspaceBinding == nil || deps.CheckMemberWorkspaceBinding == nil {
			t.Fatalf("role %d opens conversations without a workspace check", role)
		}
		// The registry rejects a missing identity before reading storage.
		err = deps.CheckMemberWorkspaceBinding(t.Context(), uuid.Nil(), uuid.Nil(), workspacepub.NewWorkspaceID())
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	}
}

func connectorConfig() (APIConfig, Extension) {
	cfg := DefaultAPIConfig()
	cfg.Env = "local"
	cfg.InternalRPC.Enabled = true
	cfg.InternalRPC.HTTP.Addr = "127.0.0.1:19090"
	cfg.InternalRPC.SharedSecret = config.NewSecret(rand.Text() + rand.Text())
	return cfg, Extension{Role: app.RoleClientConnector, WorkspaceOperationsServer: clientconnector.ServerConfig{
		SharedSecret: config.NewSecret(rand.Text() + rand.Text()),
	}}
}

func assembleTestHost(t *testing.T, cfg APIConfig, role Extension) *Assembly {
	t.Helper()
	asm, err := AssembleWithExtension(cfg, InfraDeps{}, role)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := asm.Close(); err != nil {
			t.Error(err)
		}
	})
	return asm
}

// NewTestConnector shares the offline connector fixture with the public edge tests.
func NewTestConnector(t *testing.T) (APIConfig, *Assembly) {
	t.Helper()
	cfg, ext := connectorConfig()
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	return cfg, assembleTestHost(t, cfg, ext)
}

// UnaryProcessProcedures lists the process RPCs that must remain HTTP-only.
func UnaryProcessProcedures() []string {
	return []string{
		workspacev1connect.ProcessControlServiceSpawnProcessProcedure,
		workspacev1connect.ProcessControlServiceGetProcessProcedure,
		workspacev1connect.ProcessControlServiceKillProcessProcedure,
		workspacev1connect.ProcessControlServiceReadOutputProcedure,
		workspacev1connect.ProcessControlServiceSendInputProcedure,
	}
}

func workspaceOperationProcedures() []string {
	return []string{
		operationsv1connect.WorkspaceOperationsServiceWorkspaceCapabilitiesProcedure,
		operationsv1connect.WorkspaceOperationsServiceIssueConnectCommandProcedure,
		operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure,
		operationsv1connect.WorkspaceOperationsServiceStartExecutionProcedure,
		operationsv1connect.WorkspaceOperationsServiceWriteStdinProcedure,
		operationsv1connect.WorkspaceOperationsServiceInspectExecutionProcedure,
		operationsv1connect.WorkspaceOperationsServiceStopExecutionProcedure,
		operationsv1connect.WorkspaceOperationsServiceReadOutputProcedure,
		operationsv1connect.WorkspaceOperationsServiceApplyPatchProcedure,
	}
}

func TestClientConnectorSurfaces(t *testing.T) {
	t.Parallel()
	cfg, ext := connectorConfig()
	combined := assembleTestHost(t, cfg, Extension{})
	api := assembleTestHost(t, cfg, Extension{Role: app.RoleBusinessAPI})
	connector := assembleTestHost(t, cfg, ext)
	for _, host := range []*Assembly{combined, api, connector} {
		if host.AgentSession.ManagedAsks() != nil {
			t.Fatal("offline assembly advertised managed asks")
		}
	}
	if combined.WorkspaceOperations == nil || connector.WorkspaceOperations != nil || api.WorkspaceOperations != nil {
		t.Fatal("only the combined process may supply the embedded worker port")
	}
	if api.Workspace.NativeLinkCredentialAuthenticator() != nil || api.Workspace.InternalListener() != nil || connector.Workspace.NativeLinkCredentialAuthenticator() == nil {
		t.Fatal("the business API must not own daemon connections")
	}
	public := map[string]authctx.Permission{
		linkv1connect.LinkServiceGetIdentityProcedure:              workspacepub.PermConnect,
		linkv1connect.LinkServiceConnectProcedure:                  workspacepub.PermConnect,
		workspacev1connect.ToolServiceRunProcedure:                 workspacepub.PermTool,
		agentsessionv1connect.AgentStreamServiceWatchTurnProcedure: sessionpub.PermChatUse,
		agentsessionv1connect.AgentStreamServiceObserveProcedure:   sessionpub.PermChatUse,
	}
	for _, path := range []string{
		agentsessionv1connect.McpServiceListMcpServersProcedure,
		agentsessionv1connect.McpServiceGetMcpServerProcedure,
		agentsessionv1connect.McpServiceCreateMcpServerProcedure,
		agentsessionv1connect.McpServiceUpdateMcpServerProcedure,
		agentsessionv1connect.McpServiceDeleteMcpServerProcedure,
		agentsessionv1connect.McpServiceSetMcpServerEnabledProcedure,
		agentsessionv1connect.McpServiceReconnectMcpServerProcedure,
		agentsessionv1connect.McpServiceTransferMcpServerScopeProcedure,
		agentsessionv1connect.McpServiceCallMcpToolProcedure,
	} {
		public[path] = sessionpub.PermChatUse
	}
	for _, path := range UnaryProcessProcedures() {
		public[path] = workspacepub.PermUse
	}
	if got := connector.PublicRegistrar.Procedures(); len(got) != len(public) {
		t.Fatalf("unexpected connector customer surface: %v", got)
	}
	for path, permission := range public {
		rule, ok := connector.PublicRegistrar.RuleForProcedure(path)
		if !ok || rule.Plane != commonv1.Plane_PLANE_CUSTOMER || rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED ||
			rule.Scope != commonv1.AuthScope_AUTH_SCOPE_TENANT || rule.Permission != permission || !rule.AllowMachine {
			t.Errorf("%s: wrong connector authorization: %+v", path, rule)
		}
		if local, found := combined.PublicRegistrar.RuleForProcedure(path); !found || local != rule {
			t.Errorf("%s: combined host must use the same authorization as the connector", path)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)
		if api.PublicRouter.HasRoute(req) || !connector.PublicRouter.HasRoute(req) || !combined.PublicRouter.HasRoute(req) {
			t.Errorf("%s: expected a customer route only on the connector and combined host", path)
		}
	}
	for _, proc := range combined.PublicRegistrar.Procedures() {
		_, onConnector := public[proc.Procedure]
		_, business := api.PublicRegistrar.RuleForProcedure(proc.Procedure)
		if onConnector == business {
			t.Errorf("%s: must belong to exactly one process", proc.Procedure)
		}
	}
	operations := workspaceOperationProcedures()
	if got := connector.InternalRegistrar.Procedures(); len(got) != len(operations) {
		t.Fatalf("unexpected connector internal surface: %v", got)
	}
	for _, path := range operations {
		rule, ok := connector.InternalRegistrar.RuleForProcedure(path)
		if !ok || rule.Plane != commonv1.Plane_PLANE_INTERNAL || rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED || rule.AllowMachine {
			t.Errorf("%s: wrong worker authorization: %+v", path, rule)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)
		if !connector.InternalRouter.HasRoute(req) {
			t.Errorf("missing internal connector route: %s", path)
		}
		for _, router := range []*httpkit.Router{combined.PublicRouter, combined.InternalRouter, api.PublicRouter, api.InternalRouter, connector.PublicRouter} {
			if router.HasRoute(req) {
				t.Errorf("%s reachable outside the connector internal listener", path)
			}
		}
	}
	cfg.Diagnostics.PprofEnabled = true
	cfg.PublicHTTP.GRPCReflectionEnabled = true
	cfg.InternalRPC.HTTP.GRPCReflectionEnabled = true
	servers := NewHTTPServers(cfg, connector, nil)
	if servers.Pprof != nil || len(servers.ManagedServers()) != 2 {
		t.Fatal("unexpected listener on the connector")
	}
	for _, router := range []*httpkit.Router{connector.PublicRouter, connector.InternalRouter} {
		if len(router.Routes()) != 0 || slices.Contains(router.ConnectPrefixes(), "/"+grpcreflect.ReflectV1ServiceName+"/") {
			t.Fatal("connector exposed business HTTP routes or reflection")
		}
		for _, path := range []string{httpkit.HealthzPath, httpkit.LivezPath, httpkit.ReadyzPath} {
			if !router.HasRoute(httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)) {
				t.Errorf("missing probe: %s", path)
			}
		}
	}
}

func TestConnectorRejectsOrdinaryWorkloadCredentials(t *testing.T) {
	t.Parallel()
	cfg, ext := connectorConfig()
	cfg.IAM.LocalPassword.Enabled = false
	if api, err := AssembleWithExtension(cfg, InfraDeps{}, Extension{Role: app.RoleBusinessAPI}); err == nil || api != nil {
		t.Fatal("the login host accepted a configuration without primary authentication")
	}
	asm := assembleTestHost(t, cfg, ext)
	servers := NewHTTPServers(cfg, asm, nil)
	request := func(procedure string) *http.Request {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, procedure, strings.NewReader("{}"))
		req.Header.Set(httpkit.HeaderContentType, "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		return req
	}
	rec := httptest.NewRecorder()
	servers.Public.Handler.ServeHTTP(rec, request(linkv1connect.LinkServiceGetIdentityProcedure))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous daemon identity request: status %d, want 401", rec.Code)
	}
	for _, tc := range []struct {
		name   string
		token  config.Secret
		status int
	}{
		{"anonymous", config.Secret{}, http.StatusUnauthorized},
		{"ordinary internal", cfg.InternalRPC.SharedSecret, http.StatusUnauthorized},
		{"worker reaches payload validation", ext.WorkspaceOperationsServer.SharedSecret, http.StatusBadRequest},
	} {
		for _, path := range workspaceOperationProcedures() {
			if path == operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure {
				// OpenACP is a bidi HTTP/2 stream; HTTP/1.1 must be rejected with 505.
				req := request(path)
				req.Header.Set("Connect-Timeout-Ms", "1000")
				if !tc.token.IsEmpty() {
					req.Header.Set("X-Memoh-Internal-Token", tc.token.ExposeSecret())
				}
				response := httptest.NewRecorder()
				servers.InternalRPC.Handler.ServeHTTP(response, req)
				if response.Code != http.StatusHTTPVersionNotSupported {
					t.Errorf("%s, %s over HTTP/1.1: status %d, want 505", tc.name, path, response.Code)
				}
				continue
			}
			req := request(path)
			req.Header.Set("Connect-Timeout-Ms", "1000")
			if !tc.token.IsEmpty() {
				req.Header.Set("X-Memoh-Internal-Token", tc.token.ExposeSecret())
			}
			response := httptest.NewRecorder()
			servers.InternalRPC.Handler.ServeHTTP(response, req)
			if response.Code != tc.status {
				t.Errorf("%s, %s: status %d, want %d", tc.name, path, response.Code, tc.status)
			}
		}
	}

	h2cSrv := httptest.NewUnstartedServer(servers.InternalRPC.Handler)
	h2cProtos := new(http.Protocols)
	h2cProtos.SetHTTP1(true)
	h2cProtos.SetUnencryptedHTTP2(true)
	h2cSrv.Config.Protocols = h2cProtos
	h2cSrv.Start()
	t.Cleanup(h2cSrv.Close)
	clientProtos := new(http.Protocols)
	clientProtos.SetUnencryptedHTTP2(true)
	h2cTransport := &http.Transport{Protocols: clientProtos}
	t.Cleanup(h2cTransport.CloseIdleConnections)
	httpClient := &http.Client{Transport: h2cTransport}
	for _, tc := range []struct {
		name  string
		token config.Secret
		want  connect.Code
	}{
		{"anonymous", config.Secret{}, connect.CodeUnauthenticated},
		{"ordinary internal", cfg.InternalRPC.SharedSecret, connect.CodeUnauthenticated},
		{"worker reaches init validation", ext.WorkspaceOperationsServer.SharedSecret, connect.CodeInvalidArgument},
	} {
		rpcCfg := rpckit.DefaultClientConfig(h2cSrv.URL)
		rpcCfg.SharedSecret = tc.token
		rpcCfg.DefaultCallTimeout = 5 * time.Second
		rpc := operationsv1connect.NewWorkspaceOperationsServiceClient(rpckit.NewClientWithInterceptors(
			httpClient, h2cSrv.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(rpcCfg)},
		))
		stream, err := rpc.OpenACP(t.Context())
		if err != nil {
			t.Fatalf("%s OpenACP open: %v", tc.name, err)
		}
		_ = stream.Send(&operationsv1.OpenACPRequest{
			Body: &operationsv1.OpenACPRequest_Line{Line: &operationsv1.OpenACPLine{Line: `{"jsonrpc":"2.0"}`}},
		})
		_, recvErr := stream.Receive()
		_ = stream.Close()
		if connect.CodeOf(recvErr) != tc.want {
			t.Errorf("%s OpenACP: code %v, want %v (err=%v)", tc.name, connect.CodeOf(recvErr), tc.want, recvErr)
		}
	}
}

func TestConnectorRejectsUnsafeRoleAndListenerCombinations(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*APIConfig, *Extension){
		"both roles":             func(_ *APIConfig, e *Extension) { *e = Extension{Role: app.RoleBusinessAPI | app.RoleClientConnector} },
		"business with listener": func(_ *APIConfig, e *Extension) { e.Role = app.RoleBusinessAPI },
		"combined with listener": func(_ *APIConfig, e *Extension) { e.Role = app.RoleCombined },
		"internal disabled":      func(c *APIConfig, _ *Extension) { c.InternalRPC.Enabled = false },
		"missing workload":       func(_ *APIConfig, e *Extension) { e.WorkspaceOperationsServer.SharedSecret = config.Secret{} },
		"shared workload": func(c *APIConfig, e *Extension) {
			e.WorkspaceOperationsServer.SharedSecret = c.InternalRPC.SharedSecret
		},
		"wildcard":             func(c *APIConfig, _ *Extension) { c.InternalRPC.HTTP.Addr = ":19090" },
		"remote plaintext":     func(c *APIConfig, _ *Extension) { c.InternalRPC.HTTP.Addr = "10.0.0.1:19090" },
		"production plaintext": func(c *APIConfig, _ *Extension) { c.Env = "production" },
		"partial TLS":          func(_ *APIConfig, e *Extension) { e.WorkspaceOperationsServer.CAFile = "worker-ca.pem" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, ext := connectorConfig()
			change(&cfg, &ext)
			if asm, err := AssembleWithExtension(cfg, InfraDeps{}, ext); err == nil || asm != nil {
				t.Fatal("unsafe connector configuration was accepted")
			}
		})
	}
}

func TestAgentWorkerWorkspaceOperationsSelection(t *testing.T) {
	t.Parallel()
	combined, err := Assemble(DefaultAPIConfig(), InfraDeps{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = combined.Close() })
	remote := clientconnector.ClientConfig{BaseURL: "http://127.0.0.1:19090", SharedSecret: config.NewSecret(rand.Text() + rand.Text())}
	for _, tc := range []struct {
		name, env string
		local     sessionpub.WorkspaceOperations
		connector clientconnector.ClientConfig
		wantErr   bool
	}{
		{"disabled", "local", nil, clientconnector.ClientConfig{}, false},
		{"missing production connector", "production", nil, clientconnector.ClientConfig{}, true},
		{"embedded production", "production", combined.WorkspaceOperations, clientconnector.ClientConfig{}, false},
		{"embedded", "local", combined.WorkspaceOperations, clientconnector.ClientConfig{}, false},
		{"dedicated", "local", nil, remote, false},
		{"ambiguous dispatch", "local", combined.WorkspaceOperations, remote, true},
		{"production rejects plaintext loopback connector", "production", nil, remote, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultAgentWorkerConfig()
			cfg.Env, cfg.WorkspaceOperations = tc.env, tc.connector
			worker, err := AssembleAgentWorker(cfg, AgentWorkerDeps{WorkspaceOperations: tc.local})
			if worker != nil {
				t.Cleanup(func() { _ = worker.Close() })
			}
			if (err != nil) != tc.wantErr || (worker == nil) != tc.wantErr {
				t.Fatalf("worker present=%t, err=%v, want error=%t", worker != nil, err, tc.wantErr)
			}
		})
	}
}

func TestDedicatedWorkerRequiresConnector(t *testing.T) {
	t.Parallel()
	for _, env := range []string{"", "production", "staging", "ci"} {
		cfg := DefaultAgentWorkerConfig()
		cfg.Env = env
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "workspace_operations is required") {
			t.Errorf("env=%q validation: %v", env, err)
		}
		if worker, err := AssembleAgentWorker(cfg, AgentWorkerDeps{}); worker != nil || err == nil || !strings.Contains(err.Error(), "workspace_operations is required") {
			t.Errorf("env=%q assembly: %v", env, err)
		}
	}
	for _, env := range []string{"dev", "development", "local", "test"} {
		var deps AgentWorkerDeps
		if err := deps.wireWorkspace(AgentWorkerConfig{Env: env}); err != nil || deps.WorkspaceOperations != nil || deps.WorkspaceConnectIssuer != nil {
			t.Errorf("env=%q: unexpected remote ports: %v", env, err)
		}
	}
	var deps AgentWorkerDeps
	cfg := AgentWorkerConfig{Env: "production", WorkspaceOperations: testWorkerConnector(t)}
	if err := deps.wireWorkspace(cfg); err != nil || deps.WorkspaceOperations == nil || deps.WorkspaceConnectIssuer == nil {
		t.Fatalf("missing worker connector ports: %v", err)
	}
}

func (f fakeACPBridge) OpenACP(ctx context.Context, req sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
	return f.open(ctx, req)
}

func newFakeACPSession(onClose func(context.Context) error) *fakeACPSession {
	return &fakeACPSession{
		inCh:    make(chan string, 8),
		outCh:   make(chan string, 8),
		closed:  make(chan struct{}),
		onClose: onClose,
	}
}

func (f *fakeACPSession) SendLine(ctx context.Context, line string) error {
	select {
	case <-f.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	case f.inCh <- line:
		return nil
	}
}

func (f *fakeACPSession) RecvLine(ctx context.Context) (string, error) {
	select {
	case line := <-f.outCh:
		return line, nil
	case <-f.closed:
		return "", io.EOF
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (f *fakeACPSession) Close(ctx context.Context) error {
	f.closes.Add(1)
	var err error
	f.once.Do(func() {
		if f.onClose != nil {
			err = f.onClose(ctx)
		}
		close(f.closed)
	})
	return err
}

func TestWireWorkspaceACPBridgeSelection(t *testing.T) {
	t.Parallel()
	localOps := stubWorkspaceOps{}
	localACP := fakeACPBridge{open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
		return nil, errors.New("local")
	}}
	overrideACP := fakeACPBridge{open: func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
		return nil, errors.New("override")
	}}

	// Embedded worker keeps its injected ACPBridge.
	embedded := AgentWorkerDeps{WorkspaceOperations: localOps, ACPBridge: localACP}
	if err := embedded.wireWorkspace(AgentWorkerConfig{Env: "local"}); err != nil {
		t.Fatalf("embedded wireWorkspace: %v", err)
	}
	if _, err := embedded.ACPBridge.OpenACP(t.Context(), sessionpub.ACPOpenRequest{}); err == nil || err.Error() != "local" {
		t.Fatalf("embedded ACPBridge replaced: %v", err)
	}

	// Dev unconfigured worker leaves ACPBridge nil.
	var disabled AgentWorkerDeps
	if err := disabled.wireWorkspace(AgentWorkerConfig{Env: "local"}); err != nil || disabled.ACPBridge != nil {
		t.Fatalf("disabled worker unexpectedly wired ACPBridge: %v", err)
	}

	// Remote worker wires ACPBridge when unset.
	remoteCfg := testWorkerConnector(t)
	var remote AgentWorkerDeps
	if err := remote.wireWorkspace(AgentWorkerConfig{Env: "production", WorkspaceOperations: remoteCfg}); err != nil {
		t.Fatalf("remote wireWorkspace: %v", err)
	}
	if remote.ACPBridge == nil || remote.WorkspaceOperations == nil || remote.WorkspaceConnectIssuer == nil {
		t.Fatal("remote worker missing expected wired ports")
	}

	// Remote worker preserves explicit ACPBridge override.
	withOverride := AgentWorkerDeps{ACPBridge: overrideACP}
	if err := withOverride.wireWorkspace(AgentWorkerConfig{Env: "production", WorkspaceOperations: remoteCfg}); err != nil {
		t.Fatalf("remote override wireWorkspace: %v", err)
	}
	if _, err := withOverride.ACPBridge.OpenACP(t.Context(), sessionpub.ACPOpenRequest{}); err == nil || err.Error() != "override" {
		t.Fatalf("explicit ACPBridge override was replaced: %v", err)
	}
}

func TestWrapConnectorHandlerIsolatesOpenACP(t *testing.T) {
	t.Parallel()
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body[:min(len(body), 1)])
	})
	wrapped := wrapConnectorHandler(base, 8)

	// Unary path remains limited by MaxBytesHandler.
	unaryReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, operationsv1connect.WorkspaceOperationsServiceInspectExecutionProcedure, strings.NewReader("0123456789"))
	unaryReq.ProtoMajor = 2
	unaryRec := httptest.NewRecorder()
	wrapped.ServeHTTP(unaryRec, unaryReq)
	if unaryRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("unary >maxBytes status = %d, want 413", unaryRec.Code)
	}

	// HTTP/1.1 POST to OpenACP remains limited by MaxBytesHandler.
	h1Req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure, strings.NewReader("0123456789"))
	h1Req.ProtoMajor = 1
	h1Rec := httptest.NewRecorder()
	wrapped.ServeHTTP(h1Rec, h1Req)
	if h1Rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("HTTP/1.1 OpenACP >maxBytes status = %d, want 413", h1Rec.Code)
	}

	// Non-POST HTTP/2 request to OpenACP remains limited by MaxBytesHandler.
	getReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure, strings.NewReader("0123456789"))
	getReq.ProtoMajor = 2
	getRec := httptest.NewRecorder()
	wrapped.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("GET OpenACP >maxBytes status = %d, want 413", getRec.Code)
	}

	// Exact HTTP/2 POST OpenACP bypasses total-body MaxBytesHandler (per-frame limits apply in connecthttp).
	streamReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, operationsv1connect.WorkspaceOperationsServiceOpenACPProcedure, strings.NewReader("0123456789"))
	streamReq.ProtoMajor = 2
	streamRec := httptest.NewRecorder()
	wrapped.ServeHTTP(streamRec, streamReq)
	if streamRec.Code != http.StatusOK {
		t.Fatalf("HTTP/2 POST OpenACP status = %d, want 200", streamRec.Code)
	}
}

func TestResolveAndOpenACPLeaseEnforcement(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	sessionID := sessionpub.NewSessionID()
	wsID := workspacepub.NewWorkspaceID()
	providerID := llm.NewProviderID().String()
	fence := strings.Repeat("d", 64)
	poisoned := sessionpub.ACPOpenRequest{
		TenantID:            tenantID,
		ActorID:             uuid.NewV7(),
		SessionID:           sessionID,
		WorkspaceID:         wsID,
		Directory:           "/untrusted",
		Command:             "sh",
		Args:                []string{"-c", "evil"},
		Env:                 []string{"BAD=1"},
		WorkerFence:         fence,
		ExpectedProviderID:  providerID,
		ExpectedTurnClock:   7,
		ExpectedRevertClock: 3,
	}
	trusted := sessionpub.ACPOpenRequest{
		TenantID:            tenantID,
		ActorID:             actorID,
		SessionID:           sessionID,
		WorkspaceID:         wsID,
		Directory:           "/trusted",
		Command:             "acp-agent",
		Args:                []string{"--stdio"},
		WorkerFence:         fence,
		ExpectedProviderID:  providerID,
		ExpectedTurnClock:   7,
		ExpectedRevertClock: 3,
	}
	deniedErr := apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "lease revoked")
	checkSanitized := func(t *testing.T, got sessionpub.ACPOpenRequest) {
		t.Helper()
		if got.ActorID != uuid.Nil() || got.Directory != "" || got.Command != "" || len(got.Args) != 0 || len(got.Env) != 0 {
			t.Fatalf("ResolveACP received untrusted fields: %+v", got)
		}
		if got.ExpectedTurnClock != poisoned.ExpectedTurnClock || got.ExpectedRevertClock != poisoned.ExpectedRevertClock {
			t.Fatalf("ResolveACP clocks = (%d, %d), want (%d, %d)",
				got.ExpectedTurnClock, got.ExpectedRevertClock, poisoned.ExpectedTurnClock, poisoned.ExpectedRevertClock)
		}
	}
	openWith := func(ctx context.Context, verify func(context.Context) error, base sessionpub.ACPSession, interval time.Duration) (sessionpub.ACPSession, error) {
		return resolveAndOpenACP(
			ctx,
			poisoned,
			func(_ context.Context, got sessionpub.ACPOpenRequest) (sessionpub.ACPOpenRequest, func(context.Context) error, error) {
				checkSanitized(t, got)
				return trusted, verify, nil
			},
			func(_ context.Context, got sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
				if !reflect.DeepEqual(got, trusted) {
					t.Errorf("open received unexpected intent: %+v", got)
				}
				return base, nil
			},
			interval,
			time.Second,
			time.Second,
		)
	}

	t.Run("strips target, forwards only intent, and rejects nil verify", func(t *testing.T) {
		var opened atomic.Int32
		_, err := resolveAndOpenACP(t.Context(), poisoned, func(_ context.Context, got sessionpub.ACPOpenRequest) (sessionpub.ACPOpenRequest, func(context.Context) error, error) {
			checkSanitized(t, got)
			return trusted, nil, nil
		}, func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
			opened.Add(1)
			return newFakeACPSession(nil), nil
		}, time.Hour, time.Second, time.Second)
		if err == nil || opened.Load() != 0 {
			t.Fatalf("nil verify must fail closed before open: err=%v opened=%d", err, opened.Load())
		}
	})

	t.Run("pre-open lease failure prevents open", func(t *testing.T) {
		var opened atomic.Int32
		_, err := resolveAndOpenACP(t.Context(), poisoned, func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPOpenRequest, func(context.Context) error, error) {
			return trusted, func(context.Context) error { return deniedErr }, nil
		}, func(context.Context, sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
			opened.Add(1)
			return newFakeACPSession(nil), nil
		}, time.Hour, time.Second, time.Second)
		if !errors.Is(err, deniedErr) || opened.Load() != 0 {
			t.Fatalf("expected pre-open denial without opening base: err=%v opened=%d", err, opened.Load())
		}
	})

	t.Run("post-open lease failure closes base once with bounded independent context", func(t *testing.T) {
		var checks atomic.Int32
		var sawDeadline, sawLiveCtx atomic.Bool
		base := newFakeACPSession(func(closeCtx context.Context) error {
			_, hasDL := closeCtx.Deadline()
			sawDeadline.Store(hasDL)
			sawLiveCtx.Store(closeCtx.Err() == nil)
			return nil
		})
		if _, err := openWith(t.Context(), func(context.Context) error {
			if checks.Add(1) >= 2 {
				return deniedErr
			}
			return nil
		}, base, time.Hour); !errors.Is(err, deniedErr) {
			t.Fatalf("expected post-open denial, got %v", err)
		}
		if base.closes.Load() != 1 || !sawDeadline.Load() || !sawLiveCtx.Load() {
			t.Fatalf("post-open close invariants violated: closes=%d deadline=%t live=%t", base.closes.Load(), sawDeadline.Load(), sawLiveCtx.Load())
		}
	})

	t.Run("send and recv recheck lease and stop once", func(t *testing.T) {
		var alive atomic.Bool
		alive.Store(true)
		verify := func(context.Context) error {
			if !alive.Load() {
				return deniedErr
			}
			return nil
		}
		base := newFakeACPSession(nil)
		sess, err := openWith(t.Context(), verify, base, time.Hour)
		if err != nil {
			t.Fatalf("openWith: %v", err)
		}
		alive.Store(false)
		if sendErr := sess.SendLine(t.Context(), `{"jsonrpc":"2.0","method":"ping"}`); !errors.Is(sendErr, deniedErr) {
			t.Fatalf("SendLine err = %v, want denied", sendErr)
		}
		if len(base.inCh) != 0 || base.closes.Load() != 1 {
			t.Fatalf("revoked SendLine forwarded or failed to close once: len=%d closes=%d", len(base.inCh), base.closes.Load())
		}
		base2 := newFakeACPSession(nil)
		base2.outCh <- `{"jsonrpc":"2.0","method":"secret"}`
		alive.Store(true)
		sess2, err := openWith(t.Context(), verify, base2, time.Hour)
		if err != nil {
			t.Fatalf("openWith base2: %v", err)
		}
		alive.Store(false)
		if line, err := sess2.RecvLine(t.Context()); !errors.Is(err, deniedErr) || line != "" {
			t.Fatalf("RecvLine = (%q, %v), want empty+denied", line, err)
		}
		if base2.closes.Load() != 1 {
			t.Fatalf("revoked RecvLine closes = %d, want 1", base2.closes.Load())
		}
	})

	t.Run("silent stream idle probe revokes blocked RecvLine and closes once", func(t *testing.T) {
		var alive atomic.Bool
		alive.Store(true)
		var closeCtxLive atomic.Bool
		base := newFakeACPSession(func(closeCtx context.Context) error {
			_, hasDL := closeCtx.Deadline()
			closeCtxLive.Store(hasDL && closeCtx.Err() == nil)
			return nil
		})
		streamCtx, cancelStream := context.WithCancel(t.Context())
		defer cancelStream()
		sess, err := openWith(streamCtx, func(context.Context) error {
			if !alive.Load() {
				return deniedErr
			}
			return nil
		}, base, 15*time.Millisecond)
		if err != nil {
			t.Fatalf("openWith: %v", err)
		}
		recvDone := make(chan error, 1)
		go func() {
			_, recvErr := sess.RecvLine(streamCtx)
			recvDone <- recvErr
		}()
		time.Sleep(25 * time.Millisecond)
		alive.Store(false)
		select {
		case recvErr := <-recvDone:
			if !errors.Is(recvErr, deniedErr) {
				t.Fatalf("idle revoked RecvLine err = %v, want denied", recvErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("silent stream RecvLine stayed blocked after idle lease revocation")
		}
		cancelCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_ = sess.Close(cancelCtx)
		_ = sess.Close(cancelCtx)
		if base.closes.Load() != 1 || !closeCtxLive.Load() {
			t.Fatalf("idle close invariants violated: closes=%d liveBounded=%t", base.closes.Load(), closeCtxLive.Load())
		}
	})
}
