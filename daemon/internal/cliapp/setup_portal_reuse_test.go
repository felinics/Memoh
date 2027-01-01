package cliapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	reuseSession       = "ses_00000000000000000000000005"
	reuseUser          = "usr_00000000000000000000000006"
	reuseOldCredential = "wcr_00000000000000000000000007"
	reuseGeneration    = 9
	reuseRevision      = 37
	reuseMode          = workspacev1.PortalSessionMode_PORTAL_SESSION_MODE_REUSE_SESSION
)

type reuseLogin struct{ staticTicketRemote }

type reuseRPC struct {
	*handoffRPC
	workspacev1connect.UnimplementedWorkspaceNativeBindingServiceHandler
	token       string
	old         *workspacev1.GetWorkspaceNativeBindingResponse
	lookupErr   error
	localDrift  bool
	proofDigest []byte
}

func (reuseLogin) PollNativeLogin(context.Context, string, string, string) (ownerauth.PollLoginResult, error) {
	return ownerauth.PollLoginResult{
		Status: ownerauth.PollStatusApproved, GrantToken: "synthetic-reuse-grant", SessionID: reuseSession,
		UserID: reuseUser, TeamID: testTeamID, ContextGeneration: reuseGeneration, ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

func (s *reuseRPC) IssueNativeTicket(_ context.Context, req *iamv1.IssueNativeTicketRequest) (*iamv1.IssueNativeTicketResponse, error) {
	s.f.recordEvent("ticket")
	s.checkLookupWindow()
	if req.GetTenantId() != testTeamID || req.GetExpectedContextGeneration() != reuseGeneration ||
		req.GetAudience() != iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API {
		s.f.t.Error("binding lookup did not request an API ticket for the confirmed context")
	}
	return &iamv1.IssueNativeTicketResponse{
		AccessToken: "synthetic-reuse-ticket", TenantId: testTeamID, ContextGeneration: reuseGeneration,
		ExpiresAt: timestamppb.New(time.Now().Add(time.Minute)),
	}, nil
}

func (s *reuseRPC) GetWorkspaceNativeBinding(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
	s.f.recordEvent("lookup")
	s.checkLookupWindow()
	if req.GetWorkspaceId() != replaceOldWS {
		s.f.t.Error("lookup did not target the previous workspace")
	}
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	if s.localDrift {
		s.f.mu.Lock()
		s.f.serviceSnap.Running = false
		s.f.mu.Unlock()
	}
	return s.old, nil
}

func (s *reuseRPC) RedeemPortalEnrollment(_ context.Context, req *workspacev1.RedeemPortalEnrollmentRequest) (*workspacev1.RedeemPortalEnrollmentResponse, error) {
	s.f.recordEvent("redeem")
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.input.AttemptID != uuid.Nil() || req.GetToken() != s.token || req.GetSessionMode() != reuseMode ||
		req.GetExpectedReuseSessionId() != reuseSession || req.GetExpectedContextGeneration() != reuseGeneration {
		s.f.t.Error("replayed redemption or incorrect session context")
	}
	if s.old == nil {
		if req.GetExpectedOldWorkspaceId() != "" || req.GetExpectedOldCredentialId() != "" || req.ExpectedOldAccessRevision != nil {
			s.f.t.Error("first binding included previous binding expectations")
		}
	} else if req.GetExpectedOldWorkspaceId() != replaceOldWS || req.GetExpectedOldCredentialId() != reuseOldCredential ||
		req.ExpectedOldAccessRevision == nil || req.GetExpectedOldAccessRevision() != reuseRevision {
		s.f.t.Error("replacement did not pin the previous binding and its remote access revision")
	}
	attempt, err := uuid.Parse(req.GetAttemptId())
	challenge, decodeErr := base64.RawURLEncoding.DecodeString(req.GetCodeChallenge())
	if err != nil || attempt == uuid.Nil() || decodeErr != nil || len(challenge) != sha256.Size || req.GetOwnerScope() != handoffScope {
		return nil, connectrpc.NewError(connectrpc.CodeInvalidArgument, "invalid enrollment attempt")
	}
	s.input = portalenrollment.SASInput{
		Environment: testPairEnv, TenantID: testTeamID, EnrollmentID: handoffEnrollment, AttemptID: attempt,
		ReservedWorkspaceID: replaceNewWS, OwnerScope: scopeUserValue, SessionMode: portalReuse,
		CodeChallengeSHA256: [sha256.Size]byte(challenge),
	}
	s.proofDigest = req.GetPollProofSha256()
	// Lose the reply after consuming the code. Only proof-based recovery is safe.
	return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "lost redemption reply")
}

func (s *reuseRPC) GetPortalEnrollmentProgress(_ context.Context, req *workspacev1.GetPortalEnrollmentProgressRequest) (*workspacev1.GetPortalEnrollmentProgressResponse, error) {
	s.f.recordEvent("progress")
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	digest := sha256.Sum256([]byte(req.GetPollProof()))
	if req.GetAttemptId() != s.input.AttemptID.String() || !bytes.Equal(digest[:], s.proofDigest) {
		s.f.t.Error("approval recovery lost the original attempt or proof")
	}
	return &workspacev1.GetPortalEnrollmentProgressResponse{
		State: portalApproved, EnrollmentId: handoffEnrollment, TenantId: testTeamID, ReservedWorkspaceId: replaceNewWS,
		SessionMode: reuseMode, OwnerScope: handoffScope, VerificationFingerprint: portalenrollment.Fingerprint(s.input),
		ClaimExpiresAt: timestamppb.New(time.Now().Add(time.Minute)),
	}, nil
}

func (s *reuseRPC) ClaimWorkspaceEnrollmentReuse(_ context.Context, req *iamv1.ClaimWorkspaceEnrollmentReuseRequest) (*iamv1.ClaimWorkspaceEnrollmentReuseResponse, error) {
	s.f.recordEvent("claim reuse")
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if req.GetTenantId() != testTeamID || req.GetEnrollmentId() != handoffEnrollment ||
		req.GetAttemptId() != s.input.AttemptID.String() || sha256.Sum256([]byte(req.GetCodeVerifier())) != s.input.CodeChallengeSHA256 {
		s.f.t.Error("reuse claim lost the approved target, attempt or verifier")
	}
	return &iamv1.ClaimWorkspaceEnrollmentReuseResponse{
		SessionId: reuseSession, UserId: reuseUser, TenantId: testTeamID, ContextGeneration: reuseGeneration,
		WorkspaceId: replaceNewWS, CredentialId: handoffCredential, OwnerScope: handoffScope,
	}, nil
}

func (s *reuseRPC) checkLookupWindow() {
	lock, err := statelock.Acquire(s.f.serviceDir)
	if err != nil {
		s.f.t.Errorf("registration lock unavailable during old binding lookup: %v", err)
	} else if err = lock.Release(); err != nil {
		s.f.t.Errorf("release registration lock: %v", err)
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if snap := s.f.serviceSnap; snap.State != service.SnapshotOwned || !snap.Running || snap.WorkspaceID != replaceOldWS {
		s.f.t.Error("previous service not running during old binding lookup")
	}
}

func seedReuseOwner(t *testing.T, dir, origin string, replace bool) {
	t.Helper()
	svc, err := ownerauth.NewService(ownerauth.Config{ServiceDir: dir, DefaultServer: origin, Remote: reuseLogin{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()
	begin, err := svc.Login(t.Context(), owneripcLoginBegin(origin))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Login(t.Context(), owneripcLoginPoll(begin.TransactionID)); err != nil {
		t.Fatal(err)
	}
	if replace {
		if err = svc.SetLinkBinding(ownerauth.LinkBinding{
			WorkspaceID: replaceOldWS, CredentialID: reuseOldCredential, APIBase: origin, ConnectorBase: origin, LinkTenantID: testTeamID,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func runPortalReuse(t *testing.T, replace bool, generation uint64, configure func(*reuseRPC)) (*portalHandoff, error) {
	t.Helper()
	f := newReplaceFixture(t)
	token, _, _, err := portalenrollment.GenerateToken(testPairEnv)
	if err != nil {
		t.Fatal(err)
	}
	code, err := parseEnrollmentCode(token)
	if err != nil {
		t.Fatal(err)
	}
	s := &reuseRPC{handoffRPC: &handoffRPC{f: f}, token: token}
	if replace {
		s.old = &workspacev1.GetWorkspaceNativeBindingResponse{
			Bound: true, BoundToCallerSession: true, WorkspaceId: replaceOldWS, CredentialId: reuseOldCredential,
			OwnerScope: handoffScope, AccessRevision: reuseRevision,
		}
	}
	if configure != nil {
		configure(s)
	}
	rpc := connectrpc.NewServer()
	iamv1connect.RegisterNativeSessionServiceHandler(rpc, s)
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, s)
	workspacev1connect.RegisterWorkspaceNativeBindingServiceHandler(rpc, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	server := httptest.NewServer(mux)
	defer server.Close()
	seedReuseOwner(t, f.serviceDir, server.URL, replace)
	target := registration{Server: server.URL, Connector: server.URL, Workdir: f.otherProj}
	h := &portalHandoff{replaceFixture: f}
	h.rc.newReg = target
	h.rc.newReg.Workspace, h.rc.newReg.TenantID, h.rc.newReg.OwnerScope = replaceNewWS, testTeamID, scopeUserValue
	if replace {
		h.rc.oldReg = registration{Server: server.URL, Connector: server.URL, Workdir: f.project, Workspace: replaceOldWS}
		f.seedBoundRegistration(h.rc.oldReg, true)
	}
	manage := f.local.manage
	f.local.manage = func(cmd service.Command, ctx context.Context, launcher string, out io.Writer) error {
		if manageErr := manage(cmd, ctx, launcher, out); manageErr != nil {
			return manageErr
		}
		if _, id, _ := cmd.Pairing(); id == replaceNewWS {
			h.startReadyOwner(ctx)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	insp, err := f.local.inspectExistingState(ctx, false)
	if err != nil || insp.ownerSnap.mode != owneripc.ModeActive || insp.ownerSnap.contextGeneration != reuseGeneration ||
		insp.needsReplace != replace || insp.ownerSnap.hasBinding != replace {
		t.Fatalf("unexpected initial session or registration: %v", err)
	}
	plan, err := f.local.prepare(target)
	if err != nil {
		t.Fatal(err)
	}
	insp.ownerSnap.contextGeneration = generation
	p := pairing{
		server: target.Server, name: "Studio", scope: handoffScope,
		authorization: &setupAuthorization{sessionID: reuseSession, teamID: testTeamID},
	}
	return h, f.local.setupPortal(ctx, insp, p, target, plan, code, setupCard{}, io.Discard, io.Discard)
}

func TestSetupPortalReuseSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
		events  []string
	}{
		{"first binding", false, []string{"redeem", "progress", "claim reuse", "activate:" + replaceNewWS, "complete"}},
		{"hot replacement", true, []string{"ticket", "lookup", "redeem", "progress", "unregister", "check_absent", "claim reuse", "activate:" + replaceNewWS, "complete", "purge_legacy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := runPortalReuse(t, tc.replace, reuseGeneration, nil)
			if err != nil {
				t.Fatalf("setupPortal: %v, events=%v", err, h.events)
			}
			h.checkEvents(tc.events...)
			h.checkRegistration(h.rc.newReg)
			snap, err := portalOwnerSnapshot(h.serviceDir)
			if err != nil || snap.mode != owneripc.ModeActive || snap.sessionID != reuseSession || snap.contextGeneration != reuseGeneration ||
				!snap.hasBinding || snap.binding.WorkspaceID != replaceNewWS || snap.binding.CredentialID != handoffCredential {
				t.Fatalf("approved binding not installed on the original session: %v", err)
			}
		})
	}
}

func TestSetupPortalReuseRejectsBeforeRedemption(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*reuseRPC)
	}{
		{"changed credential", func(s *reuseRPC) { s.old.CredentialId = handoffCredential }},
		{"changed workspace", func(s *reuseRPC) { s.old.WorkspaceId = replaceThirdWS }},
		{"different session", func(s *reuseRPC) { s.old.BoundToCallerSession = false }},
		{"unbound", func(s *reuseRPC) { s.old.Bound = false }},
		{"invalid revision", func(s *reuseRPC) { s.old.AccessRevision = -1 }},
		{"unknown revision", func(s *reuseRPC) { s.lookupErr = connectrpc.NewError(connectrpc.CodeUnavailable, "lookup unavailable") }},
		{"service changed during lookup", func(s *reuseRPC) { s.localDrift = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := runPortalReuse(t, true, reuseGeneration, tc.configure)
			if err == nil {
				t.Fatal("accepted an unverified replacement")
			}
			h.checkEvents("ticket", "lookup")
			h.checkRegistration(h.rc.oldReg)
			if _, found, readErr := h.readStaged(); readErr != nil || found {
				t.Fatalf("rejected replacement left a checkpoint: %v", readErr)
			}
		})
	}
	for name, generation := range map[string]uint64{"zero generation": 0, "overflowing generation": math.MaxInt64 + 1} {
		t.Run(name, func(t *testing.T) {
			h, err := runPortalReuse(t, false, generation, nil)
			if err == nil {
				t.Fatalf("accepted generation %d", generation)
			}
			h.checkEvents()
			if _, found, readErr := h.ensureOpenLocal().readPendingEnrollment(); readErr != nil || found {
				t.Fatalf("invalid generation left a checkpoint: %v", readErr)
			}
		})
	}
}
