package memohcli_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type fakeOwnerDaemon struct {
	mu            sync.Mutex
	status        ownercontract.StatusResponse
	statusErr     error
	statusCalls   int
	accessCalls   []ownercontract.AccessRequest
	loginCalls    []ownercontract.LoginRequest
	teamCalls     []ownercontract.TeamRequest
	logoutCalls   []ownercontract.LogoutRequest
	bindLinkCalls []ownercontract.LinkBindingRequest
	accessFn      func(context.Context, ownercontract.AccessRequest) (ownercontract.AccessResponse, error)
	loginFn       func(context.Context, ownercontract.LoginRequest) (ownercontract.LoginResponse, error)
	teamFn        func(context.Context, ownercontract.TeamRequest) (ownercontract.TeamResponse, error)
	logoutFn      func(context.Context, ownercontract.LogoutRequest) (ownercontract.LogoutResponse, error)
	bindLinkFn    func(context.Context, ownercontract.LinkBindingRequest) (ownercontract.LinkBindingResponse, error)
	watchCh       chan struct{}
	watchStarted  chan struct{}
	watchOnce     sync.Once
}

type unifiedBackend struct {
	sitev1connect.UnimplementedSiteServiceHandler
	iamv1connect.UnimplementedAccountServiceHandler
	iamv1connect.UnimplementedTenantServiceHandler
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
	agentsessionv1connect.UnimplementedAgentChatServiceHandler
	agentsessionv1connect.UnimplementedMcpServiceHandler
	workspacev1connect.UnimplementedProcessControlServiceHandler
	workspacev1connect.UnimplementedExecutionServiceHandler
	workspacev1connect.UnimplementedMachineCredentialServiceHandler
	workspacev1connect.UnimplementedWorkspaceNativeBindingServiceHandler

	mu             sync.Mutex
	requests       []recordedHTTPReq
	onGetConvState func()
	onReadOutput   func(context.Context) (*workspacev1.ReadOutputResponse, error)
	onAwaitEvent   func(context.Context) (*agentsessionv1.AwaitEventResponse, error)
	onGetCred      func(context.Context, *workspacev1.GetWorkspaceCredentialRequest) (*workspacev1.GetWorkspaceCredentialResponse, error)
	onBindSession  func(context.Context, *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error)
	submitCalls    atomic.Int32
	deleteCalls    atomic.Int32
	sendInputCalls atomic.Int32
	getCredCalls   atomic.Int32
	bindCalls      atomic.Int32
}

type recordedHTTPReq struct {
	Path   string
	Auth   string
	Tenant string
}

type ownerCallCounts struct {
	status   int
	access   int
	login    int
	team     int
	logout   int
	bindLink int
}

func newFakeOwnerDaemon(st ownercontract.StatusResponse) *fakeOwnerDaemon {
	return &fakeOwnerDaemon{
		status:       st,
		watchCh:      make(chan struct{}),
		watchStarted: make(chan struct{}),
	}
}

func (f *fakeOwnerDaemon) Status(ctx context.Context, req ownercontract.StatusRequest) (ownercontract.StatusResponse, error) {
	f.mu.Lock()
	f.statusCalls++
	if req.WaitAfterRevision == nil {
		st, err := f.status, f.statusErr
		f.mu.Unlock()
		return st, err
	}
	target := *req.WaitAfterRevision
	if f.statusErr != nil || f.status.Revision > target || f.status.Mode != ownercontract.ModeActive {
		st, err := f.status, f.statusErr
		f.mu.Unlock()
		return st, err
	}
	ch := f.watchCh
	f.watchOnce.Do(func() { close(f.watchStarted) })
	f.mu.Unlock()

	wait := req.Timeout
	if wait <= 0 {
		wait = 5 * time.Second
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ch:
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.status, f.statusErr
	case <-timer.C:
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.status, f.statusErr
	case <-ctx.Done():
		return ownercontract.StatusResponse{}, ctx.Err()
	}
}

func (f *fakeOwnerDaemon) Access(ctx context.Context, req ownercontract.AccessRequest) (ownercontract.AccessResponse, error) {
	f.mu.Lock()
	f.accessCalls = append(f.accessCalls, req)
	fn := f.accessFn
	st := f.status
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	teamID := req.TeamID
	if teamID == "" {
		teamID = st.TeamID
	}
	tokPrefix := "tok_api_"
	if req.Audience == ownercontract.AudienceConnector {
		tokPrefix = "tok_conn_"
	}
	return ownercontract.AccessResponse{
		BaseURL:          st.Server,
		ConnectorBaseURL: st.Connector,
		UserID:           st.UserID,
		TeamID:           teamID,
		SessionID:        st.SessionID,
		Revision:         st.Revision,
		LeaseID:          "lease_1",
		AccessToken:      tokPrefix + "1",
		ExpiresAt:        time.Now().Add(5 * time.Minute),
	}, nil
}

func (f *fakeOwnerDaemon) Login(ctx context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
	f.mu.Lock()
	f.loginCalls = append(f.loginCalls, req)
	fn := f.loginFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return ownercontract.LoginResponse{}, ownercontract.ErrDaemonUnavailable
}

func (f *fakeOwnerDaemon) Team(ctx context.Context, req ownercontract.TeamRequest) (ownercontract.TeamResponse, error) {
	f.mu.Lock()
	f.teamCalls = append(f.teamCalls, req)
	fn := f.teamFn
	st := f.status
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return ownercontract.TeamResponse{
		UserID:            st.UserID,
		TeamID:            req.TargetTeamID,
		SessionID:         st.SessionID,
		Revision:          st.Revision + 1,
		ContextGeneration: st.ContextGeneration + 1,
	}, nil
}

func (f *fakeOwnerDaemon) Logout(ctx context.Context, req ownercontract.LogoutRequest) (ownercontract.LogoutResponse, error) {
	f.mu.Lock()
	f.logoutCalls = append(f.logoutCalls, req)
	fn := f.logoutFn
	st := f.status
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return ownercontract.LogoutResponse{
		LocalCleared:     true,
		RemoteRevocation: ownercontract.RemoteRevocationConfirmed,
		LinkClosed:       st.LinkBound,
		SessionID:        st.SessionID,
	}, nil
}

func (f *fakeOwnerDaemon) BindLink(ctx context.Context, req ownercontract.LinkBindingRequest) (ownercontract.LinkBindingResponse, error) {
	f.mu.Lock()
	f.bindLinkCalls = append(f.bindLinkCalls, req)
	fn := f.bindLinkFn
	st := f.status
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	newRev := st.Revision + 1
	f.mu.Lock()
	f.status.Revision = newRev
	f.status.LinkBound = true
	if f.status.LocalWorkspace != nil {
		f.status.LocalWorkspace.Bound = true
		f.status.LocalWorkspace.CredentialID = req.CredentialID
	}
	f.mu.Unlock()
	return ownercontract.LinkBindingResponse{
		Bound:        true,
		WorkspaceID:  req.WorkspaceID,
		CredentialID: req.CredentialID,
		Revision:     newRev,
	}, nil
}

func (f *fakeOwnerDaemon) setStatus(st ownercontract.StatusResponse) {
	f.mu.Lock()
	f.status = st
	ch := f.watchCh
	f.watchCh = make(chan struct{})
	f.mu.Unlock()
	close(ch)
}

func (f *fakeOwnerDaemon) counts() ownerCallCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return ownerCallCounts{
		status:   f.statusCalls,
		access:   len(f.accessCalls),
		login:    len(f.loginCalls),
		team:     len(f.teamCalls),
		logout:   len(f.logoutCalls),
		bindLink: len(f.bindLinkCalls),
	}
}

func (b *unifiedBackend) GetCliCatalog(_ context.Context, req *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
	entries := []*sitev1.CliCatalogEntry{
		{
			Path:    []string{"session", "list"},
			Group:   "session",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
			Summary: "List conversations",
			Forms:   []string{"memoh session list"},
		},
		{
			Path:    []string{"ask", "list"},
			Group:   "ask",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
			Summary: "List pending questions",
			Forms:   []string{"memoh ask list --agent ID"},
		},
	}
	path := req.GetPath()
	var matched []*sitev1.CliCatalogEntry
	for _, e := range entries {
		if len(e.GetPath()) >= len(path) && slices.Equal(e.GetPath()[:len(path)], path) {
			matched = append(matched, e)
		}
	}
	return &sitev1.GetCliCatalogResponse{Entries: matched}, nil
}

func (b *unifiedBackend) GetMe(_ context.Context, _ *iamv1.GetMeRequest) (*iamv1.GetMeResponse, error) {
	return &iamv1.GetMeResponse{
		User: &iamv1.User{Id: "usr_owner", Email: "owner@example.test", DisplayName: "Owner", Handle: "owner"},
	}, nil
}

func (b *unifiedBackend) ListMyTenants(_ context.Context, _ *iamv1.ListMyTenantsRequest) (*iamv1.ListMyTenantsResponse, error) {
	return &iamv1.ListMyTenantsResponse{
		Items: []*iamv1.TenantMembership{
			{Tenant: &iamv1.Tenant{Id: "tnt_alpha", Slug: "alpha", DisplayName: "Alpha"}},
			{Tenant: &iamv1.Tenant{Id: "tnt_beta", Slug: "beta", DisplayName: "Beta"}},
		},
	}, nil
}

func (b *unifiedBackend) ListConversations(_ context.Context, _ *agentsessionv1.ListConversationsRequest) (*agentsessionv1.ListConversationsResponse, error) {
	return &agentsessionv1.ListConversationsResponse{}, nil
}

func (b *unifiedBackend) GetConversation(_ context.Context, _ *agentsessionv1.GetConversationRequest) (*agentsessionv1.GetConversationResponse, error) {
	return &agentsessionv1.GetConversationResponse{}, nil
}

func (b *unifiedBackend) GetConversationState(_ context.Context, _ *agentsessionv1.GetConversationStateRequest) (*agentsessionv1.GetConversationStateResponse, error) {
	if b.onGetConvState != nil {
		b.onGetConvState()
	}
	return &agentsessionv1.GetConversationStateResponse{
		State: &agentsessionv1.ConversationState{TurnClock: 5, RevertClock: 2},
	}, nil
}

func (b *unifiedBackend) AwaitEvent(ctx context.Context, _ *agentsessionv1.AwaitEventRequest) (*agentsessionv1.AwaitEventResponse, error) {
	if b.onAwaitEvent != nil {
		return b.onAwaitEvent(ctx)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *unifiedBackend) SubmitControl(_ context.Context, req *agentsessionv1.SubmitControlRequest) (*agentsessionv1.SubmitControlResponse, error) {
	b.submitCalls.Add(1)
	return &agentsessionv1.SubmitControlResponse{
		ConversationId: req.GetConversationId(),
		MessageId:      req.GetMessageId(),
	}, nil
}

func (b *unifiedBackend) DeleteConversation(_ context.Context, _ *agentsessionv1.DeleteConversationRequest) (*agentsessionv1.DeleteConversationResponse, error) {
	b.deleteCalls.Add(1)
	return &agentsessionv1.DeleteConversationResponse{}, nil
}

func (b *unifiedBackend) ListMcpServers(_ context.Context, _ *agentsessionv1.ListMcpServersRequest) (*agentsessionv1.ListMcpServersResponse, error) {
	return &agentsessionv1.ListMcpServersResponse{}, nil
}

func (b *unifiedBackend) ListExecutions(_ context.Context, _ *workspacev1.ListExecutionsRequest) (*workspacev1.ListExecutionsResponse, error) {
	return &workspacev1.ListExecutionsResponse{}, nil
}

func (b *unifiedBackend) GetProcess(_ context.Context, req *workspacev1.GetProcessRequest) (*workspacev1.GetProcessResponse, error) {
	return &workspacev1.GetProcessResponse{
		Process: &workspacev1.Process{
			WorkspaceId: req.GetWorkspaceId(),
			ExecutionId: req.GetExecutionId(),
		},
	}, nil
}

func (b *unifiedBackend) ReadOutput(ctx context.Context, _ *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
	if b.onReadOutput != nil {
		return b.onReadOutput(ctx)
	}
	return &workspacev1.ReadOutputResponse{ByteOffset: 0, NextByteOffset: 0}, nil
}

func (b *unifiedBackend) SendInput(_ context.Context, _ *workspacev1.SendInputRequest) (*workspacev1.SendInputResponse, error) {
	b.sendInputCalls.Add(1)
	return &workspacev1.SendInputResponse{Outcome: workspacev1.OperationOutcome_OPERATION_OUTCOME_OK}, nil
}

func (b *unifiedBackend) GetWorkspaceCredential(ctx context.Context, req *workspacev1.GetWorkspaceCredentialRequest) (*workspacev1.GetWorkspaceCredentialResponse, error) {
	b.getCredCalls.Add(1)
	if b.onGetCred != nil {
		return b.onGetCred(ctx, req)
	}
	return &workspacev1.GetWorkspaceCredentialResponse{
		Credential: &workspacev1.WorkspaceCredential{
			Id:          "wcr_old_static_1",
			WorkspaceId: req.GetWorkspaceId(),
		},
	}, nil
}

func (b *unifiedBackend) BindWorkspaceNativeSession(ctx context.Context, req *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
	b.bindCalls.Add(1)
	if b.onBindSession != nil {
		return b.onBindSession(ctx, req)
	}
	return &workspacev1.BindWorkspaceNativeSessionResponse{
		CredentialId: "wcr_native_bound_1",
		WorkspaceId:  req.GetWorkspaceId(),
		Bound:        true,
	}, nil
}

func (b *unifiedBackend) recorded() []recordedHTTPReq {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.requests)
}

func newUnifiedTestServer(t *testing.T, b *unifiedBackend, middleware func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	cs := connect.NewServer()
	sitev1connect.RegisterSiteServiceHandler(cs, b)
	iamv1connect.RegisterAccountServiceHandler(cs, b)
	iamv1connect.RegisterTenantServiceHandler(cs, b)
	agentsessionv1connect.RegisterAgentObservationServiceHandler(cs, b)
	agentsessionv1connect.RegisterAgentChatServiceHandler(cs, b)
	agentsessionv1connect.RegisterMcpServiceHandler(cs, b)
	workspacev1connect.RegisterProcessControlServiceHandler(cs, b)
	workspacev1connect.RegisterExecutionServiceHandler(cs, b)
	workspacev1connect.RegisterMachineCredentialServiceHandler(cs, b)
	workspacev1connect.RegisterWorkspaceNativeBindingServiceHandler(cs, b)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.requests = append(b.requests, recordedHTTPReq{
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Tenant: r.Header.Get(httpkit.DefaultTenantHeader),
		})
		b.mu.Unlock()
		mux.ServeHTTP(w, r)
	})
	if middleware != nil {
		handler = middleware(handler)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func writeLegacyProfile(t *testing.T, xdgDir, name, serverURL, token, tenantID string) {
	t.Helper()
	store, err := clikit.NewStore("memoh", func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdgDir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if saveErr := store.Save(&clikit.Config{
		CurrentProfile: name,
		Profiles: map[string]*clikit.Profile{
			name: {
				Server:   serverURL,
				Token:    token,
				TenantID: tenantID,
				Subject:  "Legacy <legacy@example.test>",
			},
		},
	}); saveErr != nil {
		t.Fatalf("store.Save: %v", saveErr)
	}
}

func writeOwnerStateMarker(t *testing.T, serviceDir string) {
	t.Helper()
	ownerDir := filepath.Join(serviceDir, "owner")
	if err := os.MkdirAll(ownerDir, 0o700); err != nil {
		t.Fatalf("mkdir owner dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerDir, "state.json"), []byte(`{"schema":1,"mode":"signed_out","revision":2}`), 0o600); err != nil {
		t.Fatalf("write owner state.json: %v", err)
	}
}

func TestFourLevelIdentityPrecedenceAndFailClosedIsolation(t *testing.T) {
	t.Parallel()

	apiBackend := &unifiedBackend{}
	apiSrv := newUnifiedTestServer(t, apiBackend, nil)
	legacyBackend := &unifiedBackend{}
	legacySrv := newUnifiedTestServer(t, legacyBackend, nil)

	xdgDir := t.TempDir()
	writeLegacyProfile(t, xdgDir, "default", legacySrv.URL, "mc_pat_legacy_default", "tnt_legacy")

	// Priority 1: managed markers strictly bypass owner IPC and legacy profiles.
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
	}{
		{
			name: "tool_socket_blocks_owner_and_legacy",
			env:  map[string]string{"XDG_CONFIG_HOME": xdgDir, "MEMOHD_TOOL_SOCKET": "/tmp/memoh-tool-x/cli"},
			args: []string{"session", "list"},
		},
		{
			name: "execution_id_blocks_owner_and_legacy",
			env:  map[string]string{"XDG_CONFIG_HOME": xdgDir, "MEMOHD_EXECUTION_ID": "exec_1"},
			args: []string{"config", "status"},
		},
		{
			name: "no_profile_blocks_owner_and_legacy",
			env:  map[string]string{"XDG_CONFIG_HOME": xdgDir, runtime.EnvNoProfile: "1"},
			args: []string{"session", "list"},
		},
	} {
		t.Run("priority1_"+tc.name, func(t *testing.T) {
			t.Parallel()
			owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
				Mode:      ownercontract.ModeActive,
				Server:    apiSrv.URL,
				UserID:    "usr_owner",
				TeamID:    "tnt_owner",
				SessionID: "ses_1",
				Revision:  1,
			})
			var out, diag bytes.Buffer
			app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
			app.Stdout, app.Stderr = &out, &diag
			app.Getenv = func(k string) string { return tc.env[k] }
			if code := app.Run(t.Context(), tc.args); code != clikit.ExitConfig {
				t.Fatalf("code=%d want %d stderr=%s", code, clikit.ExitConfig, diag.String())
			}
			c := owner.counts()
			if c.status+c.access+c.login+c.team+c.logout != 0 {
				t.Fatalf("managed invocation touched owner IPC: %+v", c)
			}
		})
	}

	// Priority 2: explicit --token / --profile never touch owner IPC and never mix with owner credentials.
	t.Run("priority2_explicit_token_and_profile_isolate_from_owner", func(t *testing.T) {
		t.Parallel()
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    apiSrv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_owner",
			SessionID: "ses_1",
			Revision:  1,
		})
		var out, diag bytes.Buffer
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdgDir
			}
			return ""
		}
		if code := app.Run(t.Context(), []string{"--server", legacySrv.URL, "--token", "mc_pat_explicit", "--team", "tnt_explicit", "session", "list"}); code != clikit.ExitOK {
			t.Fatalf("explicit --token exit=%d stderr=%s", code, diag.String())
		}
		if code := app.Run(t.Context(), []string{"--profile", "default", "session", "list"}); code != clikit.ExitOK {
			t.Fatalf("explicit --profile exit=%d stderr=%s", code, diag.String())
		}
		c := owner.counts()
		if c.status != 0 || c.access != 0 {
			t.Fatalf("explicit --token/--profile must not call owner IPC: %+v", c)
		}
		reqs := legacyBackend.recorded()
		if len(reqs) < 2 || reqs[len(reqs)-2].Auth != "Bearer mc_pat_explicit" || reqs[len(reqs)-1].Auth != "Bearer mc_pat_legacy_default" {
			t.Fatalf("unexpected legacy requests: %+v", reqs)
		}
	})

	// Priority 3: native non-active states and stopped daemon (with state.json) NEVER fall back to legacy profile.
	for _, tc := range []struct {
		name      string
		mode      ownercontract.Mode
		statusErr error
		withState bool
		wantCode  int
	}{
		{name: "signed_out", mode: ownercontract.ModeSignedOut, wantCode: clikit.ExitConfig},
		{name: "expired", mode: ownercontract.ModeExpired, wantCode: clikit.ExitNoPerm},
		{name: "revoked", mode: ownercontract.ModeRevoked, wantCode: clikit.ExitNoPerm},
		{name: "daemon_stopped_with_state_record", statusErr: ownercontract.ErrDaemonUnavailable, withState: true, wantCode: clikit.ExitUnavailable},
	} {
		t.Run("priority3_no_legacy_fallback_"+tc.name, func(t *testing.T) {
			t.Parallel()
			freshLegacy := &unifiedBackend{}
			freshLegacySrv := newUnifiedTestServer(t, freshLegacy, nil)
			localXDG := t.TempDir()
			writeLegacyProfile(t, localXDG, "default", freshLegacySrv.URL, "mc_pat_must_not_use", "tnt_legacy")
			serviceDir := t.TempDir()
			if tc.withState {
				writeOwnerStateMarker(t, serviceDir)
			}
			owner := newFakeOwnerDaemon(ownercontract.StatusResponse{Mode: tc.mode, Revision: 2})
			owner.statusErr = tc.statusErr

			var out, diag bytes.Buffer
			app := memohcli.NewApp(
				memohcli.WithOwnerProvider(owner),
				memohcli.WithOwnerServiceDir(serviceDir),
			)
			app.Stdout, app.Stderr = &out, &diag
			app.Getenv = func(k string) string {
				if k == "XDG_CONFIG_HOME" {
					return localXDG
				}
				return ""
			}
			if code := app.Run(t.Context(), []string{"session", "list"}); code != tc.wantCode {
				t.Fatalf("code=%d want %d stderr=%s", code, tc.wantCode, diag.String())
			}
			if len(freshLegacy.recorded()) != 0 {
				t.Fatalf("native %s fell back to legacy profile: %+v", tc.name, freshLegacy.recorded())
			}
		})
	}

	// Priority 3: explicit --server mismatching canonical owner server NEVER borrows owner ticket.
	t.Run("priority3_server_mismatch_refuses_owner_ticket", func(t *testing.T) {
		t.Parallel()
		otherBackend := &unifiedBackend{}
		otherSrv := newUnifiedTestServer(t, otherBackend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    apiSrv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_owner",
			SessionID: "ses_1",
			Revision:  3,
		})
		var out, diag bytes.Buffer
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(string) string { return "" }

		if code := app.Run(t.Context(), []string{"--server", otherSrv.URL, "session", "list"}); code != clikit.ExitConfig {
			t.Fatalf("mismatched --server code=%d want %d stderr=%s", code, clikit.ExitConfig, diag.String())
		}
		if c := owner.counts(); c.access != 0 || len(otherBackend.recorded()) != 0 {
			t.Fatalf("mismatched --server requested ticket (%d) or hit server (%d)", c.access, len(otherBackend.recorded()))
		}
		// Equivalent canonical server (with trailing slash) is accepted.
		out.Reset()
		diag.Reset()
		if code := app.Run(t.Context(), []string{"--server", apiSrv.URL + "/", "session", "list"}); code != clikit.ExitOK {
			t.Fatalf("matching canonical --server failed: code=%d stderr=%s", code, diag.String())
		}
	})

	// Priority 3: --team override is sent to ownercontract.Access and server-confirmed tnt_... is authoritative.
	t.Run("priority3_team_override_uses_server_confirmed_id", func(t *testing.T) {
		t.Parallel()
		teamBackend := &unifiedBackend{}
		teamSrv := newUnifiedTestServer(t, teamBackend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    teamSrv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_default",
			SessionID: "ses_1",
			Revision:  4,
		})
		owner.accessFn = func(_ context.Context, req ownercontract.AccessRequest) (ownercontract.AccessResponse, error) {
			if req.TeamID == "tnt_forbidden" {
				return ownercontract.AccessResponse{}, ownercontract.ErrTeamForbidden
			}
			return ownercontract.AccessResponse{
				BaseURL:     teamSrv.URL,
				UserID:      "usr_owner",
				TeamID:      "tnt_confirmed_override",
				SessionID:   "ses_1",
				Revision:    4,
				LeaseID:     "lease_team",
				AccessToken: "tok_team_override",
				ExpiresAt:   time.Now().Add(time.Minute),
			}, nil
		}
		var out, diag bytes.Buffer
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(string) string { return "" }

		if code := app.Run(t.Context(), []string{"--team", "tnt_requested", "session", "list"}); code != clikit.ExitOK {
			t.Fatalf("--team override exit=%d stderr=%s", code, diag.String())
		}
		reqs := teamBackend.recorded()
		if len(reqs) != 1 || reqs[0].Tenant != "tnt_confirmed_override" || reqs[0].Auth != "Bearer tok_team_override" {
			t.Fatalf("unexpected request headers: %+v", reqs)
		}
		out.Reset()
		diag.Reset()
		if code := app.Run(t.Context(), []string{"--team", "tnt_forbidden", "session", "list"}); code != clikit.ExitNoPerm {
			t.Fatalf("forbidden --team exit=%d want %d stderr=%s", code, clikit.ExitNoPerm, diag.String())
		}
	})

	// Priority 4: unmigrated install (no state.json and daemon unavailable) keeps legacy profile behavior.
	t.Run("priority4_unmigrated_keeps_legacy_profile", func(t *testing.T) {
		t.Parallel()
		unmigBackend := &unifiedBackend{}
		unmigSrv := newUnifiedTestServer(t, unmigBackend, nil)
		localXDG := t.TempDir()
		writeLegacyProfile(t, localXDG, "default", unmigSrv.URL, "mc_pat_unmigrated", "tnt_unmig")
		emptyServiceDir := t.TempDir()

		var out, diag bytes.Buffer
		app := memohcli.NewApp(memohcli.WithOwnerServiceDir(emptyServiceDir))
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return localXDG
			}
			return ""
		}
		if code := app.Run(t.Context(), []string{"session", "list"}); code != clikit.ExitOK {
			t.Fatalf("unmigrated legacy exit=%d stderr=%s", code, diag.String())
		}
		reqs := unmigBackend.recorded()
		if len(reqs) != 1 || reqs[0].Auth != "Bearer mc_pat_unmigrated" || reqs[0].Tenant != "tnt_unmig" {
			t.Fatalf("unexpected unmigrated legacy request: %+v", reqs)
		}
	})
}

func TestHelpSessionAskShareSingleOwnerIPCAndRouteConnectorPlanes(t *testing.T) {
	t.Parallel()

	apiBackend := &unifiedBackend{}
	apiSrv := newUnifiedTestServer(t, apiBackend, nil)
	connBackend := &unifiedBackend{}
	connSrv := newUnifiedTestServer(t, connBackend, nil)

	owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
		Mode:              ownercontract.ModeActive,
		Server:            apiSrv.URL,
		Connector:         connSrv.URL,
		UserID:            "usr_owner",
		TeamID:            "tnt_alpha",
		SessionID:         "ses_shared",
		Revision:          7,
		ContextGeneration: 2,
		LinkBound:         true,
	})

	var out, diag bytes.Buffer
	app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
	app.Stdout, app.Stderr = &out, &diag
	app.Getenv = func(string) string { return "" }

	// 1. memoh --help, tool list, session list, ask list all share the same owner IPC session without second login.
	if code := app.Run(t.Context(), []string{"--help"}); code != clikit.ExitOK {
		t.Fatalf("--help exit=%d stderr=%s", code, diag.String())
	}
	if !strings.Contains(out.String(), "Remote Commands:") || !strings.Contains(out.String(), "memoh session list") {
		t.Fatalf("--help missing discovered commands:\n%s", out.String())
	}

	out.Reset()
	diag.Reset()
	if code := app.Run(t.Context(), []string{"tool", "list", "--json"}); code != clikit.ExitOK {
		t.Fatalf("tool list exit=%d stderr=%s", code, diag.String())
	}

	out.Reset()
	diag.Reset()
	if code := app.Run(t.Context(), []string{"session", "list"}); code != clikit.ExitOK {
		t.Fatalf("session list exit=%d stderr=%s", code, diag.String())
	}

	out.Reset()
	diag.Reset()
	convID := uuid.NewV7().String()
	if code := app.Run(t.Context(), []string{"ask", "list", "--agent", convID}); code != clikit.ExitOK {
		t.Fatalf("ask list exit=%d stderr=%s", code, diag.String())
	}

	// 2. Connector-plane commands (mcp list, script details) route to ConnectorBase with AudienceConnector ticket.
	out.Reset()
	diag.Reset()
	if code := app.Run(t.Context(), []string{"mcp", "list"}); code != clikit.ExitOK {
		t.Fatalf("mcp list exit=%d stderr=%s", code, diag.String())
	}
	out.Reset()
	diag.Reset()
	if code := app.Run(t.Context(), []string{"script", "details", "wks_1:exec_1"}); code != clikit.ExitOK {
		t.Fatalf("script details exit=%d stderr=%s", code, diag.String())
	}

	for _, req := range apiBackend.recorded() {
		if req.Auth != "Bearer tok_api_1" || req.Tenant != "tnt_alpha" {
			t.Fatalf("API plane received wrong ticket or tenant: %+v", req)
		}
	}
	connReqs := connBackend.recorded()
	if len(connReqs) != 2 {
		t.Fatalf("expected 2 connector requests (mcp list + script details), got %d: %+v", len(connReqs), connReqs)
	}
	for _, req := range connReqs {
		if req.Auth != "Bearer tok_conn_1" || req.Tenant != "tnt_alpha" {
			t.Fatalf("Connector plane received wrong ticket or tenant (API ticket leak?): %+v", req)
		}
	}
	if c := owner.counts(); c.login != 0 {
		t.Fatalf("shared owner session must not trigger login calls, got %d", c.login)
	}
}

func TestNativeLoginStatusLogoutAndTeamSwitchCommands(t *testing.T) {
	t.Parallel()

	apiBackend := &unifiedBackend{}
	apiSrv := newUnifiedTestServer(t, apiBackend, nil)
	expiresAt := time.Date(2027, 8, 15, 12, 0, 0, 0, time.UTC)

	t.Run("native_login_begin_poll_approved_and_cancel_on_ctx_cancel", func(t *testing.T) {
		t.Parallel()
		var pollCount atomic.Int32
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{Mode: ownercontract.ModeSignedOut, Revision: 1})
		owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
			switch req.Action {
			case ownercontract.LoginActionBegin:
				return ownercontract.LoginResponse{
					Status:                  "pending",
					TransactionID:           "tx_123",
					UserCode:                "ABCD-EFGH",
					VerificationURI:         "https://app.example.test/device",
					VerificationURIComplete: "https://app.example.test/device?code=ABCD-EFGH",
					IntervalSeconds:         1,
					ExpiresAt:               new(time.Now().Add(time.Minute)),
				}, nil
			case ownercontract.LoginActionPoll:
				switch pollCount.Add(1) {
				case 1:
					return ownercontract.LoginResponse{Status: "pending", TransactionID: req.TransactionID}, nil
				case 2:
					return ownercontract.LoginResponse{Status: "slow_down", TransactionID: req.TransactionID}, nil
				default:
					return ownercontract.LoginResponse{
						Status:        "approved",
						TransactionID: req.TransactionID,
						Context: &ownercontract.AuthContext{
							Server:            apiSrv.URL,
							UserID:            "usr_owner",
							TeamID:            "tnt_alpha",
							SessionID:         "ses_native_1",
							Revision:          2,
							ContextGeneration: 1,
						},
					}, nil
				}
			case ownercontract.LoginActionCancel:
				return ownercontract.LoginResponse{Status: "canceled", TransactionID: req.TransactionID}, nil
			default:
				return ownercontract.LoginResponse{}, ownercontract.ErrInvalidRequest
			}
		}

		xdgDir := t.TempDir()
		var openedURL string
		var out, diag bytes.Buffer
		app := memohcli.NewApp(
			memohcli.WithOwnerProvider(owner),
			memohcli.WithPollInterval(time.Millisecond),
			memohcli.WithBrowserOpener(func(_ context.Context, u string) error {
				openedURL = u
				return nil
			}),
		)
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdgDir
			}
			return ""
		}

		if code := app.Run(t.Context(), []string{"--server", apiSrv.URL, "config", "login", "--json"}); code != clikit.ExitOK {
			t.Fatalf("native login exit=%d stderr=%s", code, diag.String())
		}
		if openedURL != "https://app.example.test/device?code=ABCD-EFGH" || !strings.Contains(diag.String(), "ABCD-EFGH") {
			t.Fatalf("unexpected verification prompt: opened=%q stderr=%s", openedURL, diag.String())
		}
		var res map[string]any
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal login JSON: %v\n%s", err, out.String())
		}
		if res["auth_source"] != "owner_daemon" || res["session_id"] != "ses_native_1" || res["team_id"] != "tnt_alpha" {
			t.Fatalf("unexpected native login result: %v", res)
		}
		// Native login must never write legacy config.json.
		if _, statErr := os.Stat(filepath.Join(xdgDir, "memoh", "config.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("native login unexpectedly created legacy config.json: %v", statErr)
		}

		// Verify cancel is called when polling context is canceled.
		cancelOwner := newFakeOwnerDaemon(ownercontract.StatusResponse{Mode: ownercontract.ModeSignedOut})
		var canceledTx atomic.Value
		ctx, cancel := context.WithCancel(t.Context())
		cancelOwner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
			switch req.Action {
			case ownercontract.LoginActionBegin:
				return ownercontract.LoginResponse{
					Status:          "pending",
					TransactionID:   "tx_cancel_me",
					UserCode:        "WXYZ-1234",
					VerificationURI: "https://app.example.test/device",
					IntervalSeconds: 1,
					ExpiresAt:       new(time.Now().Add(time.Minute)),
				}, nil
			case ownercontract.LoginActionPoll:
				cancel()
				return ownercontract.LoginResponse{Status: "pending", TransactionID: req.TransactionID}, nil
			case ownercontract.LoginActionCancel:
				canceledTx.Store(req.TransactionID)
				return ownercontract.LoginResponse{Status: "canceled", TransactionID: req.TransactionID}, nil
			default:
				return ownercontract.LoginResponse{}, ownercontract.ErrInvalidRequest
			}
		}
		cancelApp := memohcli.NewApp(
			memohcli.WithOwnerProvider(cancelOwner),
			memohcli.WithPollInterval(time.Millisecond),
			memohcli.WithBrowserOpener(func(context.Context, string) error { return nil }),
		)
		cancelApp.Stdout, cancelApp.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
		cancelApp.Getenv = func(string) string { return "" }
		_ = cancelApp.Run(ctx, []string{"config", "login"})
		if got, _ := canceledTx.Load().(string); got != "tx_cancel_me" {
			t.Fatalf("expected Login(cancel) for tx_cancel_me, got %q", got)
		}
	})

	t.Run("config_status_whoami_team_switch_and_logout_confirmed_vs_unconfirmed", func(t *testing.T) {
		t.Parallel()
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:              ownercontract.ModeActive,
			Server:            apiSrv.URL,
			Connector:         apiSrv.URL,
			UserID:            "usr_owner",
			TeamID:            "tnt_alpha",
			SessionID:         "ses_live_9",
			Revision:          10,
			ContextGeneration: 3,
			ExpiresAt:         &expiresAt,
			LinkBound:         true,
		})
		var out, diag bytes.Buffer
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(string) string { return "" }

		// 1. config status shows full native metadata distinct from legacy profiles.
		if code := app.Run(t.Context(), []string{"config", "status", "--json"}); code != clikit.ExitOK {
			t.Fatalf("config status exit=%d stderr=%s", code, diag.String())
		}
		var st map[string]any
		if err := json.Unmarshal(out.Bytes(), &st); err != nil {
			t.Fatalf("unmarshal status JSON: %v\n%s", err, out.String())
		}
		if st["auth_source"] != "owner_daemon" ||
			st["mode"] != "active" ||
			st["authenticated"] != true ||
			st["server"] != apiSrv.URL ||
			st["user_id"] != "usr_owner" ||
			st["team_id"] != "tnt_alpha" ||
			st["session_id"] != "ses_live_9" ||
			st["revision"] != float64(10) ||
			st["link_bound"] != true ||
			st["expires_at"] != "2027-08-15T12:00:00Z" {
			t.Fatalf("unexpected native config status: %v", st)
		}

		// 2. config whoami uses short-lived API ticket.
		out.Reset()
		diag.Reset()
		if code := app.Run(t.Context(), []string{"config", "whoami", "--json"}); code != clikit.ExitOK {
			t.Fatalf("config whoami exit=%d stderr=%s", code, diag.String())
		}
		if !strings.Contains(out.String(), `"owner"`) {
			t.Fatalf("config whoami missing user handle: %s", out.String())
		}

		// 3. team switch calls ownercontract.Team with expected_revision=10.
		out.Reset()
		diag.Reset()
		if code := app.Run(t.Context(), []string{"team", "switch", "beta", "--json"}); code != clikit.ExitOK {
			t.Fatalf("team switch exit=%d stderr=%s", code, diag.String())
		}
		owner.mu.Lock()
		teamCalls := slices.Clone(owner.teamCalls)
		owner.mu.Unlock()
		if len(teamCalls) != 1 || teamCalls[0].TargetTeamID != "tnt_beta" || teamCalls[0].ExpectedRevision != 10 {
			t.Fatalf("unexpected ownercontract.Team calls: %+v", teamCalls)
		}

		// 4. config logout confirmed.
		out.Reset()
		diag.Reset()
		if code := app.Run(t.Context(), []string{"config", "logout", "--json"}); code != clikit.ExitOK {
			t.Fatalf("config logout confirmed exit=%d stderr=%s", code, diag.String())
		}
		var confirmedOut map[string]any
		if err := json.Unmarshal(out.Bytes(), &confirmedOut); err != nil {
			t.Fatalf("unmarshal confirmed logout: %v\n%s", err, out.String())
		}
		if confirmedOut["remote_revocation"] != "confirmed" || confirmedOut["local_cleared"] != true || confirmedOut["session_id"] != "ses_live_9" {
			t.Fatalf("unexpected confirmed logout output: %v", confirmedOut)
		}
		if _, hasWarn := confirmedOut["warning"]; hasWarn {
			t.Fatalf("confirmed logout must not emit unconfirmed warning: %v", confirmedOut)
		}

		// 5. config logout unconfirmed clearly warns with non-secret session_id and never claims confirmed.
		owner.logoutFn = func(_ context.Context, req ownercontract.LogoutRequest) (ownercontract.LogoutResponse, error) {
			if req.ExpectedRevision != 10 {
				t.Errorf("logout expected_revision=%d, want 10", req.ExpectedRevision)
			}
			return ownercontract.LogoutResponse{
				LocalCleared:     true,
				RemoteRevocation: ownercontract.RemoteRevocationUnconfirmed,
				LinkClosed:       true,
				SessionID:        "ses_live_9",
			}, nil
		}
		out.Reset()
		diag.Reset()
		if code := app.Run(t.Context(), []string{"config", "logout", "--json"}); code != clikit.ExitOK {
			t.Fatalf("config logout unconfirmed exit=%d stderr=%s", code, diag.String())
		}
		var unconfirmedOut map[string]any
		if err := json.Unmarshal(out.Bytes(), &unconfirmedOut); err != nil {
			t.Fatalf("unmarshal unconfirmed logout: %v\n%s", err, out.String())
		}
		warnStr, _ := unconfirmedOut["warning"].(string)
		if unconfirmedOut["remote_revocation"] != "unconfirmed" ||
			!strings.Contains(warnStr, "unconfirmed") ||
			!strings.Contains(warnStr, "ses_live_9") {
			t.Fatalf("unconfirmed logout must report unconfirmed with session_id warning: %v", unconfirmedOut)
		}
	})

	t.Run("explicit_pat_flag_preserves_legacy_device_login_without_touching_owner_provider", func(t *testing.T) {
		t.Parallel()
		legacySvc := &fakeCustomerServer{}
		legacySrv := newTestServer(t, legacySvc)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{Mode: ownercontract.ModeSignedOut})
		xdgDir := t.TempDir()

		var out, diag bytes.Buffer
		app := memohcli.NewApp(
			memohcli.WithOwnerProvider(owner),
			memohcli.WithPollInterval(time.Millisecond),
			memohcli.WithBrowserOpener(func(context.Context, string) error { return nil }),
		)
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdgDir
			}
			return ""
		}
		if code := app.Run(t.Context(), []string{"--server", legacySrv.URL, "config", "login", "--pat", "--json"}); code != clikit.ExitOK {
			t.Fatalf("config login --pat exit=%d stderr=%s", code, diag.String())
		}
		if c := owner.counts(); c.status+c.access+c.login != 0 {
			t.Fatalf("--pat must not call owner IPC: %+v", c)
		}
		if !strings.Contains(out.String(), `"token_id": "pat_1"`) {
			t.Fatalf("expected legacy PAT login result, got: %s", out.String())
		}
	})
}

func TestNativeDiscoveryDiagnosticsAndSameOriginConnector(t *testing.T) {
	t.Parallel()

	t.Run("same_origin_connector_uses_api_base_with_connector_audience", func(t *testing.T) {
		t.Parallel()
		combined := &unifiedBackend{}
		srv := newUnifiedTestServer(t, combined, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    srv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_alpha",
			SessionID: "ses_1",
			Revision:  1,
		})
		var out, diag bytes.Buffer
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(string) string { return "" }

		if code := app.Run(t.Context(), []string{"mcp", "list"}); code != clikit.ExitOK {
			t.Fatalf("mcp list exit=%d stderr=%s", code, diag.String())
		}
		reqs := combined.recorded()
		if len(reqs) != 1 || reqs[0].Auth != "Bearer tok_conn_1" {
			t.Fatalf("same-origin connector must still use AudienceConnector ticket: %+v", reqs)
		}
	})

	t.Run("discovery_reports_native_offline_unauthenticated_and_permission_denied", func(t *testing.T) {
		t.Parallel()
		serviceDir := t.TempDir()
		writeOwnerStateMarker(t, serviceDir)

		cases := []struct {
			name       string
			owner      *fakeOwnerDaemon
			wantBanner string
		}{
			{
				name: "daemon_stopped_offline",
				owner: func() *fakeOwnerDaemon {
					d := newFakeOwnerDaemon(ownercontract.StatusResponse{})
					d.statusErr = ownercontract.ErrDaemonUnavailable
					return d
				}(),
				wantBanner: "Remote Commands (offline):",
			},
			{
				name:       "signed_out_unauthenticated",
				owner:      newFakeOwnerDaemon(ownercontract.StatusResponse{Mode: ownercontract.ModeSignedOut, Revision: 2}),
				wantBanner: "Remote Commands (unauthenticated):",
			},
			{
				name: "team_forbidden_permission_denied",
				owner: func() *fakeOwnerDaemon {
					d := newFakeOwnerDaemon(ownercontract.StatusResponse{
						Mode:      ownercontract.ModeActive,
						Server:    "http://127.0.0.1:18080",
						UserID:    "usr_owner",
						TeamID:    "tnt_alpha",
						SessionID: "ses_1",
						Revision:  3,
					})
					d.accessFn = func(context.Context, ownercontract.AccessRequest) (ownercontract.AccessResponse, error) {
						return ownercontract.AccessResponse{}, ownercontract.ErrTeamForbidden
					}
					return d
				}(),
				wantBanner: "Remote Commands (permission denied):",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var out, diag bytes.Buffer
				app := memohcli.NewApp(
					memohcli.WithOwnerProvider(tc.owner),
					memohcli.WithOwnerServiceDir(serviceDir),
				)
				app.Stdout, app.Stderr = &out, &diag
				app.Getenv = func(string) string { return "" }
				if code := app.Run(t.Context(), []string{"--help"}); code != clikit.ExitOK {
					t.Fatalf("--help exit=%d stderr=%s", code, diag.String())
				}
				if !strings.Contains(out.String(), tc.wantBanner) {
					t.Fatalf("--help missing banner %q:\n%s", tc.wantBanner, out.String())
				}
			})
		}
	})
}

func TestEndToEndUnauthorizedRetryPolicyAndNoWriteReplay(t *testing.T) {
	t.Parallel()

	t.Run("read_only_401_refreshes_once_with_rejected_lease_id", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		backend := &unifiedBackend{}
		srv := newUnifiedTestServer(t, backend, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"ticket expired"}`))
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    srv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_alpha",
			SessionID: "ses_1",
			Revision:  5,
		})
		var seq atomic.Int32
		owner.accessFn = func(context.Context, ownercontract.AccessRequest) (ownercontract.AccessResponse, error) {
			n := seq.Add(1)
			if n == 1 {
				return ownercontract.AccessResponse{
					BaseURL:     srv.URL,
					TeamID:      "tnt_alpha",
					LeaseID:     "lease_stale",
					AccessToken: "tok_stale",
					ExpiresAt:   time.Now().Add(time.Minute),
				}, nil
			}
			return ownercontract.AccessResponse{
				BaseURL:     srv.URL,
				TeamID:      "tnt_alpha",
				LeaseID:     "lease_fresh",
				AccessToken: "tok_fresh",
				ExpiresAt:   time.Now().Add(time.Minute),
			}, nil
		}
		var out, diag bytes.Buffer
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(string) string { return "" }

		if code := app.Run(t.Context(), []string{"session", "list"}); code != clikit.ExitOK {
			t.Fatalf("read-only 401 refresh exit=%d stderr=%s", code, diag.String())
		}
		if hits.Load() != 2 {
			t.Fatalf("expected 2 HTTP attempts (initial 401 + single retry), got %d", hits.Load())
		}
		owner.mu.Lock()
		calls := slices.Clone(owner.accessCalls)
		owner.mu.Unlock()
		if len(calls) != 2 || calls[0].RejectedLeaseID != "" || calls[1].RejectedLeaseID != "lease_stale" {
			t.Fatalf("expected second Access call with rejected_lease_id=lease_stale, got %+v", calls)
		}
	})

	t.Run("write_401_and_read_403_never_retry_or_refresh", func(t *testing.T) {
		t.Parallel()
		convID := uuid.NewV7().String()
		for _, tc := range []struct {
			name       string
			statusCode int
			errCode    string
			args       []string
		}{
			{
				name:       "write_401_delete_conversation",
				statusCode: http.StatusUnauthorized,
				errCode:    "unauthenticated",
				args:       []string{"session", "delete", "--agent", convID},
			},
			{
				name:       "write_401_connector_send_input",
				statusCode: http.StatusUnauthorized,
				errCode:    "unauthenticated",
				args:       []string{"script", "write", "wks_1:exec_1", "hello"},
			},
			{
				name:       "read_403_permission_denied",
				statusCode: http.StatusForbidden,
				errCode:    "permission_denied",
				args:       []string{"session", "list"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var hits atomic.Int32
				backend := &unifiedBackend{}
				srv := newUnifiedTestServer(t, backend, func(http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						hits.Add(1)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tc.statusCode)
						_, _ = w.Write([]byte(`{"code":"` + tc.errCode + `","message":"rejected"}`))
					})
				})
				owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
					Mode:      ownercontract.ModeActive,
					Server:    srv.URL,
					Connector: srv.URL,
					UserID:    "usr_owner",
					TeamID:    "tnt_alpha",
					SessionID: "ses_1",
					Revision:  5,
				})
				var out, diag bytes.Buffer
				app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
				app.Stdout, app.Stderr = &out, &diag
				app.Getenv = func(string) string { return "" }

				if code := app.Run(t.Context(), tc.args); code != clikit.ExitNoPerm {
					t.Fatalf("code=%d want %d stderr=%s", code, clikit.ExitNoPerm, diag.String())
				}
				if hits.Load() != 1 {
					t.Fatalf("%s must not retry: hits=%d", tc.name, hits.Load())
				}
				if c := owner.counts(); c.access != 1 {
					t.Fatalf("%s must not refresh token on rejection: accessCalls=%d", tc.name, c.access)
				}
			})
		}
	})
}

func TestAskAnswerAbortsOnPreWriteRevisionDrift(t *testing.T) {
	t.Parallel()

	var owner *fakeOwnerDaemon
	backend := &unifiedBackend{
		onGetConvState: func() {
			// Simulate a concurrent team switch or account change between the read and the write.
			owner.setStatus(ownercontract.StatusResponse{
				Mode:      ownercontract.ModeActive,
				Server:    owner.status.Server,
				UserID:    "usr_owner",
				TeamID:    "tnt_other",
				SessionID: "ses_1",
				Revision:  9,
			})
		},
	}
	srv := newUnifiedTestServer(t, backend, nil)
	owner = newFakeOwnerDaemon(ownercontract.StatusResponse{
		Mode:      ownercontract.ModeActive,
		Server:    srv.URL,
		UserID:    "usr_owner",
		TeamID:    "tnt_alpha",
		SessionID: "ses_1",
		Revision:  8,
	})

	var out, diag bytes.Buffer
	app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
	app.Stdout, app.Stderr = &out, &diag
	app.Getenv = func(string) string { return "" }

	convID := uuid.NewV7().String()
	code := app.Run(t.Context(), []string{
		"ask", "answer", "7",
		"--agent", convID,
		"--answers", `{"q1":{"answers":["Yes"]}}`,
	})
	if code != clikit.ExitDataErr {
		t.Fatalf("ask answer revision drift exit=%d want %d stderr=%s", code, clikit.ExitDataErr, diag.String())
	}
	if backend.submitCalls.Load() != 0 {
		t.Fatalf("ask answer submitted write after revision drift: submitCalls=%d", backend.submitCalls.Load())
	}
}

func TestLongStreamCancelsImmediatelyOnLogoutOrRevisionAdvance(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		nextStatus ownercontract.StatusResponse
		wantCode   int
	}{
		{
			name:       "logout_cancels_stream",
			nextStatus: ownercontract.StatusResponse{Mode: ownercontract.ModeSignedOut, Revision: 12},
			wantCode:   clikit.ExitConfig,
		},
		{
			name: "revision_switch_cancels_stream",
			nextStatus: ownercontract.StatusResponse{
				Mode:      ownercontract.ModeActive,
				UserID:    "usr_other",
				TeamID:    "tnt_beta",
				SessionID: "ses_2",
				Revision:  12,
			},
			wantCode: clikit.ExitDataErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			streamStarted := make(chan struct{})
			var once sync.Once
			backend := &unifiedBackend{
				onAwaitEvent: func(ctx context.Context) (*agentsessionv1.AwaitEventResponse, error) {
					once.Do(func() { close(streamStarted) })
					<-ctx.Done()
					return nil, ctx.Err()
				},
				onReadOutput: func(ctx context.Context) (*workspacev1.ReadOutputResponse, error) {
					once.Do(func() { close(streamStarted) })
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}
			srv := newUnifiedTestServer(t, backend, nil)
			owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
				Mode:      ownercontract.ModeActive,
				Server:    srv.URL,
				Connector: srv.URL,
				UserID:    "usr_owner",
				TeamID:    "tnt_alpha",
				SessionID: "ses_1",
				Revision:  11,
			})

			var out, diag bytes.Buffer
			app := memohcli.NewApp(
				memohcli.WithOwnerProvider(owner),
				memohcli.WithStatusWatchTimeout(5*time.Second),
			)
			app.Stdout, app.Stderr = &out, &diag
			app.Getenv = func(string) string { return "" }

			done := make(chan int, 1)
			go func() {
				done <- app.Run(t.Context(), []string{"script", "read", "--follow", "wks_1:exec_1"})
			}()

			select {
			case <-streamStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for stream read to start")
			}
			select {
			case <-owner.watchStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for background Status(wait_after_revision) watcher")
			}

			next := tc.nextStatus
			next.Server = srv.URL
			owner.setStatus(next)

			select {
			case code := <-done:
				if code != tc.wantCode {
					t.Fatalf("stream exit=%d want %d stderr=%s", code, tc.wantCode, diag.String())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("stream did not cancel promptly after auth revision change")
			}
		})
	}

	t.Run("event_await_cancels_immediately_on_revocation", func(t *testing.T) {
		t.Parallel()
		awaitStarted := make(chan struct{})
		var once sync.Once
		backend := &unifiedBackend{
			onAwaitEvent: func(ctx context.Context) (*agentsessionv1.AwaitEventResponse, error) {
				once.Do(func() { close(awaitStarted) })
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    srv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_alpha",
			SessionID: "ses_1",
			Revision:  15,
		})
		var out, diag bytes.Buffer
		app := memohcli.NewApp(
			memohcli.WithOwnerProvider(owner),
			memohcli.WithStatusWatchTimeout(5*time.Second),
		)
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(string) string { return "" }

		done := make(chan int, 1)
		go func() {
			done <- app.Run(t.Context(), []string{"event", "await", "--timeout", "30"})
		}()

		select {
		case <-awaitStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for event await to start")
		}
		select {
		case <-owner.watchStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for event await revision watcher")
		}
		owner.setStatus(ownercontract.StatusResponse{Mode: ownercontract.ModeRevoked, Revision: 16})
		select {
		case code := <-done:
			if code != clikit.ExitNoPerm {
				t.Fatalf("event await revocation exit=%d want %d stderr=%s", code, clikit.ExitNoPerm, diag.String())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("event await did not cancel promptly after revocation")
		}
	})
}

func TestWorkspaceBindSessionAndLoginBindingFlows(t *testing.T) {
	t.Run("managed_env_and_non_interactive_and_cancel_refusals", func(t *testing.T) {
		backend := &unifiedBackend{}
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    srv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_alpha",
			SessionID: "ses_bind_1",
			Revision:  4,
			LocalWorkspace: &ownercontract.LocalWorkspaceInfo{
				WorkspaceID:   "wks_local_1",
				APIBase:       srv.URL,
				ConnectorBase: srv.URL,
			},
		})

		// Managed env markers are rejected before touching owner IPC or backend.
		for _, marker := range []string{"MEMOHD_TOOL_SOCKET", "MEMOHD_EXECUTION_ID", "MEMOH_NO_PROFILE"} {
			app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
			app.Stdout, app.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
			app.Getenv = func(k string) string {
				if k == marker {
					return "1"
				}
				return ""
			}
			if code := app.Run(t.Context(), []string{"workspace", "bind-session", "--yes"}); code != clikit.ExitConfig {
				t.Fatalf("managed marker %s exit=%d want %d", marker, code, clikit.ExitConfig)
			}
		}

		// Non-interactive without --yes fails fast with zero RPCs.
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Stdin = strings.NewReader("y\n")
		app.Getenv = func(string) string { return "" }
		if code := app.Run(t.Context(), []string{"workspace", "bind-session"}); code != clikit.ExitUsage {
			t.Fatalf("non-interactive bind-session without --yes exit=%d want %d stderr=%s", code, clikit.ExitUsage, diag.String())
		}
		if !strings.Contains(diag.String(), "--yes") {
			t.Fatalf("expected --yes hint in stderr: %s", diag.String())
		}

		// Interactive decline on n, empty Enter, and EOF cancels with zero RPCs.
		for _, input := range []string{"n\n", "\n", ""} {
			out.Reset()
			diag.Reset()
			app.Stdin = strings.NewReader(input)
			if code := app.Run(t.Context(), []string{"--no-input=false", "environment", "bind-session"}); code == clikit.ExitOK {
				t.Fatalf("expected interactive decline for %q to cancel", input)
			}
			if !strings.Contains(diag.String(), "wks_local_1") || !strings.Contains(diag.String(), "disconnect") {
				t.Fatalf("expected summary & disconnect warning in stderr: %s", diag.String())
			}
		}
		if backend.getCredCalls.Load() != 0 || backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("unexpected RPCs after refusals: getCred=%d bind=%d ipc=%d", backend.getCredCalls.Load(), backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("origin_mismatch_and_revision_drift_and_not_found_cas", func(t *testing.T) {
		var gotBindReq *workspacev1.BindWorkspaceNativeSessionRequest
		backend := &unifiedBackend{
			onGetCred: func(_ context.Context, _ *workspacev1.GetWorkspaceCredentialRequest) (*workspacev1.GetWorkspaceCredentialResponse, error) {
				return nil, connect.NewError(connect.CodeNotFound, "no active credential")
			},
			onBindSession: func(_ context.Context, req *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
				gotBindReq = req
				return &workspacev1.BindWorkspaceNativeSessionResponse{
					CredentialId: "wcr_fresh_1",
					WorkspaceId:  req.GetWorkspaceId(),
					Bound:        true,
				}, nil
			},
		}
		srv := newUnifiedTestServer(t, backend, nil)

		// Origin mismatch is rejected before any RPC.
		mismatchOwner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    srv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_alpha",
			SessionID: "ses_1",
			Revision:  2,
			LocalWorkspace: &ownercontract.LocalWorkspaceInfo{
				WorkspaceID:   "wks_local_1",
				APIBase:       "https://other.example.com",
				ConnectorBase: "https://other.example.com",
			},
		})
		appMismatch := memohcli.NewApp(memohcli.WithOwnerProvider(mismatchOwner))
		appMismatch.Stdout, appMismatch.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
		appMismatch.Getenv = func(string) string { return "" }
		if code := appMismatch.Run(t.Context(), []string{"workspace", "bind-session", "--yes"}); code != clikit.ExitConfig {
			t.Fatalf("origin mismatch exit=%d want %d", code, clikit.ExitConfig)
		}
		if backend.getCredCalls.Load() != 0 || backend.bindCalls.Load() != 0 {
			t.Fatalf("origin mismatch must not call backend")
		}

		// Revision drift after GetWorkspaceCredential aborts before BindWorkspaceNativeSession!
		driftOwner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    srv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_alpha",
			SessionID: "ses_1",
			Revision:  5,
			LocalWorkspace: &ownercontract.LocalWorkspaceInfo{
				WorkspaceID:   "wks_local_1",
				APIBase:       srv.URL,
				ConnectorBase: srv.URL,
			},
		})
		backend.onGetCred = func(_ context.Context, _ *workspacev1.GetWorkspaceCredentialRequest) (*workspacev1.GetWorkspaceCredentialResponse, error) {
			driftOwner.setStatus(ownercontract.StatusResponse{
				Mode:      ownercontract.ModeActive,
				Server:    srv.URL,
				UserID:    "usr_owner",
				TeamID:    "tnt_beta",
				SessionID: "ses_1",
				Revision:  6,
			})
			return &workspacev1.GetWorkspaceCredentialResponse{
				Credential: &workspacev1.WorkspaceCredential{Id: "wcr_old", WorkspaceId: "wks_local_1"},
			}, nil
		}
		appDrift := memohcli.NewApp(memohcli.WithOwnerProvider(driftOwner))
		appDrift.Stdout, appDrift.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
		appDrift.Getenv = func(string) string { return "" }
		if code := appDrift.Run(t.Context(), []string{"workspace", "bind-session", "--yes"}); code != clikit.ExitDataErr {
			t.Fatalf("revision drift exit=%d want %d", code, clikit.ExitDataErr)
		}
		if backend.bindCalls.Load() != 0 || driftOwner.counts().bindLink != 0 {
			t.Fatalf("revision drift must abort before write: bind=%d ipc=%d", backend.bindCalls.Load(), driftOwner.counts().bindLink)
		}

		// Happy path with CodeNotFound -> expected_credential_id="" + idempotent repeat call.
		backend.onGetCred = func(_ context.Context, _ *workspacev1.GetWorkspaceCredentialRequest) (*workspacev1.GetWorkspaceCredentialResponse, error) {
			return nil, connect.NewError(connect.CodeNotFound, "no active credential")
		}
		okOwner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:      ownercontract.ModeActive,
			Server:    srv.URL,
			UserID:    "usr_owner",
			TeamID:    "tnt_alpha",
			SessionID: "ses_ok_1",
			Revision:  7,
			LocalWorkspace: &ownercontract.LocalWorkspaceInfo{
				WorkspaceID:   "wks_local_1",
				APIBase:       srv.URL,
				ConnectorBase: srv.URL,
			},
		})
		appOK := memohcli.NewApp(memohcli.WithOwnerProvider(okOwner))
		var out, diag bytes.Buffer
		appOK.Stdout, appOK.Stderr = &out, &diag
		appOK.Getenv = func(string) string { return "" }
		if code := appOK.Run(t.Context(), []string{"environment", "bind-session", "--yes", "--json"}); code != clikit.ExitOK {
			t.Fatalf("bind-session --yes --json exit=%d stderr=%s", code, diag.String())
		}
		if gotBindReq == nil || gotBindReq.GetExpectedCredentialId() != "" || gotBindReq.GetNativeSessionId() != "ses_ok_1" {
			t.Fatalf("unexpected BindWorkspaceNativeSessionRequest: %+v", gotBindReq)
		}
		var decoded map[string]any
		if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
			t.Fatalf("unmarshal bind-session json: %v (%s)", err, out.String())
		}
		if decoded["workspace_id"] != "wks_local_1" || decoded["credential_id"] != "wcr_fresh_1" || decoded["session_id"] != "ses_ok_1" || decoded["bound"] != true {
			t.Fatalf("unexpected bind-session JSON: %v", decoded)
		}

		// Second call is idempotent with zero additional write RPCs.
		out.Reset()
		diag.Reset()
		prevBinds := backend.bindCalls.Load()
		if code := appOK.Run(t.Context(), []string{"workspace", "bind-session", "--json"}); code != clikit.ExitOK {
			t.Fatalf("idempotent bind-session exit=%d stderr=%s", code, diag.String())
		}
		if backend.bindCalls.Load() != prevBinds {
			t.Fatal("idempotent bind-session should not issue write RPC")
		}
	})

	t.Run("config_login_optional_bind_flag_and_interactive_prompt", func(t *testing.T) {
		backend := &unifiedBackend{}
		srv := newUnifiedTestServer(t, backend, nil)

		newLoginOwner := func() *fakeOwnerDaemon {
			owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
				Mode: ownercontract.ModeSignedOut,
				LocalWorkspace: &ownercontract.LocalWorkspaceInfo{
					WorkspaceID:   "wks_login_1",
					APIBase:       srv.URL,
					ConnectorBase: srv.URL,
				},
			})
			owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
				if req.Action == ownercontract.LoginActionBegin {
					return ownercontract.LoginResponse{
						Status:          "pending",
						TransactionID:   "tx_1",
						UserCode:        "ABCD-1234",
						VerificationURI: srv.URL + "/device",
						IntervalSeconds: 1,
					}, nil
				}
				owner.setStatus(ownercontract.StatusResponse{
					Mode:      ownercontract.ModeActive,
					Server:    srv.URL,
					UserID:    "usr_owner",
					TeamID:    "tnt_alpha",
					SessionID: "ses_login_1",
					Revision:  1,
					LocalWorkspace: &ownercontract.LocalWorkspaceInfo{
						WorkspaceID:   "wks_login_1",
						APIBase:       srv.URL,
						ConnectorBase: srv.URL,
					},
				})
				return ownercontract.LoginResponse{
					Status:        "approved",
					TransactionID: "tx_1",
					Context: &ownercontract.AuthContext{
						Server:    srv.URL,
						UserID:    "usr_owner",
						TeamID:    "tnt_alpha",
						SessionID: "ses_login_1",
						Revision:  1,
					},
				}, nil
			}
			return owner
		}

		// 1. Non-interactive config login without --bind-workspace does NOT bind.
		owner1 := newLoginOwner()
		var out1, diag1 bytes.Buffer
		app1 := memohcli.NewApp(
			memohcli.WithOwnerProvider(owner1),
			memohcli.WithPollInterval(time.Millisecond),
			memohcli.WithBrowserOpener(func(context.Context, string) error { return nil }),
		)
		app1.Stdout, app1.Stderr = &out1, &diag1
		app1.Getenv = func(string) string { return "" }
		if code := app1.Run(t.Context(), []string{"config", "login", "--no-browser"}); code != clikit.ExitOK {
			t.Fatalf("config login exit=%d stderr=%s", code, diag1.String())
		}
		if owner1.counts().bindLink != 0 || backend.bindCalls.Load() != 0 {
			t.Fatalf("non-interactive login without --bind-workspace must not bind")
		}
		if !strings.Contains(diag1.String(), "memoh workspace bind-session --yes") {
			t.Fatalf("expected bind-session --yes hint in stderr: %s", diag1.String())
		}

		// 2. Interactive config login answering 'n' keeps legacy untouched and prints hint.
		owner2 := newLoginOwner()
		var out2, diag2 bytes.Buffer
		app2 := memohcli.NewApp(
			memohcli.WithOwnerProvider(owner2),
			memohcli.WithPollInterval(time.Millisecond),
			memohcli.WithBrowserOpener(func(context.Context, string) error { return nil }),
		)
		app2.Stdin = strings.NewReader("n\n")
		app2.Stdout, app2.Stderr = &out2, &diag2
		app2.Getenv = func(string) string { return "" }
		if code := app2.Run(t.Context(), []string{"--no-input=false", "config", "login", "--no-browser"}); code != clikit.ExitOK {
			t.Fatalf("interactive login decline exit=%d stderr=%s", code, diag2.String())
		}
		if owner2.counts().bindLink != 0 || backend.bindCalls.Load() != 0 {
			t.Fatalf("declined interactive login must not bind")
		}
		if !strings.Contains(diag2.String(), "Run 'memoh workspace bind-session' to bind this workspace later.") {
			t.Fatalf("expected decline hint in stderr: %s", diag2.String())
		}

		// 3. Explicit --bind-workspace binds immediately and returns bound metadata.
		owner3 := newLoginOwner()
		var out3, diag3 bytes.Buffer
		app3 := memohcli.NewApp(
			memohcli.WithOwnerProvider(owner3),
			memohcli.WithPollInterval(time.Millisecond),
			memohcli.WithBrowserOpener(func(context.Context, string) error { return nil }),
		)
		app3.Stdout, app3.Stderr = &out3, &diag3
		app3.Getenv = func(string) string { return "" }
		if code := app3.Run(t.Context(), []string{"config", "login", "--no-browser", "--bind-workspace", "--json"}); code != clikit.ExitOK {
			t.Fatalf("config login --bind-workspace exit=%d stderr=%s", code, diag3.String())
		}
		if owner3.counts().bindLink != 1 || backend.bindCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 bind call, got ipc=%d backend=%d", owner3.counts().bindLink, backend.bindCalls.Load())
		}
		var decoded map[string]any
		if err := json.Unmarshal(out3.Bytes(), &decoded); err != nil {
			t.Fatalf("unmarshal login json: %v", err)
		}
		if decoded["link_bound"] != true || decoded["workspace_id"] != "wks_login_1" || decoded["credential_id"] != "wcr_native_bound_1" {
			t.Fatalf("unexpected login --bind-workspace JSON: %v", decoded)
		}
	})
}
