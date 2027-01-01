package transport_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type stubNativeSessionService struct {
	transport.NativeSessionService
	startRes     public.StartNativeLoginResult
	inspectRes   public.NativeLoginDetails
	pollRes      public.PollNativeLoginResult
	ticketRes    public.IssuedNativeTicket
	switchRes    public.SwitchedNativeTeam
	revokeRes    bool
	lastStartIn  public.StartNativeLoginInput
	lastTicketIn public.IssueNativeTicketInput
	lastSwitchIn public.SwitchNativeTeamInput
	lastRevokeID public.SessionID
	approveCalls int
	denyCalls    int
}

func (s *stubNativeSessionService) StartNativeLogin(_ context.Context, in public.StartNativeLoginInput) (public.StartNativeLoginResult, error) {
	s.lastStartIn = in
	return s.startRes, nil
}

func (s *stubNativeSessionService) InspectNativeLogin(context.Context, public.SessionActor, string, string) (public.NativeLoginDetails, error) {
	return s.inspectRes, nil
}

func (s *stubNativeSessionService) ApproveNativeLogin(context.Context, public.SessionActor, string, *public.TenantID, string) error {
	s.approveCalls++
	return nil
}

func (s *stubNativeSessionService) DenyNativeLogin(context.Context, public.SessionActor, string, string) error {
	s.denyCalls++
	return nil
}

func (s *stubNativeSessionService) PollNativeLogin(context.Context, string, string, string) (public.PollNativeLoginResult, error) {
	return s.pollRes, nil
}

func (s *stubNativeSessionService) IssueNativeTicket(_ context.Context, in public.IssueNativeTicketInput) (public.IssuedNativeTicket, error) {
	s.lastTicketIn = in
	return s.ticketRes, nil
}

func (s *stubNativeSessionService) SwitchNativeTeam(_ context.Context, in public.SwitchNativeTeamInput) (public.SwitchedNativeTeam, error) {
	s.lastSwitchIn = in
	return s.switchRes, nil
}

func (s *stubNativeSessionService) RevokeNativeSession(_ context.Context, _ public.UserID, _, requested public.SessionID) (bool, error) {
	s.lastRevokeID = requested
	return s.revokeRes, nil
}

func TestNativeSessionTransportContractsAuthMatrixAndNoStoreHeaders(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	userID := public.NewUserID()
	tenant1 := public.NewTenantID()
	tenant2 := public.NewTenantID()
	nativeSessID := public.NewSessionID()
	browserSessID := public.NewSessionID()
	ticketID := public.NewNativeTicketID()
	wsCredUUID := uuid.NewV7()

	nativeStub := &stubNativeSessionService{
		startRes: public.StartNativeLoginResult{
			DeviceCode:       "mc_ndev_secret",
			UserCode:         "BCDF-GHJK",
			ExpiresInSeconds: 600,
			IntervalSeconds:  5,
		},
		inspectRes: public.NativeLoginDetails{
			ClientName:       "Memoh CLI",
			ExpiresAt:        now.Add(10 * time.Minute),
			ClientIPMasked:   "198.51.100.0/24",
			UserAgentSummary: "memoh-daemon/1.0",
		},
		pollRes: public.PollNativeLoginResult{
			Status:            public.NativeLoginPollApproved,
			GrantToken:        "mc_ng_live_secret",
			SessionID:         nativeSessID,
			UserID:            userID,
			TenantID:          tenant1,
			ContextGeneration: 1,
			ExpiresAt:         now.Add(7 * 24 * time.Hour),
		},
		ticketRes: public.IssuedNativeTicket{
			AccessToken:       "mc_nta_live_short",
			TicketID:          ticketID,
			TenantID:          tenant1,
			ContextGeneration: 1,
			ExpiresAt:         now.Add(5 * time.Minute),
		},
		switchRes: public.SwitchedNativeTeam{
			TenantID:          tenant2,
			ContextGeneration: 2,
		},
		revokeRes: true,
	}

	baseStub := &stubTransportService{}
	svcs := baseStub.services(nil)
	svcs.NativeSession = nativeStub
	h := transport.New(svcs, transport.Options{
		FrontendBaseURL:  "https://app.example.com",
		DeviceVerifyPath: "/device",
	})

	browserAC := authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		CredentialID:   browserSessID.String(),
		SessionID:      browserSessID.String(),
		ActorID:        userID.UUID(),
		Permissions:    []authctx.Permission{authctx.SelfRead, public.PermPATManage},
	}
	rootGrantAC := authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialMachine,
		CredentialID:   nativeSessID.String(),
		SessionID:      nativeSessID.String(),
		ActorID:        userID.UUID(),
		Permissions:    []authctx.Permission{public.PermNativeSessionManage},
	}
	patAC := authctxtest.Machine(userID.UUID(), tenant1.UUID(), authctx.CredentialPAT, authctx.SelfRead, public.PermTenantRead)

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer browser": browserAC,
			"Bearer root":    rootGrantAC,
			"Bearer pat":     patAC,
		}),
	)
	client := iamv1connect.NewNativeSessionServiceClient(srv.ConnectClient())

	// 1. StartNativeLogin returns verification_uri with ?mode=native and Cache-Control: no-store.
	startCtx, startInfo := connect.NewClientContext(t.Context())
	startResp, err := client.StartNativeLogin(startCtx, &iamv1.StartNativeLoginRequest{
		ClientName:        "Memoh CLI",
		VerifierChallenge: "challenge",
	})
	if err != nil {
		t.Fatalf("StartNativeLogin: %v", err)
	}
	if startResp.GetVerificationUri() != "https://app.example.com/device?mode=native" {
		t.Fatalf("VerificationUri = %q, want https://app.example.com/device?mode=native", startResp.GetVerificationUri())
	}
	if !strings.Contains(startResp.GetVerificationUriComplete(), "mode=native") ||
		!strings.Contains(startResp.GetVerificationUriComplete(), "user_code=BCDF-GHJK") {
		t.Fatalf("VerificationUriComplete = %q, missing mode=native or user_code", startResp.GetVerificationUriComplete())
	}
	if got := startInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("StartNativeLogin Cache-Control = %q, want no-store", got)
	}

	// 2. PollNativeLogin returns Cache-Control: no-store and sets zero browser cookies.
	pollCtx, pollInfo := connect.NewClientContext(t.Context())
	pollResp, err := client.PollNativeLogin(pollCtx, &iamv1.PollNativeLoginRequest{
		DeviceCode: "mc_ndev_secret",
		Verifier:   "verifier",
	})
	if err != nil {
		t.Fatalf("PollNativeLogin: %v", err)
	}
	if pollResp.GetStatus() != iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_APPROVED ||
		pollResp.GetGrantToken() != "mc_ng_live_secret" ||
		pollResp.GetSessionId() != nativeSessID.String() ||
		pollResp.GetContextGeneration() != 1 {
		t.Fatalf("unexpected PollNativeLogin response: %+v", pollResp)
	}
	if got := pollInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("PollNativeLogin Cache-Control = %q, want no-store", got)
	}
	if len(pollInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)) != 0 {
		t.Fatalf("PollNativeLogin must never set browser cookies: %v", pollInfo.ResponseHeader().Values(httpkit.HeaderSetCookie))
	}

	// 3. Browser session can Inspect/Approve/Deny native login, while PAT and native root grant are rejected.
	browserCtx := func() context.Context {
		c, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer browser")
		return c
	}
	rootCtx := func() (context.Context, *connect.CallInfo) {
		c, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer root")
		return c, info
	}
	patCtx := func() context.Context {
		c, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer pat")
		return c
	}

	if _, inspErr := client.InspectNativeLogin(browserCtx(), &iamv1.InspectNativeLoginRequest{UserCode: "BCDF-GHJK"}); inspErr != nil {
		t.Fatalf("InspectNativeLogin(browser): %v", inspErr)
	}
	if _, appErr := client.ApproveNativeLogin(browserCtx(), &iamv1.ApproveNativeLoginRequest{UserCode: "BCDF-GHJK", TenantId: tenant1.String()}); appErr != nil {
		t.Fatalf("ApproveNativeLogin(browser): %v", appErr)
	}
	if _, denyErr := client.DenyNativeLogin(browserCtx(), &iamv1.DenyNativeLoginRequest{UserCode: "BCDF-GHJK"}); denyErr != nil {
		t.Fatalf("DenyNativeLogin(browser): %v", denyErr)
	}
	if nativeStub.approveCalls != 1 || nativeStub.denyCalls != 1 {
		t.Fatalf("approve/deny calls = (%d, %d), want (1, 1)", nativeStub.approveCalls, nativeStub.denyCalls)
	}

	rCtx, _ := rootCtx()
	_, err = client.ApproveNativeLogin(rCtx, &iamv1.ApproveNativeLoginRequest{UserCode: "BCDF-GHJK"})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.ApproveNativeLogin(patCtx(), &iamv1.ApproveNativeLoginRequest{UserCode: "BCDF-GHJK"})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")

	// 4. IssueNativeTicket / SwitchNativeTeam / RevokeNativeSession accept ONLY native root grant,
	// rejecting browser sessions and PATs with PermissionDenied (missing iam:native_session:manage).
	_, err = client.IssueNativeTicket(browserCtx(), &iamv1.IssueNativeTicketRequest{
		Audience:                  iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API,
		ExpectedContextGeneration: 1,
	})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.SwitchNativeTeam(patCtx(), &iamv1.SwitchNativeTeamRequest{
		TargetTenantId:            tenant2.String(),
		ExpectedContextGeneration: 1,
	})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.RevokeNativeSession(browserCtx(), &iamv1.RevokeNativeSessionRequest{SessionId: nativeSessID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")

	// Valid root grant calls succeed and return Cache-Control: no-store and zero Set-Cookie headers.
	issueCtx, issueInfo := rootCtx()
	issueResp, err := client.IssueNativeTicket(issueCtx, &iamv1.IssueNativeTicketRequest{
		Audience:                  iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_LINK,
		ExpectedContextGeneration: 1,
		TenantId:                  tenant1.String(),
		WorkspaceCredentialId:     domain.FormatWorkspaceCredentialID(wsCredUUID),
	})
	if err != nil {
		t.Fatalf("IssueNativeTicket(root): %v", err)
	}
	if issueResp.GetTicketId() != ticketID.String() ||
		nativeStub.lastTicketIn.WorkspaceCredentialID == nil ||
		*nativeStub.lastTicketIn.WorkspaceCredentialID != wsCredUUID {
		t.Fatalf("IssueNativeTicket mismatch: resp=%+v in=%+v", issueResp, nativeStub.lastTicketIn)
	}
	if got := issueInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("IssueNativeTicket Cache-Control = %q, want no-store", got)
	}
	if len(issueInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)) != 0 {
		t.Fatalf("IssueNativeTicket must never set browser cookies")
	}

	swCtx, swInfo := rootCtx()
	swResp, err := client.SwitchNativeTeam(swCtx, &iamv1.SwitchNativeTeamRequest{
		TargetTenantId:            tenant2.String(),
		ExpectedContextGeneration: 1,
	})
	if err != nil || swResp.GetTenantId() != tenant2.String() || swResp.GetContextGeneration() != 2 {
		t.Fatalf("SwitchNativeTeam(root) = (%+v, %v)", swResp, err)
	}
	if got := swInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("SwitchNativeTeam Cache-Control = %q, want no-store", got)
	}

	revCtx, revInfo := rootCtx()
	revResp, err := client.RevokeNativeSession(revCtx, &iamv1.RevokeNativeSessionRequest{
		SessionId: nativeSessID.String(),
	})
	if err != nil || !revResp.GetRevoked() || nativeStub.lastRevokeID != nativeSessID {
		t.Fatalf("RevokeNativeSession(root) = (%+v, lastID=%s, err=%v)", revResp, nativeStub.lastRevokeID, err)
	}
	if got := revInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("RevokeNativeSession Cache-Control = %q, want no-store", got)
	}

	// 5. Native root grant is rejected on ordinary business RPCs (e.g. AccountService.GetMe).
	accountClient := iamv1connect.NewAccountServiceClient(srv.ConnectClient())
	meCtx, _ := rootCtx()
	_, err = accountClient.GetMe(meCtx, &iamv1.GetMeRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_ = http.MethodPost
}
