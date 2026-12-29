package bootstrap

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/grpcreflect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/clientconnector"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type workspaceScanReader struct{ calls int }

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
	if api.Workspace.CredentialAuthenticator() != nil || api.Workspace.InternalListener() != nil || connector.Workspace.CredentialAuthenticator() == nil {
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
