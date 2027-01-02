package bootstrap_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json/jsontext"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	workspacespi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type catalogMCPStub struct {
	servers       []mcppub.Server
	details       map[mcppub.ServerID]mcppub.ServerDetail
	listErr       error
	getErr        error
	listCalls     atomic.Int32
	getCalls      atomic.Int32
	mutationCalls atomic.Int32
	lastActor     mcppub.Actor
}

func (s *catalogMCPStub) ListServers(_ context.Context, params mcppub.ListParams) ([]mcppub.Server, error) {
	s.listCalls.Add(1)
	s.lastActor = params.Actor
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []mcppub.Server
	for _, srv := range s.servers {
		if params.Enabled != nil && srv.Enabled != *params.Enabled {
			continue
		}
		if srv.OwnerScope == mcppub.OwnerScopeUser && params.Actor.UserID == uuid.Nil() {
			continue
		}
		out = append(out, srv)
	}
	return out, nil
}

func (s *catalogMCPStub) GetServer(_ context.Context, actor mcppub.Actor, target mcppub.Target) (mcppub.ServerDetail, error) {
	s.getCalls.Add(1)
	s.lastActor = actor
	if s.getErr != nil {
		return mcppub.ServerDetail{}, s.getErr
	}
	if detail, ok := s.details[target.ServerID]; ok {
		return detail, nil
	}
	return mcppub.ServerDetail{}, apperr.New(apperr.KindNotFound, mcppub.CodeServerNotFound, "MCP server not found")
}

func (s *catalogMCPStub) CreateServer(context.Context, mcppub.CreateInput) (mcppub.ServerDetail, error) {
	s.mutationCalls.Add(1)
	return mcppub.ServerDetail{}, errors.New("unexpected mutation")
}

func (s *catalogMCPStub) UpdateServer(context.Context, mcppub.UpdateInput) (mcppub.Server, error) {
	s.mutationCalls.Add(1)
	return mcppub.Server{}, errors.New("unexpected mutation")
}

func (s *catalogMCPStub) DeleteServer(context.Context, mcppub.Actor, mcppub.Target) (mcppub.Server, error) {
	s.mutationCalls.Add(1)
	return mcppub.Server{}, errors.New("unexpected mutation")
}

func (s *catalogMCPStub) SetEnabled(context.Context, mcppub.Actor, mcppub.Target, bool) (mcppub.Server, error) {
	s.mutationCalls.Add(1)
	return mcppub.Server{}, errors.New("unexpected mutation")
}

func (s *catalogMCPStub) Reconnect(context.Context, mcppub.Actor, mcppub.Target) (mcppub.ServerDetail, error) {
	s.mutationCalls.Add(1)
	return mcppub.ServerDetail{}, errors.New("unexpected mutation")
}

func (s *catalogMCPStub) TransferScope(context.Context, mcppub.Actor, mcppub.Target, mcppub.OwnerScope) (mcppub.Server, error) {
	s.mutationCalls.Add(1)
	return mcppub.Server{}, errors.New("unexpected mutation")
}

func (s *catalogMCPStub) CallTool(context.Context, mcppub.CallToolInput) (mcppub.CallToolResult, error) {
	s.mutationCalls.Add(1)
	return mcppub.CallToolResult{}, errors.New("unexpected mutation")
}

func memberCatalogPermissions() []authctx.Permission {
	return []authctx.Permission{
		iampub.PermSelfRead,
		iampub.PermTenantRead,
		iampub.PermMemberRead,
		sessionpub.PermChatUse,
		sessionpub.PermProvidersRead,
		workspacepub.PermUse,
		notifpub.PermInboxRead,
		notifpub.PermInboxWrite,
	}
}

func adminCatalogPermissions() []authctx.Permission {
	return append(memberCatalogPermissions(),
		iampub.PermTenantWrite,
		iampub.PermMemberWrite,
		iampub.PermMemberManage,
		iampub.PermInvitationManage,
		iampub.PermTenantKeyManage,
		iampub.PermPATManage,
		sessionpub.PermProvidersWrite,
		workspacepub.PermManage,
	)
}

func catalogEntryPaths(entries []*sitev1.CliCatalogEntry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, strings.Join(entry.GetPath(), " "))
	}
	return paths
}

func publicCatalogEntryPaths(entries []sitepub.CliCatalogEntry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, strings.Join(entry.Path, " "))
	}
	return paths
}

func newCatalogTestToken(t *testing.T, prefix string) string {
	t.Helper()
	tok, _, _, err := crypto.GenerateStructuredToken(prefix, 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken(%q): %v", prefix, err)
	}
	return tok
}

func TestGetCliCatalogRPCRolePrincipalAndAuthBoundaryInvariants(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.Edge.AllowLocalPlainHTTP = true
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti

	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(cfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	adminID := uuid.NewV7()
	keyID := uuid.NewV7()

	memberPAT := newCatalogTestToken(t, "mc_pat_test")
	adminPAT := newCatalogTestToken(t, "mc_pat_test")
	narrowPAT := newCatalogTestToken(t, "mc_pat_test")
	noTenantReadPAT := newCatalogTestToken(t, "mc_pat_test")
	tenantKey := newCatalogTestToken(t, "mc_tk_test")
	sessionToken := strings.Repeat("S", iampub.SessionTokenLength)

	resolver := credentialResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		switch in.Token {
		case memberPAT:
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        memberID,
				TenantID:       tenantID,
				Permissions:    memberCatalogPermissions(),
			}, nil
		case adminPAT:
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        adminID,
				TenantID:       tenantID,
				Permissions:    adminCatalogPermissions(),
			}, nil
		case narrowPAT:
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        memberID,
				TenantID:       tenantID,
				Permissions:    []authctx.Permission{iampub.PermTenantRead},
			}, nil
		case noTenantReadPAT:
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialPAT,
				ActorID:        memberID,
				TenantID:       tenantID,
				Permissions:    []authctx.Permission{iampub.PermSelfRead},
			}, nil
		case tenantKey:
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialTenantAPIKey,
				ActorID:        keyID,
				TenantID:       tenantID,
				Permissions:    []authctx.Permission{iampub.PermTenantRead, sessionpub.PermChatUse, sessionpub.PermProvidersRead},
			}, nil
		case sessionToken:
			return authctx.AuthContext{
				Plane:          authctx.PlaneCustomer,
				CredentialKind: authctx.CredentialSession,
				ActorID:        adminID,
				TenantID:       tenantID,
				Permissions:    adminCatalogPermissions(),
			}, nil
		default:
			return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
		}
	})

	srvs := bootstrap.NewHTTPServersWithCredentialResolver(cfg, asm, nil, resolver)
	pubSrv := httptest.NewTestServer(t, srvs.Public.Handler)
	pubSrv.Start()

	siteCli := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	tenantHeader := iampub.FormatTenantID(tenantID)
	callWithBearer := func(token string, path []string) (*sitev1.GetCliCatalogResponse, error) {
		ctx, info := connect.NewClientContext(t.Context())
		if token != "" {
			info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+token)
		}
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantHeader)
		return siteCli.GetCliCatalog(ctx, &sitev1.GetCliCatalogRequest{Path: path})
	}

	// 1. Unauthenticated caller is rejected with CodeUnauthenticated.
	if _, callErr := callWithBearer("", nil); connect.CodeOf(callErr) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated GetCliCatalog code = %v, want unauthenticated (%v)", connect.CodeOf(callErr), callErr)
	}

	// 2. Caller missing iam:tenant:read is rejected with CodePermissionDenied.
	if _, callErr := callWithBearer(noTenantReadPAT, nil); connect.CodeOf(callErr) != connect.CodePermissionDenied {
		t.Fatalf("missing iam:tenant:read code = %v, want permission_denied (%v)", connect.CodeOf(callErr), callErr)
	}

	// 3. Regular member succeeds WITHOUT admin permission and NEVER sees admin-only or local-only commands.
	memberResp, err := callWithBearer(memberPAT, nil)
	if err != nil {
		t.Fatalf("member GetCliCatalog failed: %v", err)
	}
	memberPaths := catalogEntryPaths(memberResp.GetEntries())
	for _, want := range []string{
		"agent read", "agent sql", "session sql", "session spawn",
		"provider list", "provider models list", "acp envs", "acp client list", "acp client usage",
		"mcp list", "mcp add", "environment list", "environment connect", "script read", "tool list",
		"team list", "team get", "team members", "team invite list", "token list", "team-key list",
		"inbox list", "site meta",
	} {
		if !slices.Contains(memberPaths, want) {
			t.Errorf("member catalog missing authorized command %q", want)
		}
	}
	for _, forbidden := range []string{
		// Admin-only commands
		"provider test", "provider delete", "provider transfer-scope", "provider models refresh",
		"acp client add", "acp client update", "acp client probe", "acp client delete", "acp client transfer-scope",
		"mcp transfer-scope",
		"team update", "team member-role", "team member-remove", "team invite create", "team invite resend", "team invite revoke",
		"team-key create", "team-key rotate", "team-key revoke",
		// Session-only (allow_machine=false) commands must not appear for PAT
		"team create", "team invite accept", "environment rename", "environment enable", "environment disable", "environment remove",
		// Local-only commands must never appear in remote catalog
		"config", "config login", "auth", "auth login", "login", "logout", "profile", "profile list",
		"setup", "unpair", "daemon", "version", "schema", "completion",
	} {
		if slices.Contains(memberPaths, forbidden) {
			t.Errorf("member catalog leaked forbidden/unauthorized command %q", forbidden)
		}
	}

	// 4. Admin PAT sees admin commands that member did not see, while still excluding session-only commands.
	adminResp, err := callWithBearer(adminPAT, nil)
	if err != nil {
		t.Fatalf("admin GetCliCatalog failed: %v", err)
	}
	adminPaths := catalogEntryPaths(adminResp.GetEntries())
	for _, want := range []string{
		"provider test", "provider delete", "provider models refresh",
		"acp client add", "acp client probe", "acp client delete",
		"mcp transfer-scope", "team update", "team member-role", "team member-remove",
		"team invite create", "team-key create", "token create",
	} {
		if !slices.Contains(adminPaths, want) {
			t.Errorf("admin catalog missing admin command %q", want)
		}
	}
	if slices.Contains(adminPaths, "team create") || slices.Contains(adminPaths, "environment rename") {
		t.Errorf("machine PAT must not see session-only commands: %v", adminPaths)
	}

	// 5. Interactive admin session DOES see session-only commands including multi-tenant team create.
	sessCtx, sessInfo := connect.NewClientContext(t.Context())
	sessInfo.RequestHeader().Set(httpkit.HeaderCookie, cfg.IAM.SessionCookieName+"="+sessionToken)
	sessInfo.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantHeader)
	sessResp, err := siteCli.GetCliCatalog(sessCtx, &sitev1.GetCliCatalogRequest{})
	if err != nil {
		t.Fatalf("session GetCliCatalog failed: %v", err)
	}
	sessPaths := catalogEntryPaths(sessResp.GetEntries())
	for _, want := range []string{"team create", "team invite accept", "environment rename", "environment remove"} {
		if !slices.Contains(sessPaths, want) {
			t.Errorf("interactive session catalog missing session-only command %q", want)
		}
	}

	// 6. Narrow PAT (only iam:tenant:read) gets strictly narrow subset.
	narrowResp, err := callWithBearer(narrowPAT, nil)
	if err != nil {
		t.Fatalf("narrow PAT GetCliCatalog failed: %v", err)
	}
	narrowPaths := catalogEntryPaths(narrowResp.GetEntries())
	for _, want := range []string{"team get", "team-key list", "site meta"} {
		if !slices.Contains(narrowPaths, want) {
			t.Errorf("narrow PAT missing %q in %v", want, narrowPaths)
		}
	}
	for _, forbidden := range []string{"agent read", "agent sql", "provider list", "environment list", "inbox list", "token list"} {
		if slices.Contains(narrowPaths, forbidden) {
			t.Errorf("narrow PAT leaked %q", forbidden)
		}
	}

	// 7. Tenant API key excludes user-actor-only commands and personal MCP writes without providers:write.
	keyResp, err := callWithBearer(tenantKey, nil)
	if err != nil {
		t.Fatalf("tenant key GetCliCatalog failed: %v", err)
	}
	keyPaths := catalogEntryPaths(keyResp.GetEntries())
	for _, want := range []string{"agent read", "mcp list", "provider list", "team get"} {
		if !slices.Contains(keyPaths, want) {
			t.Errorf("tenant key catalog missing %q", want)
		}
	}
	for _, forbidden := range []string{"inbox list", "token list", "team list", "team switch", "team-key scopes", "mcp add", "mcp remove"} {
		if slices.Contains(keyPaths, forbidden) {
			t.Errorf("tenant key catalog leaked user-only/unpermitted command %q", forbidden)
		}
	}

	// 8. Path filtering and alias normalization return scoped entries with full invocation forms.
	sqlResp, err := callWithBearer(memberPAT, []string{"agent", "sql"})
	if err != nil {
		t.Fatalf("agent sql GetCliCatalog failed: %v", err)
	}
	if len(sqlResp.GetEntries()) != 1 || !slices.Contains(sqlResp.GetEntries()[0].GetForms(), "memoh agent sql (--query SQL | --file PATH | --schema)") {
		t.Fatalf("unexpected agent sql entry: %+v", sqlResp.GetEntries())
	}
	wsAliasResp, err := callWithBearer(memberPAT, []string{"workspace", "connect"})
	if err != nil {
		t.Fatalf("workspace connect alias GetCliCatalog failed: %v", err)
	}
	if len(wsAliasResp.GetEntries()) != 1 || !slices.Equal(wsAliasResp.GetEntries()[0].GetPath(), []string{"environment", "connect"}) {
		t.Fatalf("unexpected workspace connect alias entries: %+v", wsAliasResp.GetEntries())
	}
}

func TestCliCatalogDynamicMCPErrorPropagationFeatureGatingAndIsolation(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeSingle
	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(cfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	tenantID := uuid.NewV7()
	userID := uuid.NewV7()
	githubID := mcppub.NewServerID()
	privateID := mcppub.NewServerID()
	disabledID := mcppub.NewServerID()
	reservedID := mcppub.NewServerID()

	mcpStub := &catalogMCPStub{
		servers: []mcppub.Server{
			{
				ID:          githubID,
				Name:        "github",
				OwnerScope:  mcppub.OwnerScopeTenant,
				Description: "GitHub repository tools\nMore detail",
				Transport:   mcppub.TransportStreamableHTTP,
				Enabled:     true,
				Status:      mcppub.ServerStatusHealthy,
				ToolCount:   2,
			},
			{
				ID:          privateID,
				Name:        "personal-notes",
				OwnerScope:  mcppub.OwnerScopeUser,
				Description: "Private note search",
				Transport:   mcppub.TransportStdio,
				Enabled:     true,
				Status:      mcppub.ServerStatusHealthy,
				ToolCount:   1,
			},
			{
				ID:          disabledID,
				Name:        "disabled-srv",
				OwnerScope:  mcppub.OwnerScopeTenant,
				Description: "Disabled server must stay hidden",
				Transport:   mcppub.TransportStreamableHTTP,
				Enabled:     false,
				Status:      mcppub.ServerStatusDisabled,
			},
			{
				ID:          reservedID,
				Name:        "list",
				OwnerScope:  mcppub.OwnerScopeTenant,
				Description: "Reserved name must not collide with tool list",
				Transport:   mcppub.TransportStreamableHTTP,
				Enabled:     true,
				Status:      mcppub.ServerStatusHealthy,
			},
		},
		details: map[mcppub.ServerID]mcppub.ServerDetail{
			githubID: {
				Server: mcppub.Server{
					ID:          githubID,
					Name:        "github",
					OwnerScope:  mcppub.OwnerScopeTenant,
					Description: "GitHub repository tools",
					Transport:   mcppub.TransportStreamableHTTP,
					Enabled:     true,
					Status:      mcppub.ServerStatusHealthy,
					ToolCount:   2,
				},
				Tools: []mcppub.Tool{
					{
						Name:        "list_issues",
						Description: "List issues for a repository",
						InputSchema: jsontext.Value(`{"type":"object","properties":{"repo":{"type":"string"}}}`),
					},
					{
						Name:        "get_pr",
						Description: "Fetch pull request metadata",
						InputSchema: jsontext.Value(`{"type":"object","properties":{"number":{"type":"integer"}}}`),
					},
				},
			},
		},
	}

	resolver := bootstrap.NewCliCatalogResolverForTest(asm.PublicRegistrar, asm.Container.SiteFeatures(), mcpStub)
	memberCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        userID,
		TenantID:       tenantID,
		Permissions:    adminCatalogPermissions(),
	})

	// 1. Single-tenant mode omits team create even for interactive admin session.
	rootResp, err := resolver(memberCtx, sitepub.CliCatalogRequest{})
	if err != nil {
		t.Fatalf("root resolve failed: %v", err)
	}
	rootPaths := publicCatalogEntryPaths(rootResp.Entries)
	if slices.Contains(rootPaths, "team create") {
		t.Fatal("single_tenant mode must omit team create")
	}
	// Enabled mountable MCP servers appear; disabled and reserved names do not; root does not call GetServer.
	for _, want := range []string{"tool github", "tool personal-notes"} {
		if !slices.Contains(rootPaths, want) {
			t.Errorf("root catalog missing dynamic MCP server %q in %v", want, rootPaths)
		}
	}
	if slices.Contains(rootPaths, "tool disabled-srv") || slices.Contains(rootPaths, "tool github list_issues") {
		t.Errorf("root catalog leaked disabled server or expanded tools unexpectedly: %v", rootPaths)
	}
	if mcpStub.getCalls.Load() != 0 || mcpStub.mutationCalls.Load() != 0 {
		t.Fatalf("root catalog caused unexpected GetServer (%d) or mutations (%d)", mcpStub.getCalls.Load(), mcpStub.mutationCalls.Load())
	}

	// 2. Drill-down on ["tool", "github"] returns cached tools in sorted order with schemas, zero mutations.
	ghResp, err := resolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"tool", "github"}})
	if err != nil {
		t.Fatalf("tool github resolve failed: %v", err)
	}
	ghPaths := publicCatalogEntryPaths(ghResp.Entries)
	if !slices.Equal(ghPaths, []string{"tool github", "tool github get_pr", "tool github list_issues"}) {
		t.Fatalf("tool github entries = %v, want [tool github tool github get_pr tool github list_issues]", ghPaths)
	}
	if ghResp.Entries[0].Kind != sitepub.CliCommandKindMCPServer || ghResp.Entries[1].Kind != sitepub.CliCommandKindMCPTool {
		t.Fatalf("unexpected MCP kinds: %+v", ghResp.Entries)
	}
	if !strings.Contains(ghResp.Entries[2].Detail, "Input schema:") {
		t.Fatalf("expected input schema in MCP tool detail, got %q", ghResp.Entries[2].Detail)
	}

	// 3. Drill-down on ["tool", "github", "list_issues"] returns only that tool.
	toolResp, err := resolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"tool", "github", "list_issues"}})
	if err != nil {
		t.Fatalf("tool github list_issues resolve failed: %v", err)
	}
	if len(toolResp.Entries) != 1 || !slices.Equal(toolResp.Entries[0].Path, []string{"tool", "github", "list_issues"}) {
		t.Fatalf("unexpected single MCP tool entries: %+v", toolResp.Entries)
	}

	// 4. Tenant API key queries MCP with UserID == uuid.Nil() so private user MCP servers are never exposed.
	tenantKeyCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialTenantAPIKey,
		ActorID:        uuid.NewV7(),
		TenantID:       tenantID,
		Permissions:    []authctx.Permission{iampub.PermTenantRead, sessionpub.PermChatUse},
	})
	keyToolResp, err := resolver(tenantKeyCtx, sitepub.CliCatalogRequest{Path: []string{"tool"}})
	if err != nil {
		t.Fatalf("tenant key tool resolve failed: %v", err)
	}
	keyToolPaths := publicCatalogEntryPaths(keyToolResp.Entries)
	if !slices.Contains(keyToolPaths, "tool github") || slices.Contains(keyToolPaths, "tool personal-notes") {
		t.Fatalf("tenant key MCP visibility mismatch: %v", keyToolPaths)
	}
	if mcpStub.lastActor.UserID != uuid.Nil() {
		t.Fatalf("tenant key must query MCP with nil UserID, got %s", mcpStub.lastActor.UserID)
	}

	// 5. Managed machine credentials are strictly rejected even if permissions include iam:tenant:read.
	machineCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialMachine,
		ActorID:        uuid.NewV7(),
		TenantID:       tenantID,
		Permissions:    []authctx.Permission{iampub.PermTenantRead, workspacepub.PermTool},
	})
	if _, callErr := resolver(machineCtx, sitepub.CliCatalogRequest{}); callErr == nil {
		t.Fatal("machine credential must be rejected by customer CLI catalog resolver")
	}

	// 6. Non-tool path filter skips MCP lookup completely.
	beforeList := mcpStub.listCalls.Load()
	if _, callErr := resolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"agent"}}); callErr != nil {
		t.Fatalf("agent path resolve failed: %v", callErr)
	}
	if mcpStub.listCalls.Load() != beforeList {
		t.Fatal("non-tool path filter should not query MCP servers")
	}

	// 7. MCP lookup errors MUST propagate (never swallowed as empty list).
	mcpStub.listErr = apperr.New(apperr.KindDependency, mcppub.CodeStoreFailed, "mcp store unavailable")
	if _, callErr := resolver(memberCtx, sitepub.CliCatalogRequest{}); callErr == nil {
		t.Fatal("expected MCP ListServers error to propagate, got nil")
	}
	mcpStub.listErr = nil
	mcpStub.getErr = apperr.New(apperr.KindDependency, mcppub.CodeStoreFailed, "mcp detail read failed")
	if _, callErr := resolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"tool", "github"}}); callErr == nil {
		t.Fatal("expected MCP GetServer error to propagate, got nil")
	}
	if mcpStub.mutationCalls.Load() != 0 {
		t.Fatalf("catalog discovery performed %d unexpected mutations", mcpStub.mutationCalls.Load())
	}

	// 8. Missing features & unmounted services gate commands automatically.
	noFeatureResolver := bootstrap.NewCliCatalogResolverForTest(asm.PublicRegistrar, nil, nil)
	noFeatResp, err := noFeatureResolver(memberCtx, sitepub.CliCatalogRequest{})
	if err != nil {
		t.Fatalf("no-feature resolve failed: %v", err)
	}
	noFeatPaths := publicCatalogEntryPaths(noFeatResp.Entries)
	for _, forbidden := range []string{"environment list", "script read", "inbox list", "team create"} {
		if slices.Contains(noFeatPaths, forbidden) {
			t.Errorf("command %q must be hidden when its site feature is absent", forbidden)
		}
	}

	// RoleBusinessAPI does not mount McpService; mcp and tool entries must not appear.
	bizAsm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{Role: app.RoleBusinessAPI})
	if err != nil {
		t.Fatalf("AssembleWithExtension(RoleBusinessAPI): %v", err)
	}
	t.Cleanup(func() { _ = bizAsm.Close() })
	bizResp, err := bizAsm.Site.GetCliCatalog(memberCtx, sitepub.CliCatalogRequest{})
	if err != nil {
		t.Fatalf("RoleBusinessAPI GetCliCatalog failed: %v", err)
	}
	bizPaths := publicCatalogEntryPaths(bizResp.Entries)
	for _, forbidden := range []string{"mcp list", "tool list", "tool call"} {
		if slices.Contains(bizPaths, forbidden) {
			t.Errorf("RoleBusinessAPI catalog leaked unmounted MCP command %q", forbidden)
		}
	}
}

func TestCliCatalogScheduleFormsSurfacesAndDynamicMCPPrecedence(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(cfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	tenantID := uuid.NewV7()
	userID := uuid.NewV7()
	memberCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        userID,
		TenantID:       tenantID,
		Permissions:    memberCatalogPermissions(),
	})

	// 1. schedule list never advertises fake flags in either v1 or v2 surfaces.
	for _, surfaces := range [][]string{nil, {"customer_cli"}, {"customer_cli", "customer_cli_v2"}} {
		resp, callErr := asm.Site.GetCliCatalog(memberCtx, sitepub.CliCatalogRequest{
			Path:           []string{"schedule", "list"},
			ClientSurfaces: surfaces,
		})
		if callErr != nil {
			t.Fatalf("schedule list (%v): %v", surfaces, callErr)
		}
		if len(resp.Entries) != 1 {
			t.Fatalf("schedule list (%v): got %d entries, want 1", surfaces, len(resp.Entries))
		}
		gotForm := strings.Join(resp.Entries[0].Forms, "\n")
		if !strings.Contains(gotForm, "memoh schedule list [--all] [--page-size N] [--page-token TOKEN]") {
			t.Fatalf("schedule list (%v) form = %q", surfaces, gotForm)
		}
		for _, fake := range []string{"--conversation-id", "--include-disabled"} {
			if strings.Contains(gotForm, fake) {
				t.Fatalf("schedule list (%v) leaked fake flag %q in %q", surfaces, fake, gotForm)
			}
		}
	}

	// 2. ClientSurfaces compatibility: legacy customer_cli gets environment & no v2-only leaves,
	//    while customer_cli_v2 gets workspace primary & newly added session leaves.
	v1Resp, err := asm.Site.GetCliCatalog(memberCtx, sitepub.CliCatalogRequest{ClientSurfaces: []string{"customer_cli"}})
	if err != nil {
		t.Fatalf("v1 catalog: %v", err)
	}
	v1Paths := publicCatalogEntryPaths(v1Resp.Entries)
	if !slices.Contains(v1Paths, "environment list") || slices.Contains(v1Paths, "workspace list") {
		t.Fatalf("v1 catalog workspace/environment mismatch: %v", v1Paths)
	}
	for _, v2Only := range []string{
		"session delegate", "session send", "session resume",
		"session compact", "session config set", "session usage",
	} {
		if slices.Contains(v1Paths, v2Only) {
			t.Errorf("legacy customer_cli received v2-only command %q", v2Only)
		}
	}

	v2Resp, err := asm.Site.GetCliCatalog(memberCtx, sitepub.CliCatalogRequest{ClientSurfaces: []string{"customer_cli", "customer_cli_v2"}})
	if err != nil {
		t.Fatalf("v2 catalog: %v", err)
	}
	v2Paths := publicCatalogEntryPaths(v2Resp.Entries)
	if !slices.Contains(v2Paths, "workspace list") || slices.Contains(v2Paths, "environment list") {
		t.Fatalf("v2 catalog workspace/environment mismatch: %v", v2Paths)
	}
	for _, want := range []string{
		"session delegate", "session send", "session resume",
		"session compact", "session config set", "session usage",
	} {
		if !slices.Contains(v2Paths, want) {
			t.Errorf("v2 catalog missing %q", want)
		}
	}
	envAliasV2, err := asm.Site.GetCliCatalog(memberCtx, sitepub.CliCatalogRequest{
		Path:           []string{"environment", "connect"},
		ClientSurfaces: []string{"customer_cli", "customer_cli_v2"},
	})
	if err != nil || len(envAliasV2.Entries) != 1 || !slices.Equal(envAliasV2.Entries[0].Path, []string{"workspace", "connect"}) {
		t.Fatalf("v2 environment alias normalization = %+v, err=%v", envAliasV2.Entries, err)
	}

	// 3. Dynamic MCP case-insensitive precedence, disabled personal shadowing, reserved roots vs nested calls,
	//    and CallMcpTool authorization gating.
	disabledPersonalID := mcppub.NewServerID()
	shadowedTenantID := mcppub.NewServerID()
	enabledPersonalID := mcppub.NewServerID()
	overriddenTenantID := mcppub.NewServerID()
	nestedSiteID := mcppub.NewServerID()
	reservedWorkspaceID := mcppub.NewServerID()

	mcpStub := &catalogMCPStub{
		servers: []mcppub.Server{
			{
				ID:         disabledPersonalID,
				Name:       "GitHub",
				OwnerScope: mcppub.OwnerScopeUser,
				Enabled:    false,
				Status:     mcppub.ServerStatusDisabled,
				Transport:  mcppub.TransportStreamableHTTP,
			},
			{
				ID:         shadowedTenantID,
				Name:       "github",
				OwnerScope: mcppub.OwnerScopeTenant,
				Enabled:    true,
				Status:     mcppub.ServerStatusHealthy,
				Transport:  mcppub.TransportStreamableHTTP,
			},
			{
				ID:         enabledPersonalID,
				Name:       "Linear",
				OwnerScope: mcppub.OwnerScopeUser,
				Enabled:    true,
				Status:     mcppub.ServerStatusHealthy,
				Transport:  mcppub.TransportStreamableHTTP,
				ToolCount:  1,
			},
			{
				ID:         overriddenTenantID,
				Name:       "linear",
				OwnerScope: mcppub.OwnerScopeTenant,
				Enabled:    true,
				Status:     mcppub.ServerStatusHealthy,
				Transport:  mcppub.TransportStreamableHTTP,
				ToolCount:  2,
			},
			{
				ID:         nestedSiteID,
				Name:       "site",
				OwnerScope: mcppub.OwnerScopeTenant,
				Enabled:    true,
				Status:     mcppub.ServerStatusHealthy,
				Transport:  mcppub.TransportStreamableHTTP,
				ToolCount:  1,
			},
			{
				ID:         reservedWorkspaceID,
				Name:       "Workspace",
				OwnerScope: mcppub.OwnerScopeTenant,
				Enabled:    true,
				Status:     mcppub.ServerStatusHealthy,
				Transport:  mcppub.TransportStreamableHTTP,
			},
		},
		details: map[mcppub.ServerID]mcppub.ServerDetail{
			enabledPersonalID: {
				Server: mcppub.Server{
					ID: enabledPersonalID, Name: "Linear", OwnerScope: mcppub.OwnerScopeUser,
					Enabled: true, Status: mcppub.ServerStatusHealthy, Transport: mcppub.TransportStreamableHTTP,
				},
				Tools: []mcppub.Tool{{Name: "list_issues", Description: "List personal issues"}},
			},
			nestedSiteID: {
				Server: mcppub.Server{
					ID: nestedSiteID, Name: "site", OwnerScope: mcppub.OwnerScopeTenant,
					Enabled: true, Status: mcppub.ServerStatusHealthy, Transport: mcppub.TransportStreamableHTTP,
				},
				Tools: []mcppub.Tool{{Name: "fetch", Description: "Fetch page"}},
			},
		},
	}

	resolver := bootstrap.NewCliCatalogResolverForTest(asm.PublicRegistrar, asm.Container.SiteFeatures(), mcpStub)
	toolResp, err := resolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"tool"}})
	if err != nil {
		t.Fatalf("tool resolve failed: %v", err)
	}
	toolPaths := publicCatalogEntryPaths(toolResp.Entries)
	if !slices.Contains(toolPaths, "tool Linear") {
		t.Fatalf("expected personal Linear server in tool catalog: %v", toolPaths)
	}
	for _, forbidden := range []string{"tool github", "tool GitHub", "tool linear", "tool site", "tool Workspace"} {
		if slices.Contains(toolPaths, forbidden) {
			t.Errorf("root/tool catalog leaked shadowed or root-reserved MCP server %q in %v", forbidden, toolPaths)
		}
	}
	// Shadowed bare lookup must stay absent so unaddressable tenant server is not advertised.
	shadowedLookup, err := resolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"tool", "github"}})
	if err != nil {
		t.Fatalf("shadowed lookup error: %v", err)
	}
	if len(shadowedLookup.Entries) != 0 {
		t.Fatalf("disabled personal server failed to shadow tenant github lookup: %+v", shadowedLookup.Entries)
	}
	// Legacy nested `memoh tool site` lookup still resolves even though `site` is reserved at root level.
	nestedLookup, err := resolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"tool", "site"}})
	if err != nil {
		t.Fatalf("nested tool site lookup error: %v", err)
	}
	nestedPaths := publicCatalogEntryPaths(nestedLookup.Entries)
	if !slices.Equal(nestedPaths, []string{"tool site", "tool site fetch"}) {
		t.Fatalf("nested tool site entries = %v, want [tool site tool site fetch]", nestedPaths)
	}

	// 4. Non-callable MCP token (CallMcpTool denied) must not receive callable `--args`/`--file` forms.
	stricterCallRule := &rpckit.MethodRule{
		Plane:        commonv1.Plane_PLANE_CUSTOMER,
		Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
		Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
		AllowMachine: true,
		Permission:   sessionpub.PermProvidersWrite,
	}
	readOnlyResolver := bootstrap.NewCliCatalogResolverWithRuleOverridesForTest(
		asm.PublicRegistrar,
		map[string]*rpckit.MethodRule{
			agentsessionv1connect.McpServiceCallMcpToolProcedure: stricterCallRule,
		},
		asm.Container.SiteFeatures(),
		mcpStub,
	)
	roResp, err := readOnlyResolver(memberCtx, sitepub.CliCatalogRequest{Path: []string{"tool", "Linear"}})
	if err != nil {
		t.Fatalf("read-only tool Linear resolve failed: %v", err)
	}
	if len(roResp.Entries) != 2 {
		t.Fatalf("read-only tool Linear entries = %+v, want 2", roResp.Entries)
	}
	for _, entry := range roResp.Entries {
		joined := strings.Join(entry.Forms, "\n")
		if strings.Contains(joined, "--args") || strings.Contains(joined, "--file") {
			t.Errorf("non-callable MCP entry %v leaked callable form %q", entry.Path, joined)
		}
		if !strings.Contains(joined, "--help") {
			t.Errorf("non-callable MCP entry %v missing inspection form: %q", entry.Path, joined)
		}
	}
}

func newTestForwardingLeaf(t *testing.T) (uuid.UUID, tls.Certificate) {
	t.Helper()
	id := uuid.NewV7()
	name := id.String() + ".workspace.internal"
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	leaf := &x509.Certificate{
		Subject:     pkix.Name{CommonName: name},
		DNSNames:    []string{name},
		NotBefore:   time.Now().Add(-time.Minute),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
	if err != nil {
		t.Fatalf("create forwarding leaf: %v", err)
	}
	return id, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestCliCatalogSplitBusinessAPITrustedConnectorRoutingAndFailClosed(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	cfg.InternalRPC.Enabled = true
	cfg.InternalRPC.SharedSecret = config.NewSecret("split-catalog-internal-secret-minimum-32-chars")
	cfg.Security.SecretKey = config.NewSecret("split-catalog-master-secret-minimum-32-chars")

	apiNodeID, apiLeaf := newTestForwardingLeaf(t)
	connNodeID, connLeaf := newTestForwardingLeaf(t)
	forwarding := &workspacespi.Forwarding{
		Node:     apiNodeID,
		Identity: apiLeaf,
		Peers: map[uuid.UUID]workspacespi.ForwardPeer{
			connNodeID: {
				Address:     netip.MustParseAddrPort("127.0.0.1:19093"),
				Certificate: connLeaf.Certificate[0],
			},
		},
	}

	bizAsm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		Role: app.RoleBusinessAPI,
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension(RoleBusinessAPI): %v", err)
	}
	t.Cleanup(func() { _ = bizAsm.Close() })

	mcpStub := &catalogMCPStub{
		servers: []mcppub.Server{{
			ID:         mcppub.NewServerID(),
			Name:       "github",
			OwnerScope: mcppub.OwnerScopeTenant,
			Transport:  mcppub.TransportStreamableHTTP,
			Enabled:    true,
			Status:     mcppub.ServerStatusHealthy,
		}},
	}
	splitResolver, err := bootstrap.NewSplitCliCatalogResolverForTest(
		bizAsm.PublicRegistrar,
		bootstrap.Extension{Role: app.RoleBusinessAPI, WorkspaceForwarding: forwarding},
		true,
		true,
		bizAsm.Container.SiteFeatures(),
		mcpStub,
	)
	if err != nil {
		t.Fatalf("NewSplitCliCatalogResolverForTest: %v", err)
	}

	// Partition invariant: RoleBusinessAPI MUST NEVER mount connector procedures on PublicRegistrar or PublicRouter.
	for _, proc := range []string{
		workspacev1connect.ProcessControlServiceSpawnProcessProcedure,
		workspacev1connect.ProcessControlServiceGetProcessProcedure,
		workspacev1connect.ProcessControlServiceReadOutputProcedure,
		workspacev1connect.ProcessControlServiceSendInputProcedure,
		workspacev1connect.ProcessControlServiceKillProcessProcedure,
		agentsessionv1connect.McpServiceListMcpServersProcedure,
		agentsessionv1connect.McpServiceCallMcpToolProcedure,
	} {
		if _, ok := bizAsm.PublicRegistrar.RuleForProcedure(proc); ok {
			t.Fatalf("RoleBusinessAPI PublicRegistrar unexpectedly mounted connector procedure %s", proc)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, proc, nil)
		if bizAsm.PublicRouter.HasRoute(req) {
			t.Fatalf("RoleBusinessAPI PublicRouter unexpectedly mounted connector route %s", proc)
		}
	}

	ownerCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        uuid.NewV7(),
		TenantID:       uuid.NewV7(),
		Permissions: []authctx.Permission{
			iampub.PermTenantRead,
			sessionpub.PermChatUse,
			sessionpub.PermProvidersRead,
			sessionpub.PermProvidersWrite,
			workspacepub.PermUse,
			workspacepub.PermManage,
		},
	})
	ownerResp, err := splitResolver(ownerCtx, sitepub.CliCatalogRequest{
		ClientSurfaces: []string{"customer_cli", "customer_cli_v2"},
	})
	if err != nil {
		t.Fatalf("owner split GetCliCatalog failed: %v", err)
	}
	ownerPaths := publicCatalogEntryPaths(ownerResp.Entries)
	allConnectorCmds := []string{
		"script spawn", "script details", "script read", "script write", "script kill",
		"mcp list", "mcp status", "mcp add", "mcp remove", "mcp enable", "mcp disable", "mcp reconnect", "mcp transfer-scope",
		"tool list", "tool help", "tool inspect", "tool call",
	}
	for _, want := range allConnectorCmds {
		if !slices.Contains(ownerPaths, want) {
			t.Errorf("owner split RoleBusinessAPI catalog missing connector command %q", want)
		}
	}
	if !slices.Contains(ownerPaths, "tool github") {
		t.Errorf("owner split RoleBusinessAPI catalog missing dynamic MCP server entry %q", "tool github")
	}

	// Category 3 permission boundary: MEMBER without providers:write sees personal MCP/script/tool commands,
	// but MUST NOT see mcp transfer-scope.
	memberCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        uuid.NewV7(),
		TenantID:       uuid.NewV7(),
		Permissions: []authctx.Permission{
			iampub.PermTenantRead,
			sessionpub.PermChatUse,
			workspacepub.PermUse,
		},
	})
	memberResp, err := splitResolver(memberCtx, sitepub.CliCatalogRequest{
		ClientSurfaces: []string{"customer_cli", "customer_cli_v2"},
	})
	if err != nil {
		t.Fatalf("member split GetCliCatalog failed: %v", err)
	}
	memberPaths := publicCatalogEntryPaths(memberResp.Entries)
	for _, want := range []string{
		"script spawn", "script details", "script read", "script write", "script kill",
		"mcp list", "mcp status", "mcp add", "mcp remove", "mcp enable", "mcp disable", "mcp reconnect",
		"tool list", "tool help", "tool inspect", "tool call",
	} {
		if !slices.Contains(memberPaths, want) {
			t.Errorf("member split RoleBusinessAPI catalog missing authorized command %q", want)
		}
	}
	if slices.Contains(memberPaths, "mcp transfer-scope") {
		t.Error("member without providers:write unexpectedly saw mcp transfer-scope")
	}

	// Narrow PAT without workspace:use must NOT see ProcessControlService script commands;
	// narrow PAT without agentsession:chat:use must NOT see mcp or tool commands.
	noWsCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        uuid.NewV7(),
		TenantID:       uuid.NewV7(),
		Permissions:    []authctx.Permission{iampub.PermTenantRead, sessionpub.PermChatUse},
	})
	noWsResp, err := splitResolver(noWsCtx, sitepub.CliCatalogRequest{
		ClientSurfaces: []string{"customer_cli", "customer_cli_v2"},
	})
	if err != nil {
		t.Fatalf("no-workspace PAT GetCliCatalog failed: %v", err)
	}
	noWsPaths := publicCatalogEntryPaths(noWsResp.Entries)
	for _, forbidden := range []string{"script spawn", "script details", "script read", "script write", "script kill"} {
		if slices.Contains(noWsPaths, forbidden) {
			t.Errorf("PAT without workspace:use unexpectedly saw %q", forbidden)
		}
	}
	if !slices.Contains(noWsPaths, "mcp list") || !slices.Contains(noWsPaths, "tool list") {
		t.Errorf("PAT with agentsession:chat:use missing mcp/tool entries")
	}

	noChatCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        uuid.NewV7(),
		TenantID:       uuid.NewV7(),
		Permissions:    []authctx.Permission{iampub.PermTenantRead, workspacepub.PermUse},
	})
	noChatResp, err := splitResolver(noChatCtx, sitepub.CliCatalogRequest{
		ClientSurfaces: []string{"customer_cli", "customer_cli_v2"},
	})
	if err != nil {
		t.Fatalf("no-chat PAT GetCliCatalog failed: %v", err)
	}
	noChatPaths := publicCatalogEntryPaths(noChatResp.Entries)
	for _, forbidden := range []string{"mcp list", "mcp status", "tool list", "tool call"} {
		if slices.Contains(noChatPaths, forbidden) {
			t.Errorf("PAT without agentsession:chat:use unexpectedly saw %q", forbidden)
		}
	}
	if !slices.Contains(noChatPaths, "script spawn") {
		t.Errorf("PAT with workspace:use missing script spawn")
	}

	// Fail-closed invariants: no forwarding, empty peers, missing cert/addr, or unexpected inbound listener
	// MUST omit all 17 connector-hosted commands and dynamic MCP entries.
	dummyLn, lnErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if lnErr != nil {
		t.Fatalf("listen dummy: %v", lnErr)
	}
	t.Cleanup(func() { _ = dummyLn.Close() })
	for _, tc := range []struct {
		name string
		ext  bootstrap.Extension
	}{
		{name: "nil_forwarding", ext: bootstrap.Extension{Role: app.RoleBusinessAPI}},
		{name: "empty_peers", ext: bootstrap.Extension{Role: app.RoleBusinessAPI, WorkspaceForwarding: &workspacespi.Forwarding{}}},
		{name: "missing_cert", ext: bootstrap.Extension{Role: app.RoleBusinessAPI, WorkspaceForwarding: &workspacespi.Forwarding{
			Peers: map[uuid.UUID]workspacespi.ForwardPeer{connNodeID: {Address: netip.MustParseAddrPort("127.0.0.1:19093")}},
		}}},
		{name: "invalid_addr", ext: bootstrap.Extension{Role: app.RoleBusinessAPI, WorkspaceForwarding: &workspacespi.Forwarding{
			Peers: map[uuid.UUID]workspacespi.ForwardPeer{connNodeID: {Certificate: connLeaf.Certificate[0]}},
		}}},
		{name: "unexpected_listener", ext: bootstrap.Extension{Role: app.RoleBusinessAPI, WorkspaceForwarding: &workspacespi.Forwarding{
			Listener: dummyLn,
			Peers:    forwarding.Peers,
		}}},
	} {
		noConnResolver, resErr := bootstrap.NewSplitCliCatalogResolverForTest(
			bizAsm.PublicRegistrar, tc.ext, true, true, bizAsm.Container.SiteFeatures(), mcpStub,
		)
		if resErr != nil {
			t.Fatalf("NewSplitCliCatalogResolverForTest(%s): %v", tc.name, resErr)
		}
		noConnResp, callErr := noConnResolver(ownerCtx, sitepub.CliCatalogRequest{
			ClientSurfaces: []string{"customer_cli", "customer_cli_v2"},
		})
		if callErr != nil {
			t.Fatalf("%s GetCliCatalog failed: %v", tc.name, callErr)
		}
		noConnPaths := publicCatalogEntryPaths(noConnResp.Entries)
		for _, forbidden := range append(slices.Clone(allConnectorCmds), "tool github") {
			if slices.Contains(noConnPaths, forbidden) {
				t.Errorf("%s fail-closed RoleBusinessAPI leaked %q", tc.name, forbidden)
			}
		}
	}
}
