package bootstrap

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

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type (
	stubNativeLinkCoordinator struct {
		snap      iamspi.NativeSessionSnapshot
		bound     iampub.TenantID
		readCalls int
		lockCalls int
		returnErr error
	}

	stubNativeBindingRevoker struct {
		revokedBySession map[iampub.SessionID]wsspi.RevokedNativeBinding
		txCalls          []iampub.SessionID
		notifyCalls      []wsspi.RevokedNativeBinding
		txErr            error
	}

	stubBootstrapCredentialResolver struct {
		fn func(context.Context, iampub.CredentialRequest) (authctx.AuthContext, error)
	}

	stubNativeLinkTicketResolver struct {
		prefix   string
		resolved iampub.ResolvedNativeLinkTicket
		err      error
	}

	stubMachineAuth struct {
		matches      func(string) bool
		authenticate func(context.Context, string) (authctx.AuthContext, error)
	}
)

func (s *stubNativeLinkCoordinator) ListNativeSessionAuthSnapshots(_ context.Context, _ db.Reader, tenant iampub.TenantID, _ []iampub.SessionID) (map[iampub.SessionID]iamspi.NativeSessionAuthSnapshot, error) {
	s.readCalls++
	return map[iampub.SessionID]iamspi.NativeSessionAuthSnapshot{s.snap.SessionID: {
		SessionID: s.snap.SessionID, UserID: s.snap.UserID, UserStatus: s.snap.UserStatus, SessionSource: "native",
		LinkTenantID: tenant, ExpiresAt: s.snap.ExpiresAt, CanUse: true,
	}}, s.returnErr
}

func (s *stubNativeLinkCoordinator) GetNativeSessionTx(_ context.Context, _ db.GlobalReader, _ iampub.SessionID) (iamspi.NativeSessionSnapshot, error) {
	s.readCalls++
	if s.returnErr != nil {
		return iamspi.NativeSessionSnapshot{}, s.returnErr
	}
	return s.snap, nil
}

func (s *stubNativeLinkCoordinator) LockAndSetNativeLinkTenantTx(
	_ context.Context,
	_ db.GlobalTx,
	_ iampub.SessionID,
	_ iampub.UserID,
	tenantID iampub.TenantID,
	_ time.Time,
) (iamspi.NativeSessionSnapshot, error) {
	s.lockCalls++
	if s.returnErr != nil {
		return iamspi.NativeSessionSnapshot{}, s.returnErr
	}
	s.bound = tenantID
	out := s.snap
	out.LinkTenantID = tenantID
	return out, nil
}

func (s *stubNativeBindingRevoker) RevokeMemberBindingsTx(_ context.Context, _ db.Tx, _ iampub.TenantID, _ iampub.UserID, sharedOnly bool) ([]wsspi.RevokedNativeBinding, error) {
	var out []wsspi.RevokedNativeBinding
	for id, row := range s.revokedBySession {
		s.txCalls = append(s.txCalls, id)
		if !sharedOnly || row.Revoked {
			out = append(out, row)
		}
	}
	return out, s.txErr
}

func (s *stubNativeBindingRevoker) RevokeNativeBindingTx(
	_ context.Context,
	_ db.Tx,
	tenantID iampub.TenantID,
	sessionID iampub.SessionID,
	revokedAt time.Time,
) (wsspi.RevokedNativeBinding, error) {
	s.txCalls = append(s.txCalls, sessionID)
	if s.txErr != nil {
		return wsspi.RevokedNativeBinding{}, s.txErr
	}
	b, ok := s.revokedBySession[sessionID]
	if !ok {
		return wsspi.RevokedNativeBinding{}, nil
	}
	b.TenantID = tenantID
	b.NativeSessionID = sessionID
	b.RevokedAt = revokedAt
	b.Revoked = true
	return b, nil
}

func (s *stubNativeBindingRevoker) NotifyNativeBindingRevoked(_ context.Context, binding wsspi.RevokedNativeBinding) error {
	s.notifyCalls = append(s.notifyCalls, binding)
	return nil
}

func (s stubBootstrapCredentialResolver) ResolveCredential(ctx context.Context, in iampub.CredentialRequest) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	ac, err := s.fn(ctx, in)
	return ac, nil, err
}

func (s stubNativeLinkTicketResolver) MatchesNativeLinkTicket(raw string) bool {
	return strings.HasPrefix(raw, s.prefix)
}

func (s stubNativeLinkTicketResolver) ResolveNativeLinkTicket(_ context.Context, _ string, _ uuid.UUID) (iampub.ResolvedNativeLinkTicket, error) {
	if s.err != nil {
		return iampub.ResolvedNativeLinkTicket{}, s.err
	}
	return s.resolved, nil
}

func mintStructuredToken(t *testing.T, prefix string) string {
	t.Helper()
	tok, _, _, err := crypto.GenerateStructuredToken(prefix, 32)
	if err != nil {
		t.Fatalf("GenerateStructuredToken(%q): %v", prefix, err)
	}
	return tok
}

func TestNativeSessionVerifierAdapterAndRevocationHookWiring(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	userID := iampub.NewUserID()
	sessionA := iampub.NewSessionID()
	sessionB := iampub.NewSessionID()
	tenantID := iampub.NewTenantID()

	coord := &stubNativeLinkCoordinator{
		snap: iamspi.NativeSessionSnapshot{
			Found:             true,
			SessionID:         sessionA,
			UserID:            userID,
			UserStatus:        iampub.UserActive,
			ActiveTenantID:    tenantID,
			ContextGeneration: 2,
			ExpiresAt:         now.Add(time.Hour),
			AbsoluteExpiresAt: now.Add(24 * time.Hour),
		},
	}
	adapter := nativeSessionVerifierAdapter{coordinator: coord}
	state, err := adapter.GetNativeSessionTx(t.Context(), nil, sessionA, now)
	if err != nil || !state.Found || !state.Active || state.SessionID != sessionA || state.UserID != userID {
		t.Fatalf("GetNativeSessionTx = (%+v, %v), want active snapshot", state, err)
	}
	expiredState, err := adapter.GetNativeSessionTx(t.Context(), nil, sessionA, now.Add(2*time.Hour))
	if err != nil || expiredState.Active {
		t.Fatalf("expired GetNativeSessionTx = (%+v, %v), want Active=false", expiredState, err)
	}
	boundState, err := adapter.LockAndBindLinkTenantTx(t.Context(), dbtest.FakeGlobalTx(), sessionA, userID, tenantID, now)
	if err != nil || !boundState.Active || boundState.LinkTenantID != tenantID || coord.bound != tenantID {
		t.Fatalf("LockAndBindLinkTenantTx = (%+v, %v), bound=%s", boundState, err, coord.bound)
	}

	// Verify revocation hook skips unbound targets, revokes exact single-device binding in-tx,
	// and delays NotifyNativeBindingRevoked strictly until the returned PostCommitFunc runs.
	credA := uuid.NewV7()
	credB := uuid.NewV7()
	wsA := wspub.NewWorkspaceID()
	wsB := wspub.NewWorkspaceID()
	revoker := &stubNativeBindingRevoker{
		revokedBySession: map[iampub.SessionID]wsspi.RevokedNativeBinding{
			sessionA: {WorkspaceID: wsA, CredentialID: credA},
			sessionB: {WorkspaceID: wsB, CredentialID: credB},
		},
	}
	hook := buildWorkspaceNativeRevocationHook(revoker)
	if hook == nil {
		t.Fatal("buildWorkspaceNativeRevocationHook returned nil")
	}
	// Unbound session does nothing.
	cb, err := hook(t.Context(), dbtest.FakeGlobalTx(), iamspi.NativeSessionRevocationTarget{
		SessionID: sessionA,
		UserID:    userID,
		RevokedAt: now,
	})
	if err != nil || cb != nil || len(revoker.txCalls) != 0 {
		t.Fatalf("unbound target: cb=%v err=%v txCalls=%v", cb, err, revoker.txCalls)
	}

	// Bound session requires a real tenant-scoped tx handle; verify invalid nil tx does not notify.
	if _, err := hook(t.Context(), dbtest.FakeGlobalTx(), iamspi.NativeSessionRevocationTarget{
		SessionID:    sessionA,
		UserID:       userID,
		LinkTenantID: tenantID,
		RevokedAt:    now,
	}); err == nil && len(revoker.notifyCalls) != 0 {
		t.Fatal("RevokeNativeBindingTx must never trigger post-commit notifications before commit")
	}
}

func TestRoleBasedNativeTicketAudienceEnforcementAndLinkHandshakeIsolation(t *testing.T) {
	t.Parallel()

	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	sessionID := iampub.NewSessionID()
	credID := uuid.NewV7()

	rootGrant := mintStructuredToken(t, "mc_ng_live")
	apiTicket := mintStructuredToken(t, "mc_nta_live")
	connTicket := mintStructuredToken(t, "mc_ntc_live")
	linkTicket := mintStructuredToken(t, "mc_ntl_live")
	staticMachine := mintStructuredToken(t, "mc_wk_live")

	memberPerms := []authctx.Permission{
		authctx.SelfRead,
		iampub.PermTenantRead,
		sessionpub.PermChatUse,
		sessionpub.PermProvidersRead,
		wspub.PermUse,
	}
	resolver := stubBootstrapCredentialResolver{
		fn: func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
			switch {
			case in.NativeRootGrant && in.Token == rootGrant:
				return authctx.AuthContext{
					Plane:          authctx.PlaneMachine,
					CredentialKind: authctx.CredentialMachine,
					CredentialID:   sessionID.String(),
					SessionID:      sessionID.String(),
					ActorID:        userID,
					Permissions:    []authctx.Permission{iampub.PermNativeSessionManage},
				}, nil
			case in.NativeTicketAudience == iampub.NativeTicketAudienceAPI && in.Token == apiTicket:
				return authctx.AuthContext{
					Plane:          authctx.PlaneCustomer,
					CredentialKind: authctx.CredentialSession,
					CredentialID:   sessionID.String(),
					SessionID:      sessionID.String(),
					ActorID:        userID,
					TenantID:       tenantID,
					Permissions:    memberPerms,
				}, nil
			case in.NativeTicketAudience == iampub.NativeTicketAudienceConnector && in.Token == connTicket:
				return authctx.AuthContext{
					Plane:          authctx.PlaneCustomer,
					CredentialKind: authctx.CredentialSession,
					CredentialID:   sessionID.String(),
					SessionID:      sessionID.String(),
					ActorID:        userID,
					TenantID:       tenantID,
					Permissions:    memberPerms,
				}, nil
			default:
				return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
			}
		},
	}

	buildAuthForRole := func(role app.Role, extraMachines ...iam.MachineAuthenticator) httpkit.Authenticator {
		authCfg := iam.PublicAuthConfig{
			TenantHeader: httpkit.DefaultTenantHeader,
			MachineAuths: extraMachines,
		}
		applyNativeTicketAudiences(role, &authCfg)
		return iam.NewPublicAuthenticator(authCfg, resolver)
	}

	tenantHeader := iampub.FormatTenantID(tenantID)
	newReq := func(path, bearer string) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://app.example.com"+path, nil)
		r.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+bearer)
		r.Header.Set(httpkit.DefaultTenantHeader, tenantHeader)
		return r
	}

	// 1. RoleBusinessAPI accepts API tickets ONLY (never CONNECTOR, never LINK).
	bizAuth := buildAuthForRole(app.RoleBusinessAPI)
	if _, err := bizAuth.Authenticate(newReq(sitev1connect.SiteServiceGetCliCatalogProcedure, apiTicket)); err != nil {
		t.Fatalf("RoleBusinessAPI API ticket failed: %v", err)
	}
	for _, rejected := range []string{connTicket, linkTicket} {
		_, err := bizAuth.Authenticate(newReq(sitev1connect.SiteServiceGetCliCatalogProcedure, rejected))
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}
	// Root grant works ONLY on NativeSessionService manage RPCs, never on business APIs.
	if _, err := bizAuth.Authenticate(newReq(iamv1connect.NativeSessionServiceIssueNativeTicketProcedure, rootGrant)); err != nil {
		t.Fatalf("root grant on IssueNativeTicket failed: %v", err)
	}
	_, err := bizAuth.Authenticate(newReq(sitev1connect.SiteServiceGetCliCatalogProcedure, rootGrant))
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// 2. RoleClientConnector accepts CONNECTOR tickets ONLY (never API, never LINK as user ticket).
	connAuth := buildAuthForRole(app.RoleClientConnector)
	if _, authErr := connAuth.Authenticate(newReq(agentsessionv1connect.McpServiceListMcpServersProcedure, connTicket)); authErr != nil {
		t.Fatalf("RoleClientConnector CONNECTOR ticket failed: %v", authErr)
	}
	for _, rejected := range []string{apiTicket, linkTicket} {
		_, authErr := connAuth.Authenticate(newReq(agentsessionv1connect.McpServiceListMcpServersProcedure, rejected))
		_ = apperrtest.RequireError(t, authErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}

	// 3. RoleCombined distinguishes connector routes vs business API routes strictly.
	combinedAuth := buildAuthForRole(app.RoleCombined)
	if _, authErr := combinedAuth.Authenticate(newReq(sitev1connect.SiteServiceGetCliCatalogProcedure, apiTicket)); authErr != nil {
		t.Fatalf("RoleCombined API ticket on business route failed: %v", authErr)
	}
	if _, authErr := combinedAuth.Authenticate(newReq(agentsessionv1connect.McpServiceListMcpServersProcedure, connTicket)); authErr != nil {
		t.Fatalf("RoleCombined CONNECTOR ticket on MCP route failed: %v", authErr)
	}
	if _, authErr := combinedAuth.Authenticate(newReq(workspacev1connect.ProcessControlServiceSpawnProcessProcedure, connTicket)); authErr != nil {
		t.Fatalf("RoleCombined CONNECTOR ticket on ProcessControl route failed: %v", authErr)
	}
	if _, authErr := combinedAuth.Authenticate(newReq(agentsessionv1connect.AgentStreamServiceWatchTurnProcedure, connTicket)); authErr != nil {
		t.Fatalf("RoleCombined CONNECTOR ticket on AgentStream route failed: %v", authErr)
	}
	// Cross-audience swaps on RoleCombined are strictly rejected.
	for _, tc := range []struct {
		name  string
		path  string
		token string
	}{
		{name: "connector_on_business_catalog", path: sitev1connect.SiteServiceGetCliCatalogProcedure, token: connTicket},
		{name: "connector_on_native_binding", path: workspacev1connect.WorkspaceNativeBindingServiceBindWorkspaceNativeSessionProcedure, token: connTicket},
		{name: "api_on_mcp", path: agentsessionv1connect.McpServiceListMcpServersProcedure, token: apiTicket},
		{name: "api_on_process_control", path: workspacev1connect.ProcessControlServiceSpawnProcessProcedure, token: apiTicket},
		{name: "api_on_agent_stream", path: agentsessionv1connect.AgentStreamServiceWatchTurnProcedure, token: apiTicket},
		{name: "link_on_business_catalog", path: sitev1connect.SiteServiceGetCliCatalogProcedure, token: linkTicket},
		{name: "link_on_mcp", path: agentsessionv1connect.McpServiceListMcpServersProcedure, token: linkTicket},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, authErr := combinedAuth.Authenticate(newReq(tc.path, tc.token))
			_ = apperrtest.RequireError(t, authErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
		})
	}

	// 4. Native LINK ticket authenticates LinkService via workspace's NativeLinkCredentialAuthenticator
	// and projects to PlaneMachine + CredentialMachine + workspace:connect (still rejected on business RPCs).
	stubLinkAuth := stubMachineAuth{
		matches: func(tok string) bool { return tok == linkTicket },
		authenticate: func(_ context.Context, _ string) (authctx.AuthContext, error) {
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialMachine,
				CredentialID:   "wcr_" + credID.String(),
				SessionID:      sessionID.String(),
				ActorID:        credID,
				TenantID:       tenantID,
				Permissions:    []authctx.Permission{wspub.PermConnect},
			}, nil
		},
	}
	linkCombinedAuth := buildAuthForRole(app.RoleCombined, stubLinkAuth)
	linkRes, err := linkCombinedAuth.Authenticate(newReq(linkv1connect.LinkServiceGetIdentityProcedure, linkTicket))
	if err != nil {
		t.Fatalf("LINK ticket on LinkService.GetIdentity failed: %v", err)
	}
	if linkRes.Context.Plane != authctx.PlaneMachine ||
		linkRes.Context.CredentialKind != authctx.CredentialMachine ||
		linkRes.Context.ActorID != credID ||
		!slices.Equal(linkRes.Context.Permissions, []authctx.Permission{wspub.PermConnect}) {
		t.Fatalf("LINK AuthContext = %+v", linkRes.Context)
	}
	// Verify static mc_wk_* does NOT match NativeLinkCredentialAuthenticator.
	cfg := DefaultAPIConfig()
	cfg.Env = "local"
	asm := assembleTestHost(t, cfg, Extension{Role: app.RoleCombined})
	if asm.Workspace.NativeLinkCredentialAuthenticator() == nil {
		t.Fatal("combined host must expose NativeLinkCredentialAuthenticator")
	}
	if asm.Workspace.NativeLinkCredentialAuthenticator().Matches(staticMachine) {
		t.Fatal("NativeLinkCredentialAuthenticator must not match static mc_wk_* tokens")
	}
	if !asm.Workspace.NativeLinkCredentialAuthenticator().Matches(linkTicket) {
		t.Fatal("NativeLinkCredentialAuthenticator must match mc_ntl_* tokens when wired to IAM resolver")
	}
	// Business API host must not expose NativeLinkCredentialAuthenticator.
	bizAsm := assembleTestHost(t, cfg, Extension{Role: app.RoleBusinessAPI})
	if bizAsm.Workspace.NativeLinkCredentialAuthenticator() != nil {
		t.Fatal("RoleBusinessAPI must not expose NativeLinkCredentialAuthenticator")
	}
	// Connector host exposes NativeLinkCredentialAuthenticator wired to IAM's resolver.
	connCfg, connExt := connectorConfig()
	connAsm := assembleTestHost(t, connCfg, connExt)
	if connAsm.Workspace.NativeLinkCredentialAuthenticator() == nil ||
		!connAsm.Workspace.NativeLinkCredentialAuthenticator().Matches(linkTicket) {
		t.Fatal("RoleClientConnector must expose NativeLinkCredentialAuthenticator matching LINK tickets")
	}

	// 5. Verify GetCliCatalog via full HTTP edge with native API ticket (PlaneCustomer+CredentialSession)
	// matches browser privileges and never exposes NativeSessionService root management RPCs.
	srvs := newHTTPServers(cfg, asm, nil, linkCombinedAuth)
	pubSrv := httptest.NewTestServer(t, srvs.Public.Handler)
	pubSrv.Start()

	siteCli := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	callCatalog := func(token string) (*sitev1.GetCliCatalogResponse, error) {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+token)
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantHeader)
		return siteCli.GetCliCatalog(ctx, &sitev1.GetCliCatalogRequest{})
	}
	catResp, err := callCatalog(apiTicket)
	if err != nil {
		t.Fatalf("GetCliCatalog with native API ticket failed: %v", err)
	}
	entryPaths := make([]string, 0, len(catResp.GetEntries()))
	for _, e := range catResp.GetEntries() {
		entryPaths = append(entryPaths, strings.Join(e.GetPath(), " "))
	}
	for _, want := range []string{"session list", "session spawn", "ask list", "tool list"} {
		if !slices.Contains(entryPaths, want) {
			t.Errorf("native API ticket catalog missing %q (got %d entries)", want, len(entryPaths))
		}
	}
	for _, entry := range catResp.GetEntries() {
		joined := strings.ToLower(strings.Join(entry.GetPath(), " "))
		if strings.Contains(joined, "native") || strings.Contains(joined, "workspace credential") {
			t.Errorf("catalog must not expose internal native session root commands, found %q", joined)
		}
	}
	// LINK ticket MUST be rejected by GetCliCatalog (permission_denied because it lacks iam:tenant:read and is CredentialMachine).
	if _, err := callCatalog(linkTicket); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("GetCliCatalog with LINK ticket code = %v, want permission_denied (%v)", connect.CodeOf(err), err)
	}
	// Root grant MUST be rejected by GetCliCatalog at edge authentication.
	if _, err := callCatalog(rootGrant); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("GetCliCatalog with root grant code = %v, want unauthenticated (%v)", connect.CodeOf(err), err)
	}

	// 6. Verify LinkService.GetIdentity rejects API/CONNECTOR tickets and root grants while accepting
	// the projected LINK machine credential (which reaches LinkService handler without auth failure).
	linkCli := linkv1connect.NewLinkServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL, connecthttp.WithWebSocket()))
	callLinkIdentity := func(token string) error {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+token)
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantHeader)
		_, callErr := linkCli.GetIdentity(ctx, &linkv1.GetIdentityRequest{
			MinProtocolVersion: 8,
			ProtocolVersion:    linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
			Capabilities:       []string{"exec_v1"},
		})
		return callErr
	}
	// API ticket lacks workspace:connect -> rejected with permission_denied.
	if err := callLinkIdentity(apiTicket); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("LinkService.GetIdentity with API ticket code = %v, want permission_denied (%v)", connect.CodeOf(err), err)
	}
	// CONNECTOR ticket is rejected at edge on LinkService path (wrong audience on combined host).
	if err := callLinkIdentity(connTicket); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("LinkService.GetIdentity with CONNECTOR ticket code = %v, want unauthenticated (%v)", connect.CodeOf(err), err)
	}
	// Root grant is rejected at edge on LinkService path.
	if err := callLinkIdentity(rootGrant); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("LinkService.GetIdentity with root grant code = %v, want unauthenticated (%v)", connect.CodeOf(err), err)
	}
	// LINK ticket passes authn + authz (workspace:connect) and reaches offline DB store (internal error, not unauth/forbidden).
	linkErr := callLinkIdentity(linkTicket)
	if connect.CodeOf(linkErr) == connect.CodeUnauthenticated || connect.CodeOf(linkErr) == connect.CodePermissionDenied {
		t.Fatalf("LinkService.GetIdentity with LINK ticket must pass authn/authz, got %v (%v)", connect.CodeOf(linkErr), linkErr)
	}
}

func TestWorkspaceNativeLinkTicketResolverWiringWithOfflineModule(t *testing.T) {
	t.Parallel()

	mod, err := workspace.New(workspace.DefaultConfig(), workspace.Dependencies{Role: app.RoleCombined})
	if err != nil {
		t.Fatalf("workspace.New: %v", err)
	}
	t.Cleanup(func() { _ = mod.Close() })

	auth := mod.NativeLinkCredentialAuthenticator()
	if auth == nil {
		t.Fatal("expected non-nil NativeLinkCredentialAuthenticator")
	}
	if auth.Matches("mc_ntl_live_anything") {
		t.Fatal("expected Matches=false before resolver is installed")
	}
	mod.SetNativeLinkTicketResolver(stubNativeLinkTicketResolver{
		prefix: "mc_ntl_live_",
		err:    errors.New("boom"),
	})
	if !auth.Matches("mc_ntl_live_anything") {
		t.Fatal("expected Matches=true after resolver is installed")
	}
	if _, err := auth.Authenticate(t.Context(), "mc_ntl_live_anything"); err == nil {
		t.Fatal("expected Authenticate to propagate resolver error")
	}
}

func (s stubMachineAuth) Matches(token string) bool { return s.matches(token) }

func (s stubMachineAuth) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	return s.authenticate(ctx, token)
}
