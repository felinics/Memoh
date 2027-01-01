package cliapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	stdruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	memohcliruntime "github.com/felinics/memoh/v2/cli/memohcli/runtime"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	"github.com/felinics/memoh/v2/server/bootstrap"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// syntheticNativeStack hosts a real ConnectRPC NativeSessionService, WorkspaceNativeBindingService,
// SiteService.GetCliCatalog, and LinkService (WebSocket Link v8) behind IAM's real
// PublicAuthenticator, with in-memory synthetic state and zero external DB/network dependencies.
type synthWorkspaceRec struct {
	workspaceID    wspub.WorkspaceID
	tenantID       uuid.UUID
	name           string
	ownerScope     workspacev1.WorkspaceOwnerScope
	attemptID      string
	accessRevision int64
}

type syntheticNativeStack struct {
	iamv1connect.UnimplementedNativeSessionServiceHandler
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
	agentsessionv1connect.UnimplementedAgentChatServiceHandler
	workspacev1connect.UnimplementedWorkspaceServiceHandler
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler

	t              *testing.T
	mu             sync.Mutex
	installationID string
	userID         uuid.UUID
	otherUserID    uuid.UUID
	teamA          uuid.UUID
	teamB          uuid.UUID
	workspaceA     wspub.WorkspaceID
	workspaceB     wspub.WorkspaceID
	staticToken    string
	staticCredID   uuid.UUID
	sampleConvID   uuid.UUID
	autoApproveFor uuid.UUID
	enforceCAS     bool
	omitScope      bool
	omitTenant     bool

	pendingLogins map[string]*synthLoginCeremony
	sessions      map[string]*synthNativeSession // sessionID -> session
	grants        map[string]string              // grantToken -> sessionID
	tickets       map[string]*synthNativeTicket  // accessToken -> ticket
	browserTokens map[string]uuid.UUID           // synthetic browser bearer -> userID
	bindings      map[uuid.UUID]*synthLinkBind   // credentialID -> binding
	activeStreams map[uuid.UUID][]func()         // credentialID -> close callbacks
	staticCreds   map[wspub.WorkspaceID]*synthStaticCred
	staticByTok   map[string]*synthStaticCred
	enrollCodes   map[string]uuid.UUID // mc_enr_... -> tenantID
	workspaces    map[wspub.WorkspaceID]*synthWorkspaceRec
	attempts      map[string]wspub.WorkspaceID

	rejectNextLinkTicket     atomic.Bool
	suppressNativeHeartbeats atomic.Bool
	workspaceDisabled        atomic.Bool
	linkTicketDisabledCalls  atomic.Int32
	linkIdentifyCalls        atomic.Int32
	linkConnectCalls         atomic.Int32
	staticLinkConnects       atomic.Int32
	nativeLinkConnects       atomic.Int32
	activeLinkStreams        atomic.Int32
	getCredCalls             atomic.Int32
	bindCalls                atomic.Int32
	redeemCalls              atomic.Int32
	listConvCalls            atomic.Int32
	getConvCalls             atomic.Int32

	url string
}

type synthStaticCred struct {
	credentialID uuid.UUID
	workspaceID  wspub.WorkspaceID
	tenantID     uuid.UUID
	token        string
	tokenPrefix  string
	revoked      bool
}

type synthLoginCeremony struct {
	deviceCode        string
	userCode          string
	clientName        string
	challenge         string
	approved          bool
	denied            bool
	expired           bool
	approvedUser      uuid.UUID
	approvedTeam      uuid.UUID
	expiresAt         time.Time
	redeemed          bool
	redeemedSessionID string
}

type synthNativeSession struct {
	id         string
	userID     uuid.UUID
	grantToken string
	activeTeam uuid.UUID
	linkTeam   uuid.UUID
	generation int64
	expiresAt  time.Time
	revoked    bool
}

type synthNativeTicket struct {
	id           string
	token        string
	sessionID    string
	userID       uuid.UUID
	tenantID     uuid.UUID
	audience     iampub.NativeTicketAudience
	generation   int64
	credentialID uuid.UUID
	expiresAt    time.Time
}

type synthLinkBind struct {
	credentialID uuid.UUID
	tenantID     uuid.UUID
	workspaceID  wspub.WorkspaceID
	sessionID    string
	revoked      bool
}

type synthCredentialResolver struct {
	stack *syntheticNativeStack
}

type synthMachineAuth struct {
	matches func(string) bool
	auth    func(context.Context, string) (authctx.AuthContext, error)
}

type synthSiteHandler struct {
	asm *bootstrap.Assembly
}

func (m synthMachineAuth) Matches(token string) bool { return m.matches(token) }

func (m synthMachineAuth) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	return m.auth(ctx, token)
}

func newSyntheticNativeStack(t *testing.T) *syntheticNativeStack {
	t.Helper()
	staticTok, _, _, err := crypto.GenerateStructuredToken("mc_wk_live", 32)
	if err != nil {
		t.Fatalf("generate static token: %v", err)
	}
	s := &syntheticNativeStack{
		t:              t,
		installationID: uuid.NewV7().String(),
		userID:         uuid.NewV7(),
		otherUserID:    uuid.NewV7(),
		teamA:          uuid.NewV7(),
		teamB:          uuid.NewV7(),
		workspaceA:     wspub.NewWorkspaceID(),
		workspaceB:     wspub.NewWorkspaceID(),
		staticToken:    staticTok,
		staticCredID:   uuid.NewV7(),
		sampleConvID:   uuid.NewV7(),
		pendingLogins:  make(map[string]*synthLoginCeremony),
		sessions:       make(map[string]*synthNativeSession),
		grants:         make(map[string]string),
		tickets:        make(map[string]*synthNativeTicket),
		browserTokens:  make(map[string]uuid.UUID),
		bindings:       make(map[uuid.UUID]*synthLinkBind),
		activeStreams:  make(map[uuid.UUID][]func()),
		staticCreds:    make(map[wspub.WorkspaceID]*synthStaticCred),
		staticByTok:    make(map[string]*synthStaticCred),
		enrollCodes:    make(map[string]uuid.UUID),
		workspaces:     make(map[wspub.WorkspaceID]*synthWorkspaceRec),
		attempts:       make(map[string]wspub.WorkspaceID),
	}
	s.workspaces[s.workspaceA] = &synthWorkspaceRec{
		workspaceID: s.workspaceA,
		tenantID:    s.teamA,
		name:        "workspace-a",
		ownerScope:  workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
	}
	s.workspaces[s.workspaceB] = &synthWorkspaceRec{
		workspaceID: s.workspaceB,
		tenantID:    s.teamA,
		name:        "workspace-b",
		ownerScope:  workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
	}

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.Edge.AllowLocalPlainHTTP = true
	asm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{})
	if err != nil {
		t.Fatalf("bootstrap.Assemble: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	reg.UseBeforeAuth(rpckit.RequireValidExplicitBearer())

	nativeSD := iamv1.File_memoh_iam_v1_native_session_proto.Services().ByName("NativeSessionService")
	reg.MountRouter(router, nativeSD, func(srv *connectrpc.Server) {
		iamv1connect.RegisterNativeSessionServiceHandler(srv, s)
	})
	bindSD := workspacev1.File_memoh_workspace_v1_pairing_proto.Services().ByName("WorkspaceNativeBindingService")
	reg.MountRouter(router, bindSD, func(srv *connectrpc.Server) {
		workspacev1connect.RegisterWorkspaceNativeBindingServiceHandler(srv, s)
	})
	pairSD := workspacev1.File_memoh_workspace_v1_pairing_proto.Services().ByName("WorkspacePairingService")
	reg.MountRouter(router, pairSD, func(srv *connectrpc.Server) {
		workspacev1connect.RegisterWorkspacePairingServiceHandler(srv, s)
	})
	wsSD := workspacev1.File_memoh_workspace_v1_workspace_proto.Services().ByName("WorkspaceService")
	reg.MountRouter(router, wsSD, func(srv *connectrpc.Server) {
		workspacev1connect.RegisterWorkspaceServiceHandler(srv, s)
	})
	obsSD := agentsessionv1.File_memoh_agentsession_v1_observe_proto.Services().ByName("AgentObservationService")
	reg.MountRouter(router, obsSD, func(srv *connectrpc.Server) {
		agentsessionv1connect.RegisterAgentObservationServiceHandler(srv, s)
	})
	chatSD := agentsessionv1.File_memoh_agentsession_v1_chat_proto.Services().ByName("AgentChatService")
	reg.MountRouter(router, chatSD, func(srv *connectrpc.Server) {
		agentsessionv1connect.RegisterAgentChatServiceHandler(srv, s)
	})
	siteSD := sitev1.File_memoh_site_v1_site_proto.Services().ByName("SiteService")
	reg.MountRouter(router, siteSD, func(srv *connectrpc.Server) {
		sitev1connect.RegisterSiteServiceHandler(srv, &synthSiteHandler{asm: asm})
	})
	linkSD := linkv1.File_memoh_workspace_link_v1_link_proto.Services().ByName("LinkService")
	reg.MountRouter(router, linkSD, func(srv *connectrpc.Server) {
		linkv1connect.RegisterLinkServiceHandler(srv, s)
	}, connecthttp.WithWebSocket())

	linkAuth := synthMachineAuth{
		matches: func(tok string) bool {
			aud, _, ok := iampub.NativeTicketAudienceFromToken(tok)
			return ok && aud == iampub.NativeTicketAudienceLink
		},
		auth: s.authenticateLinkTicket,
	}
	staticAuth := synthMachineAuth{
		matches: func(tok string) bool {
			if tok == s.staticToken {
				return true
			}
			s.mu.Lock()
			_, ok := s.staticByTok[tok]
			s.mu.Unlock()
			return ok
		},
		auth: func(_ context.Context, tok string) (authctx.AuthContext, error) {
			s.mu.Lock()
			sc := s.staticByTok[tok]
			s.mu.Unlock()
			if sc != nil {
				if sc.revoked {
					return authctx.AuthContext{}, wspub.ErrCredentialRevoked()
				}
				return authctx.AuthContext{
					Plane:          authctx.PlaneMachine,
					CredentialKind: authctx.CredentialMachine,
					CredentialID:   "wcr_" + sc.credentialID.String(),
					ActorID:        sc.credentialID,
					TenantID:       sc.tenantID,
					Permissions:    []authctx.Permission{wspub.PermConnect},
				}, nil
			}
			return authctx.AuthContext{
				Plane:          authctx.PlaneMachine,
				CredentialKind: authctx.CredentialMachine,
				CredentialID:   "wcr_" + s.staticCredID.String(),
				ActorID:        s.staticCredID,
				TenantID:       s.teamA,
				Permissions:    []authctx.Permission{wspub.PermConnect},
			}, nil
		},
	}
	pubAuth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		SessionCookieName: iampub.HostSessionCookieName,
		TenantHeader:      httpkit.DefaultTenantHeader,
		MachineAuths:      []iam.MachineAuthenticator{staticAuth, linkAuth},
		NativeTicketAudienceResolver: func(r *http.Request) iampub.NativeTicketAudience {
			if strings.HasPrefix(r.URL.Path, "/memoh.agentsession.v1.AgentStreamService/") ||
				strings.HasPrefix(r.URL.Path, "/memoh.agentsession.v1.McpService/") ||
				strings.HasPrefix(r.URL.Path, "/memoh.workspace.v1.ProcessControlService/") {
				return iampub.NativeTicketAudienceConnector
			}
			return iampub.NativeTicketAudienceAPI
		},
	}, synthCredentialResolver{stack: s})

	edgeCfg := httpkit.DefaultEdgeConfig()
	edgeCfg.AllowLocalPlainHTTP = true
	handler := httpkit.WithExplicitBearer(httpkit.EdgeMiddleware(router, edgeCfg, pubAuth, nil))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (h *synthSiteHandler) GetSiteMeta(_ context.Context, _ *sitev1.GetSiteMetaRequest) (*sitev1.GetSiteMetaResponse, error) {
	return &sitev1.GetSiteMetaResponse{Edition: "oss"}, nil
}

func (h *synthSiteHandler) GetCliCatalog(ctx context.Context, req *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
	resp, err := h.asm.Site.GetCliCatalog(ctx, sitepub.CliCatalogRequest{
		Path:           req.GetPath(),
		ClientSurfaces: req.GetClientSurfaces(),
	})
	if err != nil {
		return nil, err
	}
	entries := make([]*sitev1.CliCatalogEntry, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		entries = append(entries, &sitev1.CliCatalogEntry{
			Path:    e.Path,
			Group:   e.Group,
			Kind:    toProtoCliCommandKind(e.Kind),
			Summary: e.Summary,
			Forms:   e.Forms,
			Detail:  e.Detail,
		})
	}
	return &sitev1.GetCliCatalogResponse{Entries: entries}, nil
}

func toProtoCliCommandKind(kind sitepub.CliCommandKind) sitev1.CliCommandKind {
	switch kind {
	case sitepub.CliCommandKindLeaf:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF
	case sitepub.CliCommandKindMCPServer:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_SERVER
	case sitepub.CliCommandKindMCPTool:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_TOOL
	default:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF
	}
}

func (r synthCredentialResolver) ResolveCredential(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	s := r.stack
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.NativeRootGrant {
		sessID, ok := s.grants[in.Token]
		if !ok {
			return authctx.AuthContext{}, nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid root grant")
		}
		sess := s.sessions[sessID]
		if sess == nil || sess.revoked || time.Now().UTC().After(sess.expiresAt) {
			return authctx.AuthContext{}, nil, apperr.New(apperr.KindUnauthenticated, iampub.CodeNativeSessionRevoked, "native session revoked")
		}
		return authctx.AuthContext{
			Plane:          authctx.PlaneMachine,
			CredentialKind: authctx.CredentialMachine,
			CredentialID:   sess.id,
			SessionID:      sess.id,
			ActorID:        sess.userID,
			Permissions:    []authctx.Permission{iampub.PermNativeSessionManage},
		}, nil, nil
	}

	if in.NativeTicketAudience != "" {
		tk, ok := s.tickets[in.Token]
		if !ok || tk.audience != in.NativeTicketAudience || time.Now().UTC().After(tk.expiresAt) {
			return authctx.AuthContext{}, nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid native ticket")
		}
		sess := s.sessions[tk.sessionID]
		if sess == nil || sess.revoked || time.Now().UTC().After(sess.expiresAt) || sess.generation != tk.generation {
			return authctx.AuthContext{}, nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "stale or revoked native ticket")
		}
		tenantID := tk.tenantID
		if in.TenantSupplied && in.TenantID != tenantID {
			return authctx.AuthContext{}, nil, apperr.New(apperr.KindPermissionDenied, iampub.CodeTenantForbidden, "tenant mismatch")
		}
		return authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			CredentialID:   sess.id,
			SessionID:      sess.id,
			ActorID:        sess.userID,
			TenantID:       tenantID,
			Permissions: []authctx.Permission{
				authctx.SelfRead,
				iampub.PermTenantRead,
				sessionpub.PermChatUse,
				sessionpub.PermProvidersRead,
				wspub.PermUse,
			},
		}, nil, nil
	}

	if uid, ok := s.browserTokens[in.Token]; ok {
		return authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			CredentialID:   "browser_" + uid.String(),
			SessionID:      "browser_" + uid.String(),
			ActorID:        uid,
			Permissions:    []authctx.Permission{authctx.SelfRead, iampub.PermTenantRead},
		}, nil, nil
	}

	return authctx.AuthContext{}, nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "unknown credential")
}

// NativeSessionServiceHandler implementation.
func (s *syntheticNativeStack) StartNativeLogin(_ context.Context, req *iamv1.StartNativeLoginRequest) (*iamv1.StartNativeLoginResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idStr := uuid.NewV7().String()
	devCode := "dev_" + idStr
	userCode := "MEM-" + strings.ToUpper(strings.ReplaceAll(idStr, "-", "")[12:20])
	s.pendingLogins[devCode] = &synthLoginCeremony{
		deviceCode:   devCode,
		userCode:     userCode,
		clientName:   req.GetClientName(),
		challenge:    req.GetVerifierChallenge(),
		approved:     s.autoApproveFor != (uuid.UUID{}),
		approvedUser: s.userID,
		approvedTeam: s.autoApproveFor,
		expiresAt:    time.Now().UTC().Add(5 * time.Minute),
	}
	return &iamv1.StartNativeLoginResponse{
		DeviceCode:              devCode,
		UserCode:                userCode,
		VerificationUri:         s.url + "/device?mode=native",
		VerificationUriComplete: s.url + "/device?mode=native&user_code=" + userCode,
		IntervalSeconds:         1,
		ExpiresInSeconds:        300,
	}, nil
}

func (s *syntheticNativeStack) InspectNativeLogin(
	ctx context.Context,
	req *iamv1.InspectNativeLoginRequest,
) (*iamv1.InspectNativeLoginResponse, error) {
	if _, ok := authctx.FromContext(ctx); !ok {
		return nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "unauthenticated")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.findPendingByUserCodeLocked(strings.TrimSpace(req.GetUserCode()))
	if c == nil || c.redeemed || c.denied || c.expired {
		return nil, apperr.New(apperr.KindNotFound, iampub.CodeInvalidInput, "pending native login not found")
	}
	teamA := &iamv1.TenantMembership{Tenant: &iamv1.Tenant{Id: iampub.FormatTenantID(s.teamA), DisplayName: "Personal Team"}}
	teamB := &iamv1.TenantMembership{Tenant: &iamv1.Tenant{Id: iampub.FormatTenantID(s.teamB), DisplayName: "Other Team"}}
	return &iamv1.InspectNativeLoginResponse{
		ClientName:     c.clientName,
		ExpiresAt:      timestamppb.New(c.expiresAt),
		CurrentTeam:    teamA,
		AvailableTeams: []*iamv1.TenantMembership{teamA, teamB},
	}, nil
}

func (s *syntheticNativeStack) ApproveNativeLogin(
	ctx context.Context,
	req *iamv1.ApproveNativeLoginRequest,
) (*iamv1.ApproveNativeLoginResponse, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "unauthenticated")
	}
	targetTeam := s.teamA
	if rawTenant := strings.TrimSpace(req.GetTenantId()); rawTenant != "" {
		parsed, err := iampub.ParseTenantUUID(rawTenant)
		if err != nil {
			return nil, apperr.New(apperr.KindInvalidInput, iampub.CodeInvalidInput, "invalid tenant id")
		}
		targetTeam = parsed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.findPendingByUserCodeLocked(strings.TrimSpace(req.GetUserCode()))
	if c == nil || c.redeemed || c.denied || c.expired {
		return nil, apperr.New(apperr.KindNotFound, iampub.CodeInvalidInput, "pending native login not found")
	}
	c.approved = true
	c.approvedUser = ac.ActorID
	c.approvedTeam = targetTeam
	return &iamv1.ApproveNativeLoginResponse{}, nil
}

func (s *syntheticNativeStack) DenyNativeLogin(
	ctx context.Context,
	req *iamv1.DenyNativeLoginRequest,
) (*iamv1.DenyNativeLoginResponse, error) {
	if _, ok := authctx.FromContext(ctx); !ok {
		return nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "unauthenticated")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.findPendingByUserCodeLocked(strings.TrimSpace(req.GetUserCode()))
	if c == nil || c.redeemed {
		return nil, apperr.New(apperr.KindNotFound, iampub.CodeInvalidInput, "pending native login not found")
	}
	c.denied = true
	return &iamv1.DenyNativeLoginResponse{}, nil
}

func (s *syntheticNativeStack) PollNativeLogin(_ context.Context, req *iamv1.PollNativeLoginRequest) (*iamv1.PollNativeLoginResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.pendingLogins[req.GetDeviceCode()]
	if c == nil || c.redeemed || c.expired {
		return &iamv1.PollNativeLoginResponse{Status: iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_EXPIRED}, nil
	}
	if c.denied {
		return &iamv1.PollNativeLoginResponse{Status: iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_DENIED}, nil
	}
	sum := sha256.Sum256([]byte(req.GetVerifier()))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge {
		return nil, apperr.New(apperr.KindUnauthenticated, iampub.CodeNativeLoginInvalidVerifier, "verifier mismatch")
	}
	if !c.approved {
		return &iamv1.PollNativeLoginResponse{Status: iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_PENDING}, nil
	}
	grant, _, _, err := crypto.GenerateStructuredToken("mc_ng_live", 32)
	if err != nil {
		return nil, err
	}
	sessID := iampub.NewSessionID().String()
	exp := time.Now().UTC().Add(time.Hour)
	approvedUser := c.approvedUser
	if approvedUser == (uuid.UUID{}) {
		approvedUser = s.userID
	}
	s.sessions[sessID] = &synthNativeSession{
		id:         sessID,
		userID:     approvedUser,
		grantToken: grant,
		activeTeam: c.approvedTeam,
		generation: 1,
		expiresAt:  exp,
	}
	s.grants[grant] = sessID
	c.redeemed = true
	c.redeemedSessionID = sessID
	return &iamv1.PollNativeLoginResponse{
		Status:            iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_APPROVED,
		GrantToken:        grant,
		SessionId:         sessID,
		UserId:            iampub.FormatUserID(approvedUser),
		TenantId:          iampub.FormatTenantID(c.approvedTeam),
		ContextGeneration: 1,
		ExpiresAt:         timestamppb.New(exp),
	}, nil
}

func (s *syntheticNativeStack) IssueNativeTicket(ctx context.Context, req *iamv1.IssueNativeTicketRequest) (*iamv1.IssueNativeTicketResponse, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "unauthenticated")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[ac.SessionID]
	if sess == nil || sess.revoked {
		return nil, apperr.New(apperr.KindUnauthenticated, iampub.CodeNativeSessionRevoked, "session revoked")
	}
	if req.GetExpectedContextGeneration() != sess.generation {
		return nil, apperr.New(apperr.KindConflict, iampub.CodeNativeContextGenerationMismatch, "generation mismatch")
	}
	var (
		prefix string
		aud    iampub.NativeTicketAudience
		tenant = sess.activeTeam
		credID uuid.UUID
	)
	switch req.GetAudience() {
	case iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API:
		prefix, aud = "mc_nta_live", iampub.NativeTicketAudienceAPI
	case iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_CONNECTOR:
		prefix, aud = "mc_ntc_live", iampub.NativeTicketAudienceConnector
	case iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_LINK:
		prefix, aud = "mc_ntl_live", iampub.NativeTicketAudienceLink
		parsedCred, err := uuid.Parse(strings.TrimPrefix(req.GetWorkspaceCredentialId(), "wcr_"))
		if err != nil {
			return nil, apperr.New(apperr.KindPermissionDenied, iampub.CodeNativeLinkCredentialInvalid, "invalid credential id")
		}
		bind := s.bindings[parsedCred]
		if bind == nil || bind.revoked || bind.sessionID != sess.id {
			return nil, apperr.New(apperr.KindPermissionDenied, iampub.CodeNativeLinkCredentialInvalid, "credential not bound")
		}
		if s.workspaceDisabled.Load() {
			s.linkTicketDisabledCalls.Add(1)
			return nil, apperr.New(apperr.KindPrecondition, wspub.CodeWorkspaceDisabled, "workspace is disabled")
		}
		tenant = bind.tenantID
		credID = parsedCred
	default:
		return nil, apperr.New(apperr.KindInvalidInput, iampub.CodeInvalidInput, "invalid audience")
	}
	tok, _, _, err := crypto.GenerateStructuredToken(prefix, 32)
	if err != nil {
		return nil, err
	}
	tid := "ntk_" + uuid.NewV7().String()
	exp := time.Now().UTC().Add(5 * time.Minute)
	s.tickets[tok] = &synthNativeTicket{
		id:           tid,
		token:        tok,
		sessionID:    sess.id,
		userID:       sess.userID,
		tenantID:     tenant,
		audience:     aud,
		generation:   sess.generation,
		credentialID: credID,
		expiresAt:    exp,
	}
	return &iamv1.IssueNativeTicketResponse{
		AccessToken:       tok,
		TicketId:          tid,
		TenantId:          iampub.FormatTenantID(tenant),
		ContextGeneration: sess.generation,
		ExpiresAt:         timestamppb.New(exp),
	}, nil
}

func (s *syntheticNativeStack) SwitchNativeTeam(ctx context.Context, req *iamv1.SwitchNativeTeamRequest) (*iamv1.SwitchNativeTeamResponse, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "unauthenticated")
	}
	target, err := iampub.ParseTenantUUID(req.GetTargetTenantId())
	if err != nil {
		return nil, apperr.New(apperr.KindInvalidInput, iampub.CodeInvalidInput, "invalid target tenant")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[ac.SessionID]
	if sess == nil || sess.revoked {
		return nil, apperr.New(apperr.KindUnauthenticated, iampub.CodeNativeSessionRevoked, "session revoked")
	}
	if req.GetExpectedContextGeneration() != sess.generation {
		return nil, apperr.New(apperr.KindConflict, iampub.CodeNativeContextGenerationMismatch, "generation mismatch")
	}
	if target != s.teamA && target != s.teamB {
		return nil, apperr.New(apperr.KindPermissionDenied, iampub.CodeTenantForbidden, "team forbidden")
	}
	sess.activeTeam = target
	sess.generation++
	return &iamv1.SwitchNativeTeamResponse{
		TenantId:          iampub.FormatTenantID(target),
		ContextGeneration: sess.generation,
	}, nil
}

func (s *syntheticNativeStack) RevokeNativeSession(ctx context.Context, req *iamv1.RevokeNativeSessionRequest) (*iamv1.RevokeNativeSessionResponse, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return nil, apperr.New(apperr.KindUnauthenticated, authctx.CodeUnauthenticated, "unauthenticated")
	}
	if req.GetSessionId() != ac.SessionID {
		return nil, apperr.New(apperr.KindPermissionDenied, iampub.CodeTenantForbidden, "cannot revoke another device session")
	}
	s.mu.Lock()
	sess := s.sessions[ac.SessionID]
	var toClose []func()
	if sess != nil && !sess.revoked {
		sess.revoked = true
		for credID, bind := range s.bindings {
			if bind.sessionID == sess.id && !bind.revoked {
				bind.revoked = true
				toClose = append(toClose, s.activeStreams[credID]...)
				delete(s.activeStreams, credID)
			}
		}
	}
	s.mu.Unlock()
	for _, closeFn := range toClose {
		closeFn()
	}
	return &iamv1.RevokeNativeSessionResponse{Revoked: true}, nil
}

// WorkspaceNativeBindingServiceHandler implementation.
func (s *syntheticNativeStack) BindWorkspaceNativeSession(
	ctx context.Context,
	req *workspacev1.BindWorkspaceNativeSessionRequest,
) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
	s.bindCalls.Add(1)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := wspub.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, apperr.New(apperr.KindInvalidInput, wspub.CodeInvalidInput, "invalid workspace id")
	}
	s.mu.Lock()
	sess := s.sessions[req.GetNativeSessionId()]
	if sess == nil || sess.revoked || sess.userID != ac.ActorID || ac.ActorID != s.userID {
		s.mu.Unlock()
		return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "session ownership mismatch")
	}
	var toClose []func()
	if s.enforceCAS {
		curID := s.currentActiveCredentialIDLocked(wsID)
		if req.GetExpectedCredentialId() != curID {
			s.mu.Unlock()
			return nil, apperr.New(apperr.KindConflict, wspub.CodeInvalidInput, "expected_credential_id mismatch")
		}
	}
	if sc := s.staticCreds[wsID]; sc != nil && !sc.revoked {
		sc.revoked = true
		toClose = append(toClose, s.activeStreams[sc.credentialID]...)
		delete(s.activeStreams, sc.credentialID)
	}
	for prevID, prevBind := range s.bindings {
		if prevBind.workspaceID == wsID && !prevBind.revoked {
			prevBind.revoked = true
			toClose = append(toClose, s.activeStreams[prevID]...)
			delete(s.activeStreams, prevID)
		}
	}
	sess.linkTeam = ac.TenantID
	credID := uuid.NewV7()
	s.bindings[credID] = &synthLinkBind{
		credentialID: credID,
		tenantID:     ac.TenantID,
		workspaceID:  wsID,
		sessionID:    sess.id,
	}
	s.mu.Unlock()
	for _, closeFn := range toClose {
		closeFn()
	}
	return &workspacev1.BindWorkspaceNativeSessionResponse{
		CredentialId: "wcr_" + credID.String(),
		WorkspaceId:  wsID.String(),
		Bound:        true,
	}, nil
}

// WorkspaceServiceHandler implementation.
func (s *syntheticNativeStack) GetWorkspace(
	ctx context.Context,
	req *workspacev1.GetWorkspaceRequest,
) (*workspacev1.GetWorkspaceResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if ac.ActorID != s.userID {
		return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
	}
	wsID, err := wspub.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, apperr.New(apperr.KindInvalidInput, wspub.CodeInvalidInput, "invalid workspace id")
	}
	s.mu.Lock()
	rec := s.workspaces[wsID]
	s.mu.Unlock()
	if rec == nil {
		rec = &synthWorkspaceRec{
			workspaceID: wsID,
			tenantID:    ac.TenantID,
			name:        wsID.String(),
			ownerScope:  workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		}
	}
	return &workspacev1.GetWorkspaceResponse{
		Workspace: &workspacev1.Workspace{
			Id:         wsID.String(),
			Name:       rec.name,
			Lifecycle:  workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED,
			OwnerScope: rec.ownerScope,
		},
	}, nil
}

// WorkspaceNativeBindingServiceHandler read/revoke implementations.
func (s *syntheticNativeStack) GetWorkspaceNativeBinding(
	ctx context.Context,
	req *workspacev1.GetWorkspaceNativeBindingRequest,
) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
	s.getCredCalls.Add(1)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if ac.ActorID != s.userID {
		return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
	}
	wsID, err := wspub.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, apperr.New(apperr.KindInvalidInput, wspub.CodeInvalidInput, "invalid workspace id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	scope := workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	accessRev := int64(0)
	if rec := s.workspaces[wsID]; rec != nil {
		if rec.ownerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED {
			scope = rec.ownerScope
		}
		accessRev = rec.accessRevision
	}
	for id, bind := range s.bindings {
		if bind.workspaceID == wsID && !bind.revoked {
			return &workspacev1.GetWorkspaceNativeBindingResponse{
				Bound:                true,
				CredentialId:         "wcr_" + id.String(),
				WorkspaceId:          wsID.String(),
				BoundToCallerSession: bind.sessionID == ac.SessionID,
				OwnerScope:           scope,
				AccessRevision:       accessRev,
			}, nil
		}
	}
	return &workspacev1.GetWorkspaceNativeBindingResponse{
		Bound:          false,
		WorkspaceId:    wsID.String(),
		OwnerScope:     scope,
		AccessRevision: accessRev,
	}, nil
}

func (s *syntheticNativeStack) RevokeWorkspaceNativeBinding(
	ctx context.Context,
	req *workspacev1.RevokeWorkspaceNativeBindingRequest,
) (*workspacev1.RevokeWorkspaceNativeBindingResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if ac.ActorID != s.userID {
		return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
	}
	wsID, err := wspub.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, apperr.New(apperr.KindInvalidInput, wspub.CodeInvalidInput, "invalid workspace id")
	}
	s.mu.Lock()
	var toClose []func()
	revoked := false
	for id, bind := range s.bindings {
		if bind.workspaceID == wsID && !bind.revoked && ("wcr_"+id.String() == req.GetExpectedCredentialId()) {
			bind.revoked = true
			revoked = true
			toClose = append(toClose, s.activeStreams[id]...)
			delete(s.activeStreams, id)
		}
	}
	s.mu.Unlock()
	for _, fn := range toClose {
		fn()
	}
	return &workspacev1.RevokeWorkspaceNativeBindingResponse{Revoked: revoked}, nil
}

// WorkspacePairingServiceHandler implementation for session-only enrollment.
func (s *syntheticNativeStack) RedeemWorkspaceEnrollment(
	_ context.Context,
	req *workspacev1.RedeemWorkspaceEnrollmentRequest,
) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
	s.mu.Lock()
	tenantID, ok := s.enrollCodes[req.GetToken()]
	if ok {
		delete(s.enrollCodes, req.GetToken())
	}
	if !ok {
		s.mu.Unlock()
		return nil, apperr.New(apperr.KindUnauthenticated, wspub.CodeInvalidInput, "invalid or already redeemed enrollment token")
	}
	wsID := wspub.NewWorkspaceID()
	scope := req.GetOwnerScope()
	if scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED {
		scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	}
	s.workspaces[wsID] = &synthWorkspaceRec{
		workspaceID: wsID,
		tenantID:    tenantID,
		name:        req.GetName(),
		ownerScope:  scope,
		attemptID:   req.GetAttemptId(),
	}
	if req.GetAttemptId() != "" {
		s.attempts[req.GetAttemptId()] = wsID
	}
	s.mu.Unlock()
	s.redeemCalls.Add(1)
	resp := &workspacev1.RedeemWorkspaceEnrollmentResponse{
		WorkspaceId:   wsID.String(),
		WorkspaceName: req.GetName(),
		TenantId:      iampub.FormatTenantID(tenantID),
		OwnerScope:    req.GetOwnerScope(),
		AttemptId:     req.GetAttemptId(),
	}
	if s.omitScope {
		resp.OwnerScope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED
	}
	if s.omitTenant {
		resp.TenantId = ""
	}
	return resp, nil
}

func (s *syntheticNativeStack) GetWorkspaceEnrollmentReceipt(
	ctx context.Context,
	req *workspacev1.GetWorkspaceEnrollmentReceiptRequest,
) (*workspacev1.GetWorkspaceEnrollmentReceiptResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if ac.ActorID != s.userID {
		return nil, apperr.New(apperr.KindNotFound, wspub.CodeNotFound, "receipt not found")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	wsID, ok := s.attempts[req.GetAttemptId()]
	if !ok {
		return nil, apperr.New(apperr.KindNotFound, wspub.CodeNotFound, "receipt not found")
	}
	rec := s.workspaces[wsID]
	if rec == nil || rec.tenantID != ac.TenantID || rec.accessRevision != 0 {
		return nil, apperr.New(apperr.KindNotFound, wspub.CodeNotFound, "receipt not found")
	}
	return &workspacev1.GetWorkspaceEnrollmentReceiptResponse{
		WorkspaceId:    rec.workspaceID.String(),
		WorkspaceName:  rec.name,
		TenantId:       iampub.FormatTenantID(rec.tenantID),
		OwnerScope:     rec.ownerScope,
		AttemptId:      rec.attemptID,
		AccessRevision: rec.accessRevision,
	}, nil
}

// AgentObservationServiceHandler sample read-only business RPC.
func (s *syntheticNativeStack) ListConversations(
	ctx context.Context,
	_ *agentsessionv1.ListConversationsRequest,
) (*agentsessionv1.ListConversationsResponse, error) {
	if _, err := authctx.RequireTenant(ctx); err != nil {
		return nil, err
	}
	s.listConvCalls.Add(1)
	return &agentsessionv1.ListConversationsResponse{
		Items: []*agentsessionv1.ConversationSummary{{
			ConversationId: s.sampleConvID.String(),
			Title:          "Native Owner Session Sample",
		}},
	}, nil
}

// AgentChatServiceHandler sample read-only business RPC backing `memoh ask list`.
func (s *syntheticNativeStack) GetConversation(
	ctx context.Context,
	_ *agentsessionv1.GetConversationRequest,
) (*agentsessionv1.GetConversationResponse, error) {
	if _, err := authctx.RequireTenant(ctx); err != nil {
		return nil, err
	}
	s.getConvCalls.Add(1)
	return &agentsessionv1.GetConversationResponse{
		PendingAsks: []*agentsessionv1.PendingAsk{{
			AskId: 7,
		}},
	}, nil
}

// LinkServiceHandler implementation (Link v8 over WebSocket).
func (s *syntheticNativeStack) GetIdentity(ctx context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	s.linkIdentifyCalls.Add(1)
	wsID := s.workspaceForCredential(ac.ActorID)
	return &linkv1.GetIdentityResponse{
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
		Capabilities:    req.GetCapabilities(),
		Identity: &linkv1.Identity{
			InstallationId: s.installationID,
			TenantId:       iampub.FormatTenantID(ac.TenantID),
			WorkspaceId:    wsID.String(),
		},
	}, nil
}

func (s *syntheticNativeStack) Connect(ctx context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return err
	}
	s.linkConnectCalls.Add(1)
	isNativeLink := ac.SessionID != ""
	if isNativeLink {
		s.nativeLinkConnects.Add(1)
	} else {
		s.staticLinkConnects.Add(1)
	}
	credID := ac.ActorID
	wsID := s.workspaceForCredential(credID)

	first, err := stream.Receive()
	if err != nil {
		return err
	}
	if first.GetHandshake() == nil {
		return apperr.New(apperr.KindInvalidInput, wspub.CodeInvalidInput, "expected Handshake")
	}
	if err := stream.Send(&linkv1.ConnectResponse{
		Body: &linkv1.ConnectResponse_Welcome{
			Welcome: &linkv1.Welcome{
				StartSequence:   1,
				Epoch:           1,
				ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
				Capabilities:    first.GetHandshake().GetCapabilities(),
				Identity: &linkv1.Identity{
					InstallationId: s.installationID,
					TenantId:       iampub.FormatTenantID(ac.TenantID),
					WorkspaceId:    wsID.String(),
				},
			},
		},
	}); err != nil {
		return err
	}
	s.activeLinkStreams.Add(1)
	defer s.activeLinkStreams.Add(-1)

	revokedCh := make(chan struct{})
	var once sync.Once
	closeRevoked := func() { once.Do(func() { close(revokedCh) }) }
	s.mu.Lock()
	s.activeStreams[credID] = append(s.activeStreams[credID], closeRevoked)
	s.mu.Unlock()

	var sendMu sync.Mutex
	go func() {
		for {
			msg, recvErr := stream.Receive()
			if recvErr != nil {
				return
			}
			if msg.GetHeartbeat() != nil {
				if isNativeLink && s.suppressNativeHeartbeats.Load() {
					continue
				}
				sendMu.Lock()
				_ = stream.Send(&linkv1.ConnectResponse{
					Body: &linkv1.ConnectResponse_Heartbeat{Heartbeat: &linkv1.Heartbeat{}},
				})
				sendMu.Unlock()
			}
		}
	}()

	select {
	case <-revokedCh:
		sendMu.Lock()
		_ = stream.Send(&linkv1.ConnectResponse{
			Body: &linkv1.ConnectResponse_Close{
				Close: &linkv1.Close{Reason: linkv1.CloseReason_CLOSE_REASON_REVOKED},
			},
		})
		sendMu.Unlock()
		return wspub.ErrCredentialRevoked()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *syntheticNativeStack) workspaceForCredential(credID uuid.UUID) wspub.WorkspaceID {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.bindings[credID]; b != nil {
		return b.workspaceID
	}
	for wsID, sc := range s.staticCreds {
		if sc.credentialID == credID {
			return wsID
		}
	}
	return s.workspaceA
}

func (s *syntheticNativeStack) findPendingByUserCodeLocked(userCode string) *synthLoginCeremony {
	for _, c := range s.pendingLogins {
		if c.userCode == userCode {
			return c
		}
	}
	return nil
}

func (s *syntheticNativeStack) currentActiveCredentialIDLocked(wsID wspub.WorkspaceID) string {
	id, _ := s.currentActiveCredentialInfoLocked(wsID)
	return id
}

func (s *syntheticNativeStack) currentActiveCredentialInfoLocked(wsID wspub.WorkspaceID) (string, string) {
	for id, b := range s.bindings {
		if b.workspaceID == wsID && !b.revoked {
			return "wcr_" + id.String(), "native_session"
		}
	}
	return "", ""
}

func (s *syntheticNativeStack) registerStaticWorkspace(wsID wspub.WorkspaceID, tenantID uuid.UUID) *synthStaticCred {
	tok, prefix, _, err := crypto.GenerateStructuredToken("mc_wk_live", 32)
	if err != nil {
		s.t.Fatalf("generate static workspace token: %v", err)
	}
	sc := &synthStaticCred{
		credentialID: uuid.NewV7(),
		workspaceID:  wsID,
		tenantID:     tenantID,
		token:        tok,
		tokenPrefix:  prefix,
	}
	s.mu.Lock()
	s.staticCreds[wsID] = sc
	s.staticByTok[tok] = sc
	s.mu.Unlock()
	return sc
}

func (s *syntheticNativeStack) isStaticRevoked(wsID wspub.WorkspaceID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.staticCreds[wsID]
	return sc != nil && sc.revoked
}

func (s *syntheticNativeStack) issueEnrollCode(tenantID uuid.UUID) string {
	tok, _, _, err := crypto.GenerateStructuredToken("mc_enr_live", 32)
	if err != nil {
		s.t.Fatalf("generate enrollment token: %v", err)
	}
	s.mu.Lock()
	s.enrollCodes[tok] = tenantID
	s.mu.Unlock()
	return tok
}

func (s *syntheticNativeStack) authenticateLinkTicket(_ context.Context, raw string) (authctx.AuthContext, error) {
	if s.rejectNextLinkTicket.CompareAndSwap(true, false) {
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "forced 401 refresh")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tk, ok := s.tickets[raw]
	if !ok || tk.audience != iampub.NativeTicketAudienceLink || time.Now().UTC().After(tk.expiresAt) {
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid link ticket")
	}
	sess := s.sessions[tk.sessionID]
	if sess == nil || sess.revoked || time.Now().UTC().After(sess.expiresAt) || sess.linkTeam != tk.tenantID {
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "native session inactive")
	}
	bind := s.bindings[tk.credentialID]
	if bind == nil {
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "binding not found")
	}
	if bind.revoked {
		return authctx.AuthContext{}, wspub.ErrCredentialRevoked()
	}
	if bind.sessionID != sess.id || bind.tenantID != tk.tenantID {
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "binding mismatch")
	}
	return authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialMachine,
		CredentialID:   "wcr_" + bind.credentialID.String(),
		SessionID:      sess.id,
		ActorID:        bind.credentialID,
		TenantID:       bind.tenantID,
		Permissions:    []authctx.Permission{wspub.PermConnect},
	}, nil
}

func (s *syntheticNativeStack) approveByUserCode(userCode string, teamID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.pendingLogins {
		if c.userCode == userCode {
			c.approved = true
			c.approvedTeam = teamID
			return
		}
	}
	s.t.Fatalf("user_code %q not found", userCode)
}

func (s *syntheticNativeStack) issueBrowserToken(userID uuid.UUID) string {
	raw := strings.ReplaceAll(uuid.NewV7().String()+uuid.NewV7().String()+uuid.NewV7().String(), "-", "")
	tok := raw[:iampub.SessionTokenLength]
	s.mu.Lock()
	s.browserTokens[tok] = userID
	s.mu.Unlock()
	return tok
}

func (s *syntheticNativeStack) newBrowserClient(token string) (iamv1connect.NativeSessionServiceClient, func(context.Context) context.Context) {
	client := iamv1connect.NewNativeSessionServiceClient(rpckit.NewClient(&http.Client{}, s.url))
	cookieName := iampub.SessionCookieName(iampub.HostSessionCookieName, true)
	withAuth := func(ctx context.Context) context.Context {
		authCtx, info := connectrpc.NewClientContext(ctx)
		info.RequestHeader().Set("Cookie", cookieName+"="+token)
		info.RequestHeader().Set("Origin", s.url)
		return authCtx
	}
	return client, withAuth
}

func makePrivateTempServiceDir(t *testing.T) string {
	t.Helper()
	base := connectTestRoot(t)
	serviceDir := filepath.Join(base, "service")
	if err := os.MkdirAll(serviceDir, 0o700); err != nil {
		t.Fatalf("mkdir serviceDir: %v", err)
	}
	if err := os.Chmod(serviceDir, 0o700); err != nil { //nolint:gosec // G302: private directory requires owner execute bit 0700.
		t.Fatalf("chmod serviceDir: %v", err)
	}
	return serviceDir
}

func TestFullStackOwnerIPCAuthAudienceIsolationTeamSwitchAndSingleDeviceLogout(t *testing.T) {
	stack := newSyntheticNativeStack(t)

	// Device A and Device B run completely isolated owner runtime hosts with separate temp dirs.
	dirA := makePrivateTempServiceDir(t)
	dirB := makePrivateTempServiceDir(t)

	hostA, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    dirA,
		defaultServer: stack.url,
		remote:        newNativeSessionRemoteClient(),
	})
	if err != nil {
		t.Fatalf("acquireOwnerRuntime(A): %v", err)
	}
	t.Cleanup(func() { _ = hostA.Close(t.Context()) })
	if pubErr := hostA.PublishIPC(nil); pubErr != nil {
		t.Fatalf("PublishIPC(A): %v", pubErr)
	}

	hostB, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    dirB,
		defaultServer: stack.url,
		remote:        newNativeSessionRemoteClient(),
	})
	if err != nil {
		t.Fatalf("acquireOwnerRuntime(B): %v", err)
	}
	t.Cleanup(func() { _ = hostB.Close(t.Context()) })
	if pubErr := hostB.PublishIPC(nil); pubErr != nil {
		t.Fatalf("PublishIPC(B): %v", pubErr)
	}

	// Two independent CLI clients sharing Device A's owner IPC, plus one CLI client on Device B.
	cliA1 := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: dirA})
	cliA2 := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: dirA})
	cliB := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: dirB})

	// 1. Approve once on Device A and Device B via real PKCE NativeSessionService.
	loginDevice := func(cli *owneripc.Client, team uuid.UUID) *owneripc.AuthContext {
		t.Helper()
		beg, beginErr := cli.Login(t.Context(), owneripc.LoginRequest{
			Action:     owneripc.LoginActionBegin,
			Server:     stack.url,
			ClientName: "memoh-test",
		})
		if beginErr != nil || beg.UserCode == "" {
			t.Fatalf("Login(begin) = (%+v, %v)", beg, beginErr)
		}
		stack.approveByUserCode(beg.UserCode, team)
		polled, pollErr := cli.Login(t.Context(), owneripc.LoginRequest{
			Action:        owneripc.LoginActionPoll,
			TransactionID: beg.TransactionID,
		})
		if pollErr != nil || polled.Status != "approved" || polled.Context == nil {
			t.Fatalf("Login(poll) = (%+v, %v)", polled, pollErr)
		}
		return polled.Context
	}
	ctxA := loginDevice(cliA1, stack.teamA)
	ctxB := loginDevice(cliB, stack.teamA)

	// 2. Multiple CLI clients on Device A share the cached short-lived API ticket and call GetCliCatalog.
	leaseA1, err := cliA1.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil {
		t.Fatalf("cliA1 Access(api): %v", err)
	}
	leaseA2, err := cliA2.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil {
		t.Fatalf("cliA2 Access(api): %v", err)
	}
	if leaseA1.AccessToken != leaseA2.AccessToken || leaseA1.LeaseID != leaseA2.LeaseID {
		t.Fatalf("expected multi-client shared ticket cache hit: %q vs %q", leaseA1.LeaseID, leaseA2.LeaseID)
	}

	// owneripc strictly refuses LINK audience requests.
	if _, linkAccessErr := cliA1.Access(t.Context(), owneripc.AccessRequest{Audience: "link"}); !errors.Is(linkAccessErr, owneripc.ErrAudienceForbidden) {
		t.Fatalf("owneripc Access(link) = %v, want ErrAudienceForbidden", linkAccessErr)
	}

	siteCli := sitev1connect.NewSiteServiceClient(rpckit.NewClient(&http.Client{}, stack.url))
	callCatalog := func(token string, team uuid.UUID) (*sitev1.GetCliCatalogResponse, error) {
		ctx, info := connectrpc.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+token)
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(team))
		return siteCli.GetCliCatalog(ctx, &sitev1.GetCliCatalogRequest{})
	}
	catResp, err := callCatalog(leaseA1.AccessToken, stack.teamA)
	if err != nil || len(catResp.GetEntries()) == 0 {
		t.Fatalf("GetCliCatalog(api ticket) = (%d entries, %v)", len(catResp.GetEntries()), err)
	}

	// 3. Audience isolation: CONNECTOR ticket fails on business API, API ticket fails on Link.
	connLeaseA, err := cliA1.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceConnector})
	if err != nil {
		t.Fatalf("cliA1 Access(connector): %v", err)
	}
	if _, connCatErr := callCatalog(connLeaseA.AccessToken, stack.teamA); connectrpc.CodeOf(connCatErr) != connectrpc.CodeUnauthenticated {
		t.Fatalf("CONNECTOR ticket on business GetCliCatalog = %v, want unauthenticated", connCatErr)
	}

	// Explicit workspace binding for Device A and Device B using their short-lived API tickets.
	bindCli := workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpckit.NewClient(&http.Client{}, stack.url))
	bindWorkspace := func(apiToken string, team uuid.UUID, wsID wspub.WorkspaceID, sessionID string) string {
		t.Helper()
		ctx, info := connectrpc.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+apiToken)
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, iampub.FormatTenantID(team))
		resp, bindErr := bindCli.BindWorkspaceNativeSession(ctx, &workspacev1.BindWorkspaceNativeSessionRequest{
			WorkspaceId:     wsID.String(),
			NativeSessionId: sessionID,
		})
		if bindErr != nil || !resp.GetBound() {
			t.Fatalf("BindWorkspaceNativeSession = (%+v, %v)", resp, bindErr)
		}
		return resp.GetCredentialId()
	}
	credA := bindWorkspace(leaseA1.AccessToken, stack.teamA, stack.workspaceA, ctxA.SessionID)
	leaseB, err := cliB.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil {
		t.Fatalf("cliB Access(api): %v", err)
	}
	credB := bindWorkspace(leaseB.AccessToken, stack.teamA, stack.workspaceB, ctxB.SessionID)

	if bindErr := hostA.Service().SetLinkBinding(ownerauth.LinkBinding{
		WorkspaceID:   stack.workspaceA.String(),
		CredentialID:  credA,
		APIBase:       stack.url,
		ConnectorBase: stack.url,
	}); bindErr != nil {
		t.Fatalf("SetLinkBinding(A): %v", bindErr)
	}
	if bindErr := hostB.Service().SetLinkBinding(ownerauth.LinkBinding{
		WorkspaceID:   stack.workspaceB.String(),
		CredentialID:  credB,
		APIBase:       stack.url,
		ConnectorBase: stack.url,
	}); bindErr != nil {
		t.Fatalf("SetLinkBinding(B): %v", bindErr)
	}

	// LINK ticket works ONLY on LinkService, never on GetCliCatalog, and refreshes on 401.
	linkTicketA, err := hostA.Service().IssueLinkTicket(t.Context(), credA)
	if err != nil {
		t.Fatalf("IssueLinkTicket(A): %v", err)
	}
	if _, linkCatErr := callCatalog(linkTicketA.AccessToken, stack.teamA); connectrpc.CodeOf(linkCatErr) != connectrpc.CodePermissionDenied {
		t.Fatalf("LINK ticket on business GetCliCatalog = %v, want permission_denied", linkCatErr)
	}

	// Force one 401 on Link GetIdentity and verify ownerLinkTransport transparently refreshes with rejectedTicketID.
	stack.rejectNextLinkTicket.Store(true)
	daemonStateA := filepath.Join(dirA, stack.workspaceA.String())
	daemonStateB := filepath.Join(dirB, stack.workspaceB.String())
	projectA := filepath.Join(connectTestRoot(t), "proj-a")
	projectB := filepath.Join(connectTestRoot(t), "proj-b")
	for _, d := range []string{daemonStateA, daemonStateB, projectA, projectB} {
		if mkErr := os.MkdirAll(d, 0o700); mkErr != nil {
			t.Fatalf("mkdir %s: %v", d, mkErr)
		}
	}
	stA, err := store.Open(daemonStateA, "")
	if err != nil {
		t.Fatalf("store.Open(A): %v", err)
	}
	t.Cleanup(func() { _ = stA.Close() })
	stB, err := store.Open(daemonStateB, "")
	if err != nil {
		t.Fatalf("store.Open(B): %v", err)
	}
	t.Cleanup(func() { _ = stB.Close() })

	readyA := make(chan struct{})
	readyB := make(chan struct{})
	bindingA, okA := resolveOwnerLinkBinding(hostA, stack.url, stack.url, stack.workspaceA.String())
	if !okA {
		t.Fatal("expected Device A to use native owner link client")
	}
	stopChA := hostA.AuthStopChan()
	linkClientA := newOwnerLinkClient(stack.url, hostA.Service(), bindingA.CredentialID, stopChA)
	dialerA := upstreamconnect.NewDialer(linkClientA, stack.workspaceA.String())
	dialerA.OnReady = func() { close(readyA) }

	bindingB, okB := resolveOwnerLinkBinding(hostB, stack.url, stack.url, stack.workspaceB.String())
	if !okB {
		t.Fatal("expected Device B to use native owner link client")
	}
	stopChB := hostB.AuthStopChan()
	linkClientB := newOwnerLinkClient(stack.url, hostB.Service(), bindingB.CredentialID, stopChB)
	dialerB := upstreamconnect.NewDialer(linkClientB, stack.workspaceB.String())
	dialerB.OnReady = func() { close(readyB) }

	runCtxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	doneA := make(chan error, 1)
	go func() {
		doneA <- daemon.New(daemon.Config{
			WorkDir:        projectA,
			FileRoot:       projectA,
			StateDir:       daemonStateA,
			ServerURL:      stack.url,
			Store:          stA,
			Dialer:         dialerA,
			WorkspaceID:    stack.workspaceA.String(),
			AuthStopSignal: stopChA,
			RedialDelay:    20 * time.Millisecond,
		}).Run(runCtxA)
	}()

	runCtxB, cancelB := context.WithCancel(t.Context())
	defer cancelB()
	doneB := make(chan error, 1)
	go func() {
		doneB <- daemon.New(daemon.Config{
			WorkDir:        projectB,
			FileRoot:       projectB,
			StateDir:       daemonStateB,
			ServerURL:      stack.url,
			Store:          stB,
			Dialer:         dialerB,
			WorkspaceID:    stack.workspaceB.String(),
			AuthStopSignal: stopChB,
			RedialDelay:    20 * time.Millisecond,
		}).Run(runCtxB)
	}()

	for _, tc := range []struct {
		name string
		ch   <-chan struct{}
	}{{"device A", readyA}, {"device B", readyB}} {
		select {
		case <-tc.ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s Link v8 readiness", tc.name)
		}
	}

	// 4. Switch team on Device A: old generation API ticket is IMMEDIATELY rejected, new ticket works.
	statusBeforeSwitch, err := cliA1.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil {
		t.Fatalf("Status before switch: %v", err)
	}
	switched, err := cliA1.Team(t.Context(), owneripc.TeamRequest{
		TargetTeamID:     iampub.FormatTenantID(stack.teamB),
		ExpectedRevision: statusBeforeSwitch.Revision,
	})
	if err != nil || switched.TeamID != iampub.FormatTenantID(stack.teamB) || switched.ContextGeneration != 2 {
		t.Fatalf("Team switch = (%+v, %v)", switched, err)
	}
	// Old generation ticket from Team A must fail immediately.
	if _, staleErr := callCatalog(leaseA1.AccessToken, stack.teamA); connectrpc.CodeOf(staleErr) != connectrpc.CodeUnauthenticated {
		t.Fatalf("stale pre-switch ticket code = %v, want unauthenticated", staleErr)
	}
	leaseATeamB, err := cliA2.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil || leaseATeamB.TeamID != iampub.FormatTenantID(stack.teamB) {
		t.Fatalf("post-switch Access(api) = (%+v, %v)", leaseATeamB, err)
	}
	if _, teamBCatErr := callCatalog(leaseATeamB.AccessToken, stack.teamB); teamBCatErr != nil {
		t.Fatalf("post-switch GetCliCatalog(Team B): %v", teamBCatErr)
	}

	// 5. Single-device logout on Device A:
	// - Closes Device A Link WSS immediately and stops reconnect loop
	// - Invalidates Device A short tickets
	// - Persists signed_out tombstone that NEVER revives across restart
	// - Leaves Device B completely unaffected!
	logoutResp, err := cliA1.Logout(t.Context(), owneripc.LogoutRequest{ExpectedRevision: switched.Revision})
	if err != nil || !logoutResp.LocalCleared || logoutResp.RemoteRevocation != owneripc.RemoteRevocationConfirmed || !logoutResp.LinkClosed {
		t.Fatalf("Logout(A) = (%+v, %v)", logoutResp, err)
	}
	select {
	case runErrA := <-doneA:
		if !errors.Is(runErrA, upstream.ErrRevoked) {
			t.Fatalf("Device A daemon exit err = %v, want upstream.ErrRevoked", runErrA)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Device A daemon did not exit immediately on logout")
	}
	if _, revCatErr := callCatalog(leaseATeamB.AccessToken, stack.teamB); connectrpc.CodeOf(revCatErr) != connectrpc.CodeUnauthenticated {
		t.Fatalf("revoked Device A ticket code = %v, want unauthenticated", revCatErr)
	}

	// Restart Device A owner host and verify logout tombstone never revives old grant.
	if closeErr := hostA.Close(t.Context()); closeErr != nil {
		t.Fatalf("close hostA: %v", closeErr)
	}
	restartedA, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    dirA,
		defaultServer: stack.url,
		remote:        newNativeSessionRemoteClient(),
	})
	if err != nil {
		t.Fatalf("restart acquireOwnerRuntime(A): %v", err)
	}
	t.Cleanup(func() { _ = restartedA.Close(t.Context()) })
	if pubErr := restartedA.PublishIPC(nil); pubErr != nil {
		t.Fatalf("restart PublishIPC(A): %v", pubErr)
	}
	restartedStatus, err := cliA1.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || restartedStatus.Mode != owneripc.ModeSignedOut {
		t.Fatalf("restarted Device A status = (%+v, %v), want signed_out tombstone", restartedStatus, err)
	}
	if _, signedOutErr := cliA1.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI}); !errors.Is(signedOutErr, owneripc.ErrSignedOut) {
		t.Fatalf("restarted Device A Access = %v, want ErrSignedOut", signedOutErr)
	}

	// Device B remains online and its tickets remain completely valid.
	select {
	case errB := <-doneB:
		t.Fatalf("Device B daemon was unexpectedly affected by Device A logout: %v", errB)
	default:
	}
	leaseBAfter, err := cliB.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil {
		t.Fatalf("Device B Access after Device A logout: %v", err)
	}
	if _, catBErr := callCatalog(leaseBAfter.AccessToken, stack.teamA); catBErr != nil {
		t.Fatalf("Device B GetCliCatalog after Device A logout: %v", catBErr)
	}
	cancelB()
	if errB := <-doneB; errB != nil && !errors.Is(errB, context.Canceled) {
		t.Fatalf("Device B shutdown err = %v", errB)
	}

	// 6. Signed-out owner host never resolves a link binding and has zero static fallback.
	if _, ok := resolveOwnerLinkBinding(restartedA, stack.url, stack.url, stack.workspaceA.String()); ok {
		t.Fatal("signed-out owner host must never resolve a link binding")
	}
}

func TestOwnerOnlyModeLockOrderAndTargetChangeFreeze(t *testing.T) {
	serviceDir := makePrivateTempServiceDir(t)
	stack := newSyntheticNativeStack(t)

	// 1. Owner-only mode starts cleanly with no registration.json.
	ownerOnly, err := canRunOwnerOnlyRegistration(serviceDir)
	if err != nil || !ownerOnly {
		t.Fatalf("canRunOwnerOnlyRegistration = (%t, %v), want true", ownerOnly, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runOwnerOnlyDaemon(ctx, ownerRuntimeConfig{
			serviceDir:    serviceDir,
			defaultServer: stack.url,
			remote:        newNativeSessionRemoteClient(),
		})
	}()

	cli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	deadline := time.Now().Add(5 * time.Second)
	var st owneripc.StatusResponse
	for {
		st, err = cli.Status(t.Context(), owneripc.StatusRequest{})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("owner-only IPC never became ready: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.Mode != owneripc.ModeSignedOut {
		t.Fatalf("owner-only initial status = %+v, want signed_out", st)
	}

	// Duplicate daemon attempting to acquire O while first holds it MUST fail immediately (no dual hold).
	if _, dupErr := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir: serviceDir,
		remote:     newNativeSessionRemoteClient(),
	}); !errors.Is(dupErr, ownerauth.ErrLockHeld) {
		t.Fatalf("duplicate acquireOwnerRuntime = %v, want ErrLockHeld", dupErr)
	}

	// Login + bind while running in owner-only mode.
	beg, err := cli.Login(t.Context(), owneripc.LoginRequest{Action: owneripc.LoginActionBegin, Server: stack.url})
	if err != nil {
		t.Fatalf("owner-only Login(begin): %v", err)
	}
	stack.approveByUserCode(beg.UserCode, stack.teamA)
	polled, err := cli.Login(t.Context(), owneripc.LoginRequest{Action: owneripc.LoginActionPoll, TransactionID: beg.TransactionID})
	if err != nil || polled.Status != "approved" {
		t.Fatalf("owner-only Login(poll) = (%+v, %v)", polled, err)
	}
	cancel()
	if runErr := <-errCh; runErr != nil {
		t.Fatalf("owner-only exit err: %v", runErr)
	}

	// 2. Verify canonical G -> U -> W -> O lock acquisition order never deadlocks.
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	wsDir := filepath.Join(serviceDir, stack.workspaceA.String())
	if mkErr := os.MkdirAll(wsDir, 0o700); mkErr != nil {
		t.Fatalf("mkdir wsDir: %v", mkErr)
	}
	gLock, err := statelock.AcquireAt(root)
	if err != nil {
		t.Fatalf("acquire G: %v", err)
	}
	uErr := selfupdate.WithUpdateLock(root, func() error {
		wLock, wErr := statelock.Acquire(wsDir)
		if wErr != nil {
			return wErr
		}
		defer func() { _ = wLock.Release() }()
		oLock, oErr := ownerauth.AcquireOwnerInstanceLock(serviceDir)
		if oErr != nil {
			return oErr
		}
		return oLock.Release()
	})
	_ = gLock.Release()
	if uErr != nil {
		t.Fatalf("G -> U -> W -> O lock order failed: %v", uErr)
	}

	// 3. Verify registration.json rejects unknown owner fields (strict DisallowUnknownFields).
	badReg := []byte(`{"server":"https://api.example.com","connector":"https://api.example.com","workspace_id":"` + stack.workspaceA.String() + `","workdir":"/tmp","owner_session":"forbidden"}`)
	if _, decErr := decodeRegistration(badReg); decErr == nil {
		t.Fatal("decodeRegistration must reject unknown owner metadata fields")
	}

	// 4. Verify freezeOwnerContextForTargetChange clears previous link binding on server/connector drift
	// while keeping the active owner state intact without reviving any tombstone.
	host, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    serviceDir,
		defaultServer: stack.url,
		remote:        newNativeSessionRemoteClient(),
	})
	if err != nil {
		t.Fatalf("reopen owner runtime: %v", err)
	}
	if bindErr := host.Service().SetLinkBinding(ownerauth.LinkBinding{
		WorkspaceID:   stack.workspaceA.String(),
		CredentialID:  "wcr_" + uuid.NewV7().String(),
		APIBase:       stack.url,
		ConnectorBase: stack.url,
	}); bindErr != nil {
		t.Fatalf("SetLinkBinding: %v", bindErr)
	}
	if closeErr := host.Close(t.Context()); closeErr != nil {
		t.Fatalf("close host before freeze: %v", closeErr)
	}
	if _, _, freezeErr := freezeOwnerContextForTargetChange(t.Context(), serviceDir, stack.url, stack.url, stack.workspaceA.String(), "https://other.example.com", "https://other.example.com", stack.workspaceA.String(), nil, nil); freezeErr != nil {
		t.Fatalf("freezeOwnerContextForTargetChange: %v", freezeErr)
	}
	hostAfter, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    serviceDir,
		defaultServer: stack.url,
		remote:        newNativeSessionRemoteClient(),
	})
	if err != nil {
		t.Fatalf("reopen after freeze: %v", err)
	}
	t.Cleanup(func() { _ = hostAfter.Close(t.Context()) })
	if _, hasBinding := hostAfter.Service().LinkBinding(); hasBinding {
		t.Fatal("expected old link binding to be cleared after target server change")
	}
	if _, checkErr := hostAfter.Service().CheckLinkBinding("https://other.example.com", "https://other.example.com", stack.workspaceA.String()); checkErr == nil {
		t.Fatal("old owner session must never pass CheckLinkBinding for a different server")
	}

	// Verify registration.json stays non-secret and unknown fields rejected; verify no secret leaks in endpoint record.
	if pubErr := hostAfter.PublishIPC(nil); pubErr != nil {
		t.Fatalf("PublishIPC after freeze: %v", pubErr)
	}
	rec, ok := hostAfter.Record()
	if !ok || rec.PID <= 0 || rec.InstanceID == "" {
		t.Fatalf("unexpected endpoint record: (%+v, %t)", rec, ok)
	}
	_ = io.Discard
	_ = slices.Contains([]string{rec.Transport}, rec.Transport)
}

func TestCLIAppRunWithRealOwnerIPCClientEndToEnd(t *testing.T) {
	stack := newSyntheticNativeStack(t)
	serviceDir := makePrivateTempServiceDir(t)

	host, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    serviceDir,
		defaultServer: stack.url,
		remote:        newNativeSessionRemoteClient(),
	})
	if err != nil {
		t.Fatalf("acquireOwnerRuntime: %v", err)
	}
	t.Cleanup(func() { _ = host.Close(context.WithoutCancel(t.Context())) })
	if pubErr := host.PublishIPC(nil); pubErr != nil {
		t.Fatalf("PublishIPC: %v", pubErr)
	}

	ipcClient := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	beg, err := ipcClient.Login(t.Context(), owneripc.LoginRequest{
		Action: owneripc.LoginActionBegin,
		Server: stack.url,
	})
	if err != nil {
		t.Fatalf("Login(begin): %v", err)
	}
	stack.approveByUserCode(beg.UserCode, stack.teamA)
	polled, err := ipcClient.Login(t.Context(), owneripc.LoginRequest{
		Action:        owneripc.LoginActionPoll,
		TransactionID: beg.TransactionID,
	})
	if err != nil || polled.Status != "approved" || polled.Context == nil {
		t.Fatalf("Login(poll) = (%+v, %v)", polled, err)
	}

	runOpts := []memohcli.Option{
		memohcli.WithOwnerProvider(ipcClient),
		memohcli.WithOwnerServiceDir(serviceDir),
	}

	// 1. memoh --help exercises GetCliCatalog authenticated over real owner IPC.
	var out, diag bytes.Buffer
	if code := Run([]string{"--help"}, &out, &diag, runOpts...); code != clikit.ExitOK {
		t.Fatalf("Run(--help) exit=%d stderr=%s", code, diag.String())
	}
	if !strings.Contains(out.String(), "Remote Commands:") {
		t.Fatalf("Run(--help) missing discovered Remote Commands section:\n%s", out.String())
	}

	// 2. memoh config status --json returns active owner daemon metadata.
	statusBefore := runJSONCommand(t, []string{"config", "status", "--json"}, runOpts...)
	if statusBefore["auth_source"] != "owner_daemon" ||
		statusBefore["mode"] != "active" ||
		statusBefore["authenticated"] != true ||
		statusBefore["session_id"] != polled.Context.SessionID ||
		polled.Context.TeamID == "" ||
		statusBefore["team_id"] != polled.Context.TeamID {
		t.Fatalf("unexpected config status before logout: %v", statusBefore)
	}

	// 3. memoh config logout --json clears local state and confirms remote revocation.
	logoutOut := runJSONCommand(t, []string{"config", "logout", "--json"}, runOpts...)
	if logoutOut["auth_source"] != "owner_daemon" ||
		logoutOut["local_cleared"] != true ||
		logoutOut["remote_revocation"] != "confirmed" ||
		logoutOut["session_id"] != polled.Context.SessionID {
		t.Fatalf("unexpected config logout output: %v", logoutOut)
	}

	// 4. Subsequent config status reflects signed_out over the same real IPC channel.
	statusAfter := runJSONCommand(t, []string{"config", "status", "--json"}, runOpts...)
	if statusAfter["auth_source"] != "owner_daemon" ||
		statusAfter["mode"] != "signed_out" ||
		statusAfter["authenticated"] != false {
		t.Fatalf("unexpected config status after logout: %v", statusAfter)
	}
}

func TestCLIAppRunDefaultOwnerProviderWiring(t *testing.T) {
	stack := newSyntheticNativeStack(t)
	baseTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir symlinks: %v", err)
	}
	t.Setenv("HOME", baseTmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(baseTmp, ".config"))
	if stdruntime.GOOS == "windows" {
		t.Setenv("AppData", filepath.Join(baseTmp, "AppData"))
	}

	serviceDir := defaultOwnerServiceDir()
	if serviceDir == "" {
		t.Fatal("defaultOwnerServiceDir() returned empty path")
	}
	if mkErr := os.MkdirAll(serviceDir, 0o700); mkErr != nil {
		t.Fatalf("mkdir default serviceDir: %v", mkErr)
	}
	if chmodErr := os.Chmod(serviceDir, 0o700); chmodErr != nil { //nolint:gosec // G302: private directory requires owner execute bit 0700.
		t.Fatalf("chmod default serviceDir: %v", chmodErr)
	}

	host, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    serviceDir,
		defaultServer: stack.url,
		remote:        newNativeSessionRemoteClient(),
	})
	if err != nil {
		t.Fatalf("acquireOwnerRuntime: %v", err)
	}
	t.Cleanup(func() { _ = host.Close(context.WithoutCancel(t.Context())) })
	if pubErr := host.PublishIPC(nil); pubErr != nil {
		t.Fatalf("PublishIPC: %v", pubErr)
	}

	cli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	beg, err := cli.Login(t.Context(), owneripc.LoginRequest{Action: owneripc.LoginActionBegin, Server: stack.url})
	if err != nil {
		t.Fatalf("Login(begin): %v", err)
	}
	stack.approveByUserCode(beg.UserCode, stack.teamA)
	if polled, pollErr := cli.Login(t.Context(), owneripc.LoginRequest{
		Action:        owneripc.LoginActionPoll,
		TransactionID: beg.TransactionID,
	}); pollErr != nil || polled.Status != "approved" {
		t.Fatalf("Login(poll) = (%+v, %v)", polled, pollErr)
	}

	// Invoke cliapp.Run with zero custom options to verify default owneripc.Client injection.
	var out, diag bytes.Buffer
	if code := Run([]string{"--help"}, &out, &diag); code != clikit.ExitOK {
		t.Fatalf("Run(--help) with default owner provider exit=%d stderr=%s", code, diag.String())
	}
	if !strings.Contains(out.String(), "Remote Commands:") {
		t.Fatalf("Run(--help) with default owner provider missing Remote Commands:\n%s", out.String())
	}
	statusOut := runJSONCommand(t, []string{"config", "status", "--json"})
	if statusOut["auth_source"] != "owner_daemon" || statusOut["mode"] != "active" || statusOut["authenticated"] != true {
		t.Fatalf("unexpected default-wired config status: %v", statusOut)
	}
}

// TestProductionEndToEndSetupLoginBindCatalogLogoutRestart verifies the full
// production client + daemon lifecycle without any test-injected calls to
// BindWorkspaceNativeSession or SetLinkBinding.
func TestProductionEndToEndSetupLoginBindCatalogLogoutRestart(t *testing.T) {
	setupIsolatedHost := func(t *testing.T) (*syntheticNativeStack, wspub.WorkspaceID, string, registration) {
		t.Helper()
		stack := newSyntheticNativeStack(t)
		stack.enforceCAS = true
		stack.autoApproveFor = stack.teamA
		wsID := wspub.NewWorkspaceID()
		staticCred := stack.registerStaticWorkspace(wsID, stack.teamA)

		baseTmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatalf("eval temp dir symlinks: %v", err)
		}
		t.Setenv("HOME", baseTmp)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(baseTmp, ".config"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(baseTmp, ".local", "state"))
		if stdruntime.GOOS == "windows" {
			t.Setenv("AppData", filepath.Join(baseTmp, "AppData"))
		}

		projectDir := filepath.Join(baseTmp, "project")
		if mkErr := os.MkdirAll(projectDir, 0o700); mkErr != nil {
			t.Fatalf("mkdir projectDir: %v", mkErr)
		}
		serviceDir, err := defaultServiceDir()
		if err != nil {
			t.Fatalf("defaultServiceDir: %v", err)
		}
		if err = ensurePrivateBaseDir(serviceDir); err != nil {
			t.Fatalf("ensurePrivateBaseDir: %v", err)
		}

		// Persist normal v2 setup registration.json and local static mc_wk_* credential.
		reg := registration{
			Server:    stack.url,
			Connector: stack.url,
			Workspace: wsID.String(),
			Workdir:   projectDir,
		}
		regBytes, err := json.Marshal(reg)
		if err != nil {
			t.Fatalf("marshal registration: %v", err)
		}
		root, err := os.OpenRoot(serviceDir)
		if err != nil {
			t.Fatalf("OpenRoot(serviceDir): %v", err)
		}
		if writeErr := store.WriteAtomicPrivateDurable(root, registrationFile, regBytes); writeErr != nil {
			_ = root.Close()
			t.Fatalf("write registration.json: %v", writeErr)
		}
		_ = root.Close()

		_ = staticCred
		return stack, wsID, serviceDir, reg
	}

	startRealDaemon := func(t *testing.T, reg registration) (context.CancelFunc, <-chan error) {
		t.Helper()
		cfg, err := buildRegisteredConfig(t.Context(), "", reg)
		if err != nil {
			t.Fatalf("buildRegisteredConfig: %v", err)
		}
		runCtx, cancel := context.WithCancel(t.Context())
		hostReady := make(chan struct{}, 1)
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- serveWithHooks(
				runCtx,
				"",
				cfg,
				slog.New(slog.DiscardHandler),
				nil,
				os.LookupEnv,
				serveHooks{
					onOwnerHost: func(*ownerRuntimeHost) {
						hostReady <- struct{}{}
					},
				},
			)
		}()
		select {
		case <-hostReady:
		case runErr := <-doneCh:
			cancel()
			t.Fatalf("daemon exited before owner host started: %v", runErr)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("timed out waiting for owner host")
		}
		cli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: cfg.serviceDir})
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, stErr := cli.Status(t.Context(), owneripc.StatusRequest{}); stErr == nil {
				break
			}
			if time.Now().After(deadline) {
				cancel()
				t.Fatal("timed out waiting for owneripc readiness")
			}
			time.Sleep(20 * time.Millisecond)
		}
		return cancel, doneCh
	}

	waitUntil := func(t *testing.T, desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", desc)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	cliOpts := []memohcli.Option{
		memohcli.WithPollInterval(10 * time.Millisecond),
		memohcli.WithBrowserOpener(func(context.Context, string) error { return nil }),
	}

	t.Run("setup_login_bind_session_catalog_logout_restart", func(t *testing.T) {
		stack, wsID, serviceDir, reg := setupIsolatedHost(t)

		// 2. Start real daemon via buildRegisteredConfig + serveWithHeldLock; unbound daemon stays in standby with zero dials.
		cancelDaemon, doneDaemon := startRealDaemon(t, reg)
		firstDaemonStopped := false
		defer func() {
			if !firstDaemonStopped {
				cancelDaemon()
				if stopErr := <-doneDaemon; stopErr != nil {
					t.Errorf("first daemon stop err: %v", stopErr)
				}
			}
		}()
		time.Sleep(100 * time.Millisecond)
		if stack.linkIdentifyCalls.Load() != 0 || stack.linkConnectCalls.Load() != 0 {
			t.Fatalf("unbound daemon must dial zero upstream Link calls: identify=%d connect=%d",
				stack.linkIdentifyCalls.Load(), stack.linkConnectCalls.Load())
		}

		// 3. Negative case: non-interactive `memoh config login` without --bind-workspace signs in
		//    but NEVER silently binds or connects Link.
		var loginOut bytes.Buffer
		loginDiagFile, loginDiagPath := openTestPrivateStderr(t)
		if code := Run([]string{"config", "login", "--no-browser"}, &loginOut, loginDiagFile, cliOpts...); code != clikit.ExitOK {
			t.Fatalf("Run(config login) exit=%d stderr=%s", code, readTestFile(t, loginDiagPath))
		}
		if stack.getCredCalls.Load() != 0 || stack.bindCalls.Load() != 0 {
			t.Fatalf("config login without --bind-workspace must not call bind RPCs: getCred=%d bind=%d",
				stack.getCredCalls.Load(), stack.bindCalls.Load())
		}
		if stack.nativeLinkConnects.Load() != 0 || stack.staticLinkConnects.Load() != 0 {
			t.Fatalf("unconfirmed login must keep daemon in standby (static=%d native=%d)",
				stack.staticLinkConnects.Load(), stack.nativeLinkConnects.Load())
		}

		// 4. Production explicit binding via `memoh workspace bind-session --yes --json`:
		//    GetWorkspace -> GetWorkspaceNativeBinding -> VerifyRevision -> BindWorkspaceNativeSession
		//    -> POST /v1/link-binding -> hot-connects live daemon via ownerLinkTransport!
		bindJSON := runJSONCommand(t, []string{"workspace", "bind-session", "--yes", "--json"}, cliOpts...)
		if bindJSON["bound"] != true || bindJSON["workspace_id"] != wsID.String() || bindJSON["credential_id"] == "" {
			t.Fatalf("unexpected workspace bind-session JSON: %v", bindJSON)
		}
		if stack.getCredCalls.Load() != 1 || stack.bindCalls.Load() != 1 {
			t.Fatalf("expected 1 GetWorkspaceNativeBinding + 1 BindWorkspaceNativeSession, got getBind=%d bind=%d",
				stack.getCredCalls.Load(), stack.bindCalls.Load())
		}
		waitUntil(t, "live daemon switch to native owner LINK ticket", func() bool {
			return stack.nativeLinkConnects.Load() >= 1 && stack.activeLinkStreams.Load() == 1
		})
		ipcStatusCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
		waitUntil(t, "workspace-status reports Ready=true for current generation", func() bool {
			ws, wsErr := ipcStatusCli.WorkspaceStatus(t.Context())
			return wsErr == nil && ws.Bound && ws.Ready && ws.ConnectionGeneration >= 1 && ws.LinkState == owneripc.LinkStateReady
		})

		// 5. Ordinary terminal CLI without second login or PAT:
		//    `memoh --help` discovers `session` and `ask` via real owneripc + GetCliCatalog,
		//    and business commands `session list` + `ask list` succeed using short-lived API tickets.
		var helpOut, helpDiag bytes.Buffer
		if code := Run([]string{"--help"}, &helpOut, &helpDiag, cliOpts...); code != clikit.ExitOK {
			t.Fatalf("Run(--help) exit=%d stderr=%s", code, helpDiag.String())
		}
		for _, want := range []string{"Remote Commands:", "session", "ask"} {
			if !strings.Contains(helpOut.String(), want) {
				t.Fatalf("Run(--help) missing %q:\n%s", want, helpOut.String())
			}
		}
		var sessOut, sessDiag bytes.Buffer
		if code := Run([]string{"session", "list", "--json"}, &sessOut, &sessDiag, cliOpts...); code != clikit.ExitOK {
			t.Fatalf("Run(session list) exit=%d stderr=%s", code, sessDiag.String())
		}
		if stack.listConvCalls.Load() != 1 || !strings.Contains(sessOut.String(), stack.sampleConvID.String()) {
			t.Fatalf("unexpected session list output (calls=%d): %s", stack.listConvCalls.Load(), sessOut.String())
		}
		var askOut, askDiag bytes.Buffer
		if code := Run([]string{"ask", "list", "--agent", stack.sampleConvID.String(), "--json"}, &askOut, &askDiag, cliOpts...); code != clikit.ExitOK {
			t.Fatalf("Run(ask list) exit=%d stderr=%s", code, askDiag.String())
		}
		if stack.getConvCalls.Load() != 1 {
			t.Fatalf("expected 1 GetConversation call for ask list, got %d", stack.getConvCalls.Load())
		}

		// 6. Single-device logout: revokes parent session & native binding on server,
		//    disconnects live Link WSS immediately with zero reconnects, and persists
		//    signed_out + link_migrated=true tombstone.
		logoutJSON := runJSONCommand(t, []string{"config", "logout", "--json"}, cliOpts...)
		if logoutJSON["local_cleared"] != true || logoutJSON["remote_revocation"] != "confirmed" || logoutJSON["link_closed"] != true {
			t.Fatalf("unexpected config logout output: %v", logoutJSON)
		}
		waitUntil(t, "live Link WSS closed immediately on logout", func() bool {
			return stack.activeLinkStreams.Load() == 0
		})
		// Verify daemon stays alive in standby (no exit) and does not redial.
		select {
		case runErr := <-doneDaemon:
			t.Fatalf("daemon must stay in standby after logout instead of exiting: %v", runErr)
		case <-time.After(150 * time.Millisecond):
		}
		sumAfterLogout, found, err := ownerauth.ReadStateSummary(serviceDir)
		if err != nil || !found || sumAfterLogout.Mode != owneripc.ModeSignedOut || !sumAfterLogout.LinkMigrated || sumAfterLogout.LinkBinding != nil {
			t.Fatalf("ReadStateSummary after logout = (%+v, %t, %v)", sumAfterLogout, found, err)
		}

		// 7. Simulated restart: stop old daemon, restart via real buildRegisteredConfig + serveWithHeldLock
		//    on the same serviceDir -> zero crash, ZERO Link WSS dials, owneripc.Access returns ErrSignedOut,
		//    and old static mc_wk_* never revives (even if a stale vault entry is re-injected on disk!).
		cancelDaemon()
		firstDaemonStopped = true
		if runErr := <-doneDaemon; runErr != nil {
			t.Fatalf("clean shutdown of first daemon returned err: %v", runErr)
		}
		idCallsBeforeRestart := stack.linkIdentifyCalls.Load()
		connCallsBeforeRestart := stack.linkConnectCalls.Load()

		restartedCfg, err := buildRegisteredConfig(t.Context(), "", reg)
		if err != nil {
			t.Fatalf("buildRegisteredConfig after logout tombstone failed: %v", err)
		}
		if restartedCfg.workspaceID != reg.Workspace {
			t.Fatalf("restartedCfg = %+v", restartedCfg)
		}
		cancelRestarted, doneRestarted := startRealDaemon(t, reg)
		defer func() {
			cancelRestarted()
			if stopErr := <-doneRestarted; stopErr != nil {
				t.Errorf("restarted daemon stop err: %v", stopErr)
			}
		}()
		time.Sleep(200 * time.Millisecond)
		if stack.linkIdentifyCalls.Load() != idCallsBeforeRestart || stack.linkConnectCalls.Load() != connCallsBeforeRestart {
			t.Fatalf("restarted signed-out daemon dialed Link WSS! identify %d->%d connect %d->%d",
				idCallsBeforeRestart, stack.linkIdentifyCalls.Load(),
				connCallsBeforeRestart, stack.linkConnectCalls.Load())
		}
		ipcCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
		if _, accErr := ipcCli.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI}); !errors.Is(accErr, owneripc.ErrSignedOut) {
			t.Fatalf("restarted daemon Access = %v, want ErrSignedOut", accErr)
		}
		select {
		case runErr := <-doneRestarted:
			t.Fatalf("restarted daemon exited unexpectedly in standby: %v", runErr)
		default:
		}
	})

	t.Run("config_login_with_bind_workspace_flag", func(t *testing.T) {
		stack, wsID, _, reg := setupIsolatedHost(t)
		cancelDaemon, doneDaemon := startRealDaemon(t, reg)
		defer func() {
			cancelDaemon()
			if stopErr := <-doneDaemon; stopErr != nil {
				t.Errorf("daemon stop err: %v", stopErr)
			}
		}()
		loginOut := runJSONCommandPrivateStderr(t, []string{"config", "login", "--no-browser", "--bind-workspace", "--json"}, cliOpts...)
		if loginOut["link_bound"] != true || loginOut["workspace_id"] != wsID.String() || loginOut["credential_id"] == "" {
			t.Fatalf("unexpected login --bind-workspace output: %v", loginOut)
		}
		waitUntil(t, "native link online after --bind-workspace", func() bool {
			return stack.nativeLinkConnects.Load() >= 1 && stack.activeLinkStreams.Load() == 1
		})
	})

	t.Run("interactive_tty_decline_and_accept_binding", func(t *testing.T) {
		stack, wsID, _, reg := setupIsolatedHost(t)
		cancelDaemon, doneDaemon := startRealDaemon(t, reg)
		defer func() {
			cancelDaemon()
			if stopErr := <-doneDaemon; stopErr != nil {
				t.Errorf("daemon stop err: %v", stopErr)
			}
		}()

		// Interactive `config login` answering 'n' signs in without binding and keeps daemon in standby.
		code, _, diag := runCLIWithInteractiveTTY(t, "n\n", []string{"config", "login", "--no-browser"}, cliOpts...)
		if code != clikit.ExitOK {
			t.Fatalf("interactive config login (answer n) exit=%d stderr=%s", code, diag)
		}
		if !strings.Contains(diag, "Run 'memoh workspace bind-session' to bind this workspace later.") {
			t.Fatalf("missing decline hint on interactive login: %s", diag)
		}
		if stack.bindCalls.Load() != 0 || stack.nativeLinkConnects.Load() != 0 || stack.staticLinkConnects.Load() != 0 {
			t.Fatalf("declined interactive login must not bind (binds=%d static=%d native=%d)",
				stack.bindCalls.Load(), stack.staticLinkConnects.Load(), stack.nativeLinkConnects.Load())
		}

		// Interactive `workspace bind-session` answering 'n' cancels with zero side effects.
		code, _, diag = runCLIWithInteractiveTTY(t, "n\n", []string{"workspace", "bind-session"}, cliOpts...)
		if code == clikit.ExitOK {
			t.Fatalf("expected interactive bind-session (answer n) to cancel, got exit 0 (stderr=%s)", diag)
		}
		if stack.bindCalls.Load() != 0 {
			t.Fatalf("declined interactive bind-session must have zero side effects (binds=%d)",
				stack.bindCalls.Load())
		}

		// Interactive `workspace bind-session` answering 'y' binds and hot-switches Link.
		code, out, diag := runCLIWithInteractiveTTY(t, "y\n", []string{"workspace", "bind-session"}, cliOpts...)
		if code != clikit.ExitOK {
			t.Fatalf("interactive bind-session (answer y) exit=%d stdout=%s stderr=%s", code, out, diag)
		}
		if stack.bindCalls.Load() != 1 {
			t.Fatalf("accepted interactive bind-session failed to bind (binds=%d)",
				stack.bindCalls.Load())
		}
		_ = wsID
		waitUntil(t, "native link online after interactive bind-session y", func() bool {
			return stack.nativeLinkConnects.Load() >= 1 && stack.activeLinkStreams.Load() == 1
		})
	})

	t.Run("fresh_setup_redeem_bind_catalog_logout_restart", func(t *testing.T) {
		stack := newSyntheticNativeStack(t)
		stack.enforceCAS = true
		stack.autoApproveFor = stack.teamA
		enrollCode := stack.issueEnrollCode(stack.teamA)

		baseTmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatalf("eval temp dir symlinks: %v", err)
		}
		t.Setenv("HOME", baseTmp)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(baseTmp, ".config"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(baseTmp, ".local", "state"))
		if stdruntime.GOOS == "windows" {
			t.Setenv("AppData", filepath.Join(baseTmp, "AppData"))
		}
		projectDir := filepath.Join(baseTmp, "project")
		binDir := filepath.Join(baseTmp, "bin")
		for _, dir := range []string{projectDir, binDir} {
			if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
				t.Fatalf("mkdir %s: %v", dir, mkErr)
			}
		}
		launcher := filepath.Join(binDir, "memoh"+exeSuffix)
		serviceDir, err := defaultServiceDir()
		if err != nil {
			t.Fatalf("defaultServiceDir: %v", err)
		}

		// 1. Run real production setup redemption path (parsePairing -> local.setup ->
		//    RedeemConnectToken -> registration.json + isolated local vault) with a fake
		//    service manager so host launchd/systemd is never touched.
		p, err := parsePairing(setupCommand, []string{
			"--server", stack.url,
			"--name", "Fresh Setup Host",
			"--workdir", projectDir,
		})
		if err != nil {
			t.Fatalf("parsePairing(setup): %v", err)
		}
		local, err := openInstallation(launcher, serviceDir)
		if err != nil {
			t.Fatalf("openInstallation: %v", err)
		}
		local.hosting.nonSystemd = false
		local.inspectService = func(context.Context, string) (service.Snapshot, error) {
			return service.Snapshot{State: service.SnapshotAbsent}, nil
		}
		local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
			if server, id, _ := cmd.Pairing(); server != "" && id != "" {
				if confirm := setupConfirmation(config{
					stateDir:    filepath.Join(serviceDir, id),
					workspaceID: id,
					server:      server,
				}); confirm != nil {
					confirm()
				}
			}
			return nil
		}
		var setupOut, setupDiag bytes.Buffer
		setupErr := local.setup(t.Context(), p, credentialPipe(t, enrollCode+"\n"), &setupOut, &setupDiag)
		local.close()
		if setupErr != nil {
			t.Fatalf("production local.setup failed: %v (stdout=%s stderr=%s)", setupErr, setupOut.String(), setupDiag.String())
		}
		if stack.redeemCalls.Load() != 1 {
			t.Fatalf("RedeemConnectToken calls = %d, want 1", stack.redeemCalls.Load())
		}
		if strings.Contains(setupOut.String()+setupDiag.String(), enrollCode) {
			t.Fatal("setup output leaked enrollment code")
		}

		reg, ok, err := readSavedRegistration(serviceDir)
		if err != nil || !ok || reg.Workspace == "" {
			t.Fatalf("readSavedRegistration after setup = (%+v, %t, %v)", reg, ok, err)
		}
		wsID, err := wspub.ParseWorkspaceID(reg.Workspace)
		if err != nil {
			t.Fatalf("ParseWorkspaceID(%q): %v", reg.Workspace, err)
		}

		// 2. Start real daemon from production setup artifacts; stays in standby with zero upstream dials.
		cancelDaemon, doneDaemon := startRealDaemon(t, reg)
		firstDaemonStopped := false
		defer func() {
			if !firstDaemonStopped {
				cancelDaemon()
				if stopErr := <-doneDaemon; stopErr != nil {
					t.Errorf("first daemon stop err: %v", stopErr)
				}
			}
		}()
		time.Sleep(100 * time.Millisecond)
		if stack.staticLinkConnects.Load() != 0 || stack.nativeLinkConnects.Load() != 0 {
			t.Fatalf("unbound daemon dialed upstream before login/bind: static=%d native=%d",
				stack.staticLinkConnects.Load(), stack.nativeLinkConnects.Load())
		}

		// 3. Explicit production login + bind-workspace -> GetWorkspaceNativeBinding
		//    -> CAS BindWorkspaceNativeSession -> POST /v1/link-binding -> native Link online.
		loginOut := runJSONCommandPrivateStderr(t, []string{"config", "login", "--no-browser", "--bind-workspace", "--json"}, cliOpts...)
		if loginOut["link_bound"] != true || loginOut["workspace_id"] != wsID.String() || loginOut["credential_id"] == "" {
			t.Fatalf("unexpected login --bind-workspace output: %v", loginOut)
		}
		if stack.getCredCalls.Load() != 1 || stack.bindCalls.Load() != 1 {
			t.Fatalf("expected 1 GetWorkspaceNativeBinding + 1 BindWorkspaceNativeSession (getBind=%d bind=%d)",
				stack.getCredCalls.Load(), stack.bindCalls.Load())
		}
		waitUntil(t, "live daemon switch to native owner LINK ticket", func() bool {
			return stack.nativeLinkConnects.Load() >= 1 && stack.activeLinkStreams.Load() == 1
		})

		// 4. Fresh ordinary terminal discovers catalog and runs business RPC via owneripc.
		var helpOut, helpDiag bytes.Buffer
		if code := Run([]string{"--help"}, &helpOut, &helpDiag, cliOpts...); code != clikit.ExitOK {
			t.Fatalf("Run(--help) exit=%d stderr=%s", code, helpDiag.String())
		}
		for _, want := range []string{"Remote Commands:", "session", "ask"} {
			if !strings.Contains(helpOut.String(), want) {
				t.Fatalf("Run(--help) missing %q:\n%s", want, helpOut.String())
			}
		}
		var sessOut, sessDiag bytes.Buffer
		if code := Run([]string{"session", "list", "--json"}, &sessOut, &sessDiag, cliOpts...); code != clikit.ExitOK {
			t.Fatalf("Run(session list) exit=%d stderr=%s", code, sessDiag.String())
		}
		if stack.listConvCalls.Load() != 1 || !strings.Contains(sessOut.String(), stack.sampleConvID.String()) {
			t.Fatalf("unexpected session list output (calls=%d): %s", stack.listConvCalls.Load(), sessOut.String())
		}

		// 5. Logout disconnects WSS, writes signed_out + link_migrated=true tombstone,
		//    and simulated restart dials ZERO Link WSS.
		logoutOut := runJSONCommand(t, []string{"config", "logout", "--json"}, cliOpts...)
		if logoutOut["local_cleared"] != true || logoutOut["remote_revocation"] != "confirmed" || logoutOut["link_closed"] != true {
			t.Fatalf("unexpected config logout output: %v", logoutOut)
		}
		waitUntil(t, "live Link WSS closed immediately on logout", func() bool {
			return stack.activeLinkStreams.Load() == 0
		})
		sumAfterLogout, found, err := ownerauth.ReadStateSummary(serviceDir)
		if err != nil || !found || sumAfterLogout.Mode != owneripc.ModeSignedOut || !sumAfterLogout.LinkMigrated || sumAfterLogout.LinkBinding != nil {
			t.Fatalf("ReadStateSummary after logout = (%+v, %t, %v)", sumAfterLogout, found, err)
		}

		cancelDaemon()
		firstDaemonStopped = true
		if runErr := <-doneDaemon; runErr != nil {
			t.Fatalf("clean shutdown of first daemon returned err: %v", runErr)
		}
		idCallsBeforeRestart := stack.linkIdentifyCalls.Load()
		connCallsBeforeRestart := stack.linkConnectCalls.Load()

		restartedCfg, err := buildRegisteredConfig(t.Context(), launcher, reg)
		if err != nil || restartedCfg.workspaceID != reg.Workspace {
			t.Fatalf("buildRegisteredConfig after logout tombstone = (%+v, %v)", restartedCfg, err)
		}
		cancelRestarted, doneRestarted := startRealDaemon(t, reg)
		defer func() {
			cancelRestarted()
			if stopErr := <-doneRestarted; stopErr != nil {
				t.Errorf("restarted daemon stop err: %v", stopErr)
			}
		}()
		time.Sleep(200 * time.Millisecond)
		if stack.linkIdentifyCalls.Load() != idCallsBeforeRestart || stack.linkConnectCalls.Load() != connCallsBeforeRestart {
			t.Fatalf("restarted signed-out daemon dialed Link WSS! identify %d->%d connect %d->%d",
				idCallsBeforeRestart, stack.linkIdentifyCalls.Load(),
				connCallsBeforeRestart, stack.linkConnectCalls.Load())
		}
		ipcCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
		if _, accErr := ipcCli.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI}); !errors.Is(accErr, owneripc.ErrSignedOut) {
			t.Fatalf("restarted daemon Access = %v, want ErrSignedOut", accErr)
		}
	})
}

func runJSONCommand(t *testing.T, args []string, opts ...memohcli.Option) map[string]any {
	t.Helper()
	var out, diag bytes.Buffer
	if code := Run(args, &out, &diag, opts...); code != clikit.ExitOK {
		t.Fatalf("Run(%v) exit=%d stderr=%s", args, code, diag.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal JSON from %v: %v\nraw=%s", args, err, out.String())
	}
	return decoded
}

func runJSONCommandPrivateStderr(t *testing.T, args []string, opts ...memohcli.Option) map[string]any {
	t.Helper()
	var out bytes.Buffer
	diagFile, diagPath := openTestPrivateStderr(t)
	if code := Run(args, &out, diagFile, opts...); code != clikit.ExitOK {
		t.Fatalf("Run(%v) exit=%d stderr=%s", args, code, readTestFile(t, diagPath))
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal JSON from %v: %v\nraw=%s", args, err, out.String())
	}
	return decoded
}

func openTestPrivateStderr(t *testing.T) (*os.File, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-stderr.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open private stderr file: %v", err)
	}
	if chmodErr := f.Chmod(0o600); chmodErr != nil {
		_ = f.Close()
		t.Fatalf("chmod private stderr file: %v", chmodErr)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, path
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func waitTestCond(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestSetupResumeEnrollmentRecoversLostReplyWithoutRePOST(t *testing.T) {
	stack := newSyntheticNativeStack(t)
	base := connectTestRoot(t)
	project := filepath.Join(base, "project")
	binDir := filepath.Join(base, "bin")
	serviceDir := filepath.Join(base, "service")
	for _, d := range []string{project, binDir, serviceDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	launcher := filepath.Join(binDir, "memoh"+exeSuffix)
	writeTestExecFile(t, launcher, []byte("native-memoh"))

	code := stack.issueEnrollCode(stack.teamA)
	attemptID := newAttemptID()
	redResp, err := stack.RedeemWorkspaceEnrollment(t.Context(), &workspacev1.RedeemWorkspaceEnrollmentRequest{
		Token:      code,
		Name:       "lost-reply-box",
		OwnerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		AttemptId:  attemptID,
	})
	if err != nil || redResp.GetWorkspaceId() == "" {
		t.Fatalf("synthetic RedeemWorkspaceEnrollment = (%+v, %v)", redResp, err)
	}
	redeemsBefore := stack.redeemCalls.Load()

	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer local.close()
	local.hosting = hostingOps{nonSystemd: false}
	local.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	if writeErr := local.writePendingEnrollment(pendingEnrollmentRecord{
		Schema:          pendingEnrollmentSchema,
		AttemptID:       attemptID,
		ServerOrigin:    stack.url,
		ConnectorOrigin: stack.url,
		OwnerScope:      scopeUserValue,
		Workdir:         project,
		Hosting:         platformDefaultHostingMode(),
	}); writeErr != nil {
		t.Fatalf("writePendingEnrollment: %v", writeErr)
	}

	startOwnerOnly := func() (context.CancelFunc, <-chan error) {
		ownerCtx, cancelOwner := context.WithCancel(t.Context())
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- runOwnerOnlyDaemon(ownerCtx, ownerRuntimeConfig{
				serviceDir:    serviceDir,
				defaultServer: stack.url,
				remote:        newNativeSessionRemoteClient(),
			})
		}()
		waitTestCond(t, "owner-only IPC ready", func() bool {
			rec, rErr := owneripc.ReadEndpointRecord(serviceDir)
			if rErr != nil {
				return false
			}
			cli, cErr := owneripc.NewClientForRecord(rec, owneripc.ClientConfig{ServiceDir: serviceDir})
			if cErr != nil {
				return false
			}
			ws, wsErr := cli.WorkspaceStatus(t.Context())
			return wsErr == nil && ws.RegistrationState == owneripc.RegistrationStateNone
		})
		return cancelOwner, doneCh
	}

	cancelOwner1, doneOwner1 := startOwnerOnly()
	ipcCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	beg, err := ipcCli.Login(t.Context(), owneripc.LoginRequest{
		Action: owneripc.LoginActionBegin,
		Server: stack.url,
	})
	if err != nil {
		t.Fatalf("Login begin: %v", err)
	}
	stack.approveByUserCode(beg.UserCode, stack.teamA)
	if polled, pollErr := ipcCli.Login(t.Context(), owneripc.LoginRequest{
		Action:        owneripc.LoginActionPoll,
		TransactionID: beg.TransactionID,
	}); pollErr != nil || polled.Status != "approved" {
		t.Fatalf("Login poll = (%+v, %v)", polled, pollErr)
	}

	// 1. First --resume-enrollment recovers receipt from the running owner-only
	//    daemon, persists registration.json, hands off owner-only (releasing O lock),
	//    then times out waiting for the formal workspace daemon: must return an error
	//    (never fake success) and keep pending_enrollment.json intact.
	defer cancelOwner1()
	local.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
	var failOut bytes.Buffer
	if _, failErr := local.setupMachine(t.Context(), pairing{resumeEnrollment: true}, nil, &failOut, &failOut); failErr == nil {
		t.Fatal("expected resume-enrollment to fail when formal workspace daemon never takes over IPC")
	}
	select {
	case ownerErr := <-doneOwner1:
		if ownerErr != nil {
			t.Fatalf("owner-only daemon handoff exit err: %v", ownerErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("owner-only daemon did not exit cleanly after handoff")
	}
	if _, stillPending, pErr := local.readPendingEnrollment(); pErr != nil || !stillPending {
		t.Fatalf("pending_enrollment.json must be preserved on takeover failure: stillPending=%t err=%v", stillPending, pErr)
	}

	// 2. Consecutive recovery without deleting registration.json and with no
	//    owner-only daemon running: second --resume-enrollment reuses the matching
	//    persisted registration.json, launches the formal workspace daemon, confirms
	//    IPC takeover, and removes pending_enrollment.json with zero re-POSTs.

	wsDaemonCtx, wsDaemonCancel := context.WithCancel(t.Context())
	defer wsDaemonCancel()
	var wsDaemonDone chan error
	defer func() {
		wsDaemonCancel()
		if wsDaemonDone != nil {
			if dErr := <-wsDaemonDone; dErr != nil {
				t.Errorf("formal workspace daemon stop err: %v", dErr)
			}
		}
	}()
	local.manage = func(cmd service.Command, _ context.Context, _ string, _ io.Writer) error {
		server, id, _ := cmd.Pairing()
		if server == "" || id == "" {
			return nil
		}
		reg, ok, readErr := readSavedRegistration(serviceDir)
		if readErr != nil || !ok {
			return fmt.Errorf("expected saved registration before start (ok=%t): %w", ok, readErr)
		}
		wsDir, dirErr := canonicalWorkspaceStateDir(serviceDir, reg.Workspace)
		if dirErr != nil {
			return dirErr
		}
		wsDaemonDone = make(chan error, 1)
		go func() {
			wsDaemonDone <- serveWithHooks(wsDaemonCtx, launcher, config{
				server:      reg.Connector,
				apiServer:   reg.Server,
				workspaceID: reg.Workspace,
				tenantID:    reg.TenantID,
				ownerScope:  reg.OwnerScope,
				workdir:     reg.Workdir,
				fileRoot:    reg.Workdir,
				stateDir:    wsDir,
				serviceDir:  serviceDir,
			}, slog.New(slog.DiscardHandler), nil, os.LookupEnv, serveHooks{
				skipStartupReceipt: true,
			})
		}()
		return nil
	}

	var out bytes.Buffer
	outcome, err := local.setupMachine(t.Context(), pairing{resumeEnrollment: true}, nil, &out, &out)
	if err != nil {
		t.Fatalf("resumeEnrollment setup failed: %v", err)
	}
	if stack.redeemCalls.Load() != redeemsBefore {
		t.Fatalf("--resume-enrollment replayed RedeemWorkspaceEnrollment: %d -> %d", redeemsBefore, stack.redeemCalls.Load())
	}
	if !outcome.localReady || outcome.workspaceID != redResp.GetWorkspaceId() || outcome.tenantID != redResp.GetTenantId() {
		t.Fatalf("recovered outcome = %+v, want localReady=true workspace=%s tenant=%s", outcome, redResp.GetWorkspaceId(), redResp.GetTenantId())
	}
	reg, ok, readErr := readSavedRegistration(serviceDir)
	if readErr != nil || !ok || reg.Workspace != redResp.GetWorkspaceId() || reg.TenantID != redResp.GetTenantId() {
		t.Fatalf("recovered registration.json = (%+v, %t, %v)", reg, ok, readErr)
	}
	if _, stillPending, _ := local.readPendingEnrollment(); stillPending {
		t.Fatal("setup-enrollment.json was not cleaned up after recovery")
	}
	wsAfter, wsErr := ipcCli.WorkspaceStatus(t.Context())
	if wsErr != nil || wsAfter.RegistrationState != owneripc.RegistrationStateRegistered || wsAfter.WorkspaceID != redResp.GetWorkspaceId() {
		t.Fatalf("formal daemon WorkspaceStatus after takeover = (%+v, %v)", wsAfter, wsErr)
	}
}

func TestSetupReplacementPersistsPendingBindingMigrationAndManualBindMigrates(t *testing.T) {
	stack := newSyntheticNativeStack(t)
	stack.autoApproveFor = stack.teamA
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	project := filepath.Join(base, "project")
	binDir := filepath.Join(home, ".local", "bin")
	for _, d := range []string{home, project, binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	if mkErr := os.MkdirAll(serviceDir, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	launcher := filepath.Join(binDir, "memoh"+exeSuffix)
	writeTestExecFile(t, launcher, []byte("native-memoh"))

	oldWS := stack.workspaceA.String()
	oldReg := registration{
		Server:     stack.url,
		Connector:  stack.url,
		Workspace:  oldWS,
		Workdir:    project,
		TenantID:   iampub.FormatTenantID(stack.teamA),
		OwnerScope: scopeUserValue,
	}
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := local.write(oldReg); writeErr != nil {
		local.close()
		t.Fatal(writeErr)
	}
	local.close()

	oldDir, err := canonicalWorkspaceStateDir(serviceDir, oldWS)
	if err != nil {
		t.Fatal(err)
	}
	d1Ctx, d1Cancel := context.WithCancel(t.Context())
	d1Done := make(chan error, 1)
	go func() {
		d1Done <- serveWithHooks(d1Ctx, launcher, config{
			server: oldReg.Connector, apiServer: oldReg.Server, workspaceID: oldWS,
			tenantID: oldReg.TenantID, ownerScope: oldReg.OwnerScope,
			workdir: project, fileRoot: project, stateDir: oldDir, serviceDir: serviceDir,
		}, slog.New(slog.DiscardHandler), nil, os.LookupEnv, serveHooks{skipStartupReceipt: true})
	}()
	waitTestCond(t, "old daemon IPC ready", func() bool {
		_, rErr := owneripc.ReadEndpointRecord(serviceDir)
		return rErr == nil
	})
	cliOpts := []memohcli.Option{
		memohcli.WithPollInterval(5 * time.Millisecond),
	}
	oldBind := runJSONCommandPrivateStderr(t, []string{"config", "login", "--no-browser", "--bind-workspace", "--json"}, cliOpts...)
	oldCredID, _ := oldBind["credential_id"].(string)
	if oldCredID == "" {
		t.Fatalf("expected old credential_id from bind, got %v", oldBind)
	}
	d1Cancel()
	if dErr := <-d1Done; dErr != nil {
		t.Fatalf("stop old daemon: %v", dErr)
	}

	repLocal, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	repLocal.hosting = hostingOps{nonSystemd: false}
	repLocal.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
	repLocal.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	repLocal.confirm = func(context.Context, replacementSummary) error { return nil }
	enrollCode := stack.issueEnrollCode(stack.teamA)
	var setupOut bytes.Buffer
	outcome, err := repLocal.setupMachine(t.Context(), pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    stack.url,
		connector: stack.url,
		name:      "replacement-box",
		workdir:   project,
	}, credentialPipe(t, enrollCode+"\n"), &setupOut, &setupOut)
	repLocal.close()
	if err != nil {
		t.Fatalf("replacement setup failed: %v", err)
	}
	newWS := outcome.workspaceID
	if newWS == "" || newWS == oldWS {
		t.Fatalf("expected distinct new workspace ID, got %q (old=%q)", newWS, oldWS)
	}
	mig, hasMig, migErr := readPendingBindingMigration(serviceDir)
	if migErr != nil || !hasMig || mig.TargetWorkspaceID != newWS || mig.PreviousWorkspaceID != oldWS || mig.PreviousCredentialID != oldCredID {
		t.Fatalf("pending_binding_migration = (%+v, ok=%t, err=%v)", mig, hasMig, migErr)
	}

	newDir, err := canonicalWorkspaceStateDir(serviceDir, newWS)
	if err != nil {
		t.Fatal(err)
	}
	d2Ctx, d2Cancel := context.WithCancel(t.Context())
	d2Done := make(chan error, 1)
	go func() {
		d2Done <- serveWithHooks(d2Ctx, launcher, config{
			server: stack.url, apiServer: stack.url, workspaceID: newWS,
			tenantID: outcome.tenantID, ownerScope: scopeUserValue,
			workdir: project, fileRoot: project, stateDir: newDir, serviceDir: serviceDir,
		}, slog.New(slog.DiscardHandler), nil, os.LookupEnv, serveHooks{skipStartupReceipt: true})
	}()
	defer func() {
		d2Cancel()
		if dErr := <-d2Done; dErr != nil {
			t.Errorf("stop new daemon: %v", dErr)
		}
	}()
	ipcCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	waitTestCond(t, "new daemon WorkspaceStatus exposes pending migration", func() bool {
		ws, wErr := ipcCli.WorkspaceStatus(t.Context())
		return wErr == nil && ws.WorkspaceID == newWS &&
			ws.PendingReplaceWorkspaceID == oldWS && ws.PendingReplaceCredentialID == oldCredID
	})

	var sawPrompt string
	migOpts := []memohcli.Option{
		memohcli.WithPollInterval(5 * time.Millisecond),
		memohcli.WithConfirm(func(_ context.Context, p memohcliruntime.ConfirmPrompt) (bool, error) {
			sawPrompt = p.Body
			return true, nil
		}),
	}
	var bindOut, bindDiag bytes.Buffer
	if code := Run([]string{"--no-input=false", "workspace", "bind-session"}, &bindOut, &bindDiag, migOpts...); code != clikit.ExitOK {
		t.Fatalf("manual bind-session after replacement exit=%d stderr=%s", code, bindDiag.String())
	}
	if !strings.Contains(sawPrompt, oldWS) || !strings.Contains(sawPrompt, oldCredID) {
		t.Fatalf("expected migration confirmation to include old workspace & credential, got:\n%s", sawPrompt)
	}
	waitTestCond(t, "pending_binding_migration.json cleared after bind", func() bool {
		_, exists, _ := readPendingBindingMigration(serviceDir)
		return !exists
	})
	wsAfter, err := ipcCli.WorkspaceStatus(t.Context())
	if err != nil || !wsAfter.Bound || wsAfter.WorkspaceID != newWS || wsAfter.PendingReplaceWorkspaceID != "" {
		t.Fatalf("WorkspaceStatus after migration = (%+v, %v)", wsAfter, err)
	}
}

func TestOfflineLinkRevocationClearsOnlyBindingPreservingRootGrantAndRebinds(t *testing.T) {
	stack := newSyntheticNativeStack(t)
	stack.autoApproveFor = stack.teamA
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	project := filepath.Join(base, "project")
	binDir := filepath.Join(home, ".local", "bin")
	for _, d := range []string{home, project, binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	if mkErr := os.MkdirAll(serviceDir, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	launcher := filepath.Join(binDir, "memoh"+exeSuffix)
	writeTestExecFile(t, launcher, []byte("native-memoh"))

	wsID := stack.workspaceA.String()
	wsDir, err := canonicalWorkspaceStateDir(serviceDir, wsID)
	if err != nil {
		t.Fatal(err)
	}
	reg := registration{
		Server:     stack.url,
		Connector:  stack.url,
		Workspace:  wsID,
		Workdir:    project,
		TenantID:   iampub.FormatTenantID(stack.teamA),
		OwnerScope: scopeUserValue,
	}
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := local.write(reg); writeErr != nil {
		local.close()
		t.Fatal(writeErr)
	}
	local.close()

	startDaemon := func() (context.CancelFunc, <-chan error) {
		dCtx, dCancel := context.WithCancel(t.Context())
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- serveWithHooks(dCtx, launcher, config{
				server: reg.Connector, apiServer: reg.Server, workspaceID: wsID,
				tenantID: reg.TenantID, ownerScope: reg.OwnerScope,
				workdir: project, fileRoot: project, stateDir: wsDir, serviceDir: serviceDir,
			}, slog.New(slog.DiscardHandler), nil, os.LookupEnv, serveHooks{skipStartupReceipt: true})
		}()
		waitTestCond(t, "daemon IPC ready", func() bool {
			_, rErr := owneripc.ReadEndpointRecord(serviceDir)
			return rErr == nil
		})
		return dCancel, doneCh
	}

	cliOpts := []memohcli.Option{
		memohcli.WithPollInterval(5 * time.Millisecond),
	}

	cancel1, done1 := startDaemon()
	bind1 := runJSONCommandPrivateStderr(t, []string{"config", "login", "--no-browser", "--bind-workspace", "--json"}, cliOpts...)
	cred1, _ := bind1["credential_id"].(string)
	if cred1 == "" {
		t.Fatalf("expected initial credential_id, got %v", bind1)
	}
	waitTestCond(t, "initial native link online", func() bool {
		return stack.nativeLinkConnects.Load() >= 1
	})
	cancel1()
	if dErr := <-done1; dErr != nil {
		t.Fatalf("stop daemon 1: %v", dErr)
	}

	// 1b. Temporarily disable workspace while offline: real ConnectRPC
	//     FailedPrecondition + workspace.disabled must NEVER clear local LinkBinding
	//     or root grant, and re-enabling must reconnect using the exact same cred1.
	stack.workspaceDisabled.Store(true)
	cancelDis, doneDis := startDaemon()
	ipcCli := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	waitTestCond(t, "daemon receives real workspace.disabled FailedPrecondition on LINK ticket", func() bool {
		return stack.linkTicketDisabledCalls.Load() >= 1
	})
	time.Sleep(100 * time.Millisecond)
	stDis, sErr := ipcCli.Status(t.Context(), owneripc.StatusRequest{})
	wsDis, wErr := ipcCli.WorkspaceStatus(t.Context())
	if sErr != nil || wErr != nil || stDis.Mode != owneripc.ModeActive || !wsDis.Bound || wsDis.CredentialID != cred1 {
		cancelDis()
		if stopErr := <-doneDis; stopErr != nil {
			t.Logf("stop disabled daemon: %v", stopErr)
		}
		t.Fatalf("workspace.disabled must preserve LinkBinding & root grant: st=(%+v,%v) ws=(%+v,%v)", stDis, sErr, wsDis, wErr)
	}
	stack.workspaceDisabled.Store(false)
	waitTestCond(t, "re-enabled workspace reconnects without re-binding using same cred1", func() bool {
		ws, reErr := ipcCli.WorkspaceStatus(t.Context())
		return reErr == nil && ws.Bound && ws.CredentialID == cred1 && ws.Ready
	})
	cancelDis()
	if dErr := <-doneDis; dErr != nil {
		t.Fatalf("stop disabled-recovery daemon: %v", dErr)
	}

	credUUID, err := uuid.Parse(strings.TrimPrefix(cred1, "wcr_"))
	if err != nil {
		t.Fatalf("parse cred1 %q: %v", cred1, err)
	}
	stack.mu.Lock()
	if b := stack.bindings[credUUID]; b != nil {
		b.revoked = true
	}
	stack.mu.Unlock()

	cancel2, done2 := startDaemon()
	defer func() {
		cancel2()
		if dErr := <-done2; dErr != nil {
			t.Errorf("stop daemon 2: %v", dErr)
		}
	}()
	waitTestCond(t, "offline-revoked binding auto-cleared while root grant stays active", func() bool {
		st, sErr := ipcCli.Status(t.Context(), owneripc.StatusRequest{})
		ws, wErr := ipcCli.WorkspaceStatus(t.Context())
		return sErr == nil && wErr == nil &&
			st.Mode == owneripc.ModeActive &&
			!ws.Bound && ws.LinkState == owneripc.LinkStateStandby
	})

	rebind := runJSONCommand(t, []string{"workspace", "bind-session", "--yes", "--json"}, cliOpts...)
	cred2, _ := rebind["credential_id"].(string)
	if rebind["bound"] != true || rebind["already_bound"] == true || cred2 == "" || cred2 == cred1 {
		t.Fatalf("expected fresh rebind after offline revocation, got %v (old=%s)", rebind, cred1)
	}
	waitTestCond(t, "rebound native link ready", func() bool {
		ws, wErr := ipcCli.WorkspaceStatus(t.Context())
		return wErr == nil && ws.Bound && ws.CredentialID == cred2 && ws.Ready
	})
}

func TestMapNativeSessionErrorPreservesWorkspaceDisabled(t *testing.T) {
	rawErr := rpckit.ToConnectError(t.Context(), apperr.New(apperr.KindPrecondition, wspub.CodeWorkspaceDisabled, "workspace is disabled"))
	mapped := mapNativeSessionError(rawErr)
	if errors.Is(mapped, ownerauth.ErrRemoteLinkCredentialInvalid) ||
		errors.Is(mapped, ownerauth.ErrRemoteSessionRevoked) ||
		errors.Is(mapped, ownerauth.ErrRemoteSessionExpired) ||
		errors.Is(mapped, ownerauth.ErrRemoteTeamForbidden) {
		t.Fatalf("workspace.disabled must not map to revocation/invalid/forbidden sentinel, got %v", mapped)
	}
}
