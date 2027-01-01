package ownerauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	portalTenant     = "tnt_00000000000000000000000001"
	portalWorkspace  = "wks_00000000000000000000000002"
	portalCredential = "wcr_00000000000000000000000003"
	portalEnrollment = "wen_00000000000000000000000004"
	portalSession    = "ses_00000000000000000000000005"
	portalUser       = "usr_00000000000000000000000006"
	portalAttemptID  = "01919880-aaab-7ccc-8ddd-123456789fff"
	portalConnector  = "https://connector.example"
	portalScope      = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	portalGrant      = "synthetic-private-grant"
)

type portalServer struct {
	iamv1connect.UnimplementedNativeSessionServiceHandler
	workspacev1connect.UnimplementedWorkspaceNativeBindingServiceHandler
	t                                      *testing.T
	challenge, proof                       string
	claims, completions                    atomic.Int32
	reject, lost, wrongScope, otherSession bool
	tickets                                atomic.Int32
	ticketErr, bindingErr                  error
	dropBindingReply                       bool
	binding                                *workspacev1.GetWorkspaceNativeBindingResponse
}

func servePortal(p *portalServer) string {
	rpc := connectrpc.NewServer()
	iamv1connect.RegisterNativeSessionServiceHandler(rpc, p)
	workspacev1connect.RegisterWorkspaceNativeBindingServiceHandler(rpc, p)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, tenant := "Bearer "+portalGrant, ""
		switch {
		case strings.HasSuffix(r.URL.Path, "/ClaimWorkspaceEnrollment"):
			auth = ""
		case strings.HasSuffix(r.URL.Path, "/GetWorkspaceNativeBinding"):
			auth, tenant = "Bearer api-ticket", portalTenant
		}
		if r.Header.Get("Authorization") != auth || r.Header.Get(httpkit.DefaultTenantHeader) != tenant || r.Header.Get("Cookie") != "" {
			p.t.Error("incorrect authentication boundary")
		}
		if p.dropBindingReply && tenant != "" {
			panic(http.ErrAbortHandler)
		}
		mux.ServeHTTP(w, r)
	}))
	p.t.Cleanup(server.Close)
	return server.URL
}

func checkPortalClaim(p *portalServer, tenant, enrollment, attempt, verifier string) {
	p.claims.Add(1)
	digest := sha256.Sum256([]byte(verifier))
	if tenant != portalTenant || enrollment != portalEnrollment || attempt != portalAttemptID ||
		len(verifier) != 43 || verifier == p.proof || base64.RawURLEncoding.EncodeToString(digest[:]) != p.challenge {
		p.t.Error("incorrect claim target or PKCE verifier")
	}
}

func (p *portalServer) ClaimWorkspaceEnrollment(_ context.Context, req *iamv1.ClaimWorkspaceEnrollmentRequest) (*iamv1.ClaimWorkspaceEnrollmentResponse, error) {
	checkPortalClaim(p, req.GetTenantId(), req.GetEnrollmentId(), req.GetAttemptId(), req.GetCodeVerifier())
	if p.reject {
		return nil, connectrpc.NewError(connectrpc.CodeFailedPrecondition, req.GetCodeVerifier())
	}
	scope := portalScope
	if p.wrongScope {
		scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	}
	return &iamv1.ClaimWorkspaceEnrollmentResponse{
		RootGrant: portalGrant, SessionId: portalSession, UserId: portalUser, TenantId: portalTenant,
		ContextGeneration: 3, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
		WorkspaceId: portalWorkspace, CredentialId: portalCredential, OwnerScope: scope,
	}, nil
}

func (p *portalServer) ClaimWorkspaceEnrollmentReuse(_ context.Context, req *iamv1.ClaimWorkspaceEnrollmentReuseRequest) (*iamv1.ClaimWorkspaceEnrollmentReuseResponse, error) {
	checkPortalClaim(p, req.GetTenantId(), req.GetEnrollmentId(), req.GetAttemptId(), req.GetCodeVerifier())
	if p.lost {
		return nil, connectrpc.NewError(connectrpc.CodeUnavailable, portalGrant)
	}
	return &iamv1.ClaimWorkspaceEnrollmentReuseResponse{
		SessionId: portalSession, UserId: portalUser, TenantId: portalTenant, ContextGeneration: 3,
		WorkspaceId: portalWorkspace, CredentialId: portalCredential, OwnerScope: portalScope,
	}, nil
}

func (p *portalServer) IssueNativeTicket(_ context.Context, req *iamv1.IssueNativeTicketRequest) (*iamv1.IssueNativeTicketResponse, error) {
	p.tickets.Add(1)
	if req.GetTenantId() != portalTenant || req.GetExpectedContextGeneration() != 3 || req.GetAudience() != iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API {
		p.t.Error("wrong API ticket request")
	}
	if p.ticketErr != nil {
		return nil, p.ticketErr
	}
	return &iamv1.IssueNativeTicketResponse{TenantId: portalTenant, ContextGeneration: 3, AccessToken: "api-ticket"}, nil
}

func (p *portalServer) GetWorkspaceNativeBinding(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
	if req.GetWorkspaceId() != portalWorkspace {
		p.t.Error("wrong binding query")
	}
	if p.binding != nil || p.bindingErr != nil {
		return p.binding, p.bindingErr
	}
	return &workspacev1.GetWorkspaceNativeBindingResponse{
		Bound: true, BoundToCallerSession: !p.otherSession, WorkspaceId: portalWorkspace, CredentialId: portalCredential, OwnerScope: portalScope,
	}, nil
}

func (p *portalServer) CompleteWorkspaceEnrollment(_ context.Context, req *iamv1.CompleteWorkspaceEnrollmentRequest) (*iamv1.CompleteWorkspaceEnrollmentResponse, error) {
	if req.GetWorkspaceId() != portalWorkspace || req.GetCredentialId() != portalCredential || req.GetEnrollmentId() != portalEnrollment {
		p.t.Error("wrong completion target")
	}
	if p.completions.Add(1) == 1 {
		return nil, connectrpc.NewError(connectrpc.CodeFailedPrecondition, "route pending")
	}
	return &iamv1.CompleteWorkspaceEnrollmentResponse{Completed: true}, nil
}

func newPortalFixture(t *testing.T) (*PortalClaimSession, *portalServer, string) {
	t.Helper()
	dir := newTestServiceDir(t)
	s, err := NewPortalClaimSession(dir, portalConnector, "", portalScope)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err = s.ExpectWorkspace(portalWorkspace); err != nil {
		t.Fatal(err)
	}
	return s, &portalServer{t: t, challenge: s.CodeChallenge(), proof: s.PollProof()}, dir
}

func TestPortalNewSingleUseAndComplete(t *testing.T) {
	s, p, dir := newPortalFixture(t)
	server := servePortal(p)
	digest := sha256.Sum256([]byte(p.proof))
	verifier := s.attempt.verifier
	if len(p.proof) != 43 || !bytes.Equal(s.PollProofSHA256(), digest[:]) || strings.Contains(fmt.Sprintf("%+v", s), verifier) {
		t.Fatal("invalid proof or exposed verifier")
	}
	if s.ExpectWorkspace("wks_00000000000000000000000009") == nil {
		t.Fatal("changed reservation")
	}
	copyHandle := *s
	results := make(chan error, 2)
	for _, h := range []*PortalClaimSession{s, &copyHandle} {
		go func() {
			b, err := h.ClaimNewSession(t.Context(), server, portalTenant, portalEnrollment, portalAttemptID)
			if err == nil && (b.ConnectorBase != portalConnector || b.APIBase != server || b.CredentialID != portalCredential) {
				t.Error("incorrect persisted target")
			}
			results <- err
		}()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) || IsClaimRejected(first) || IsClaimRejected(second) || p.claims.Load() != 1 {
		t.Fatalf("expected a single claim: %v / %v", first, second)
	}
	s.Close()
	if s.PollProof() != "" || s.CodeChallenge() != "" || s.PollProofSHA256() != nil {
		t.Fatal("closed handle retained secrets")
	}
	raw, err := os.ReadFile(StateFilePath(dir))
	if err != nil || bytes.Contains(raw, []byte(p.proof)) || bytes.Contains(raw, []byte(verifier)) {
		t.Fatal("invalid private state")
	}
	summary, ok, err := ReadStateSummary(dir)
	if err != nil || !ok || summary.TeamID != portalTenant || summary.ContextGeneration != 3 || !summary.LinkMigrated || summary.LinkBinding == nil {
		t.Fatalf("invalid summary: %v", err)
	}
	if err = CompleteEnrollment(t.Context(), dir, server, portalEnrollment, portalWorkspace, "wcr_00000000000000000000000008"); !errors.Is(err, ErrLinkBindingMismatch) || p.completions.Load() != 0 {
		t.Fatal("confirmed a different credential")
	}
	if err = CompleteEnrollment(t.Context(), dir, server, portalEnrollment, portalWorkspace, portalCredential); err != nil || p.completions.Load() != 2 {
		t.Fatalf("completion retry: %v", err)
	}
}

func TestPortalRejectionAndMismatchedSuccess(t *testing.T) {
	for _, reject := range []bool{true, false} {
		s, p, dir := newPortalFixture(t)
		p.reject, p.wrongScope = reject, !reject
		verifier := s.attempt.verifier
		_, err := s.ClaimNewSession(t.Context(), servePortal(p), portalTenant, portalEnrollment, portalAttemptID)
		if err == nil || IsClaimRejected(err) != reject || strings.Contains(err.Error(), verifier) {
			t.Fatal("wrong rejection classification or unredacted remote message")
		}
		if _, found, readErr := ReadStateSummary(dir); found || readErr != nil {
			t.Fatal("persisted invalid reply")
		}
	}
}

func TestPortalReuseAndRecovery(t *testing.T) {
	for _, tc := range []struct{ lost, other bool }{{false, false}, {true, false}, {true, true}} {
		s, p, dir := newPortalFixture(t)
		p.lost, p.otherSession = tc.lost, tc.other
		server := servePortal(p)
		root, path, err := openOwnerRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		st := PersistedState{
			Schema: StateSchema, Revision: 9, Mode: owneripc.ModeActive, Grant: portalGrant, Server: server,
			TeamID: portalTenant, SessionID: portalSession, UserID: portalUser, ContextGeneration: 3,
			LinkBinding: &LinkBinding{
				WorkspaceID: "wks_00000000000000000000000009", CredentialID: "wcr_00000000000000000000000008",
				APIBase: server, ConnectorBase: portalConnector, BindingVersion: 7, LinkTenantID: portalTenant,
			},
		}
		if err = writePersistedState(root, st); err != nil {
			t.Fatal(err)
		}
		if _, err = s.ClaimReuseSession(t.Context(), "https://elsewhere.example", portalTenant, portalEnrollment, portalAttemptID); !IsClaimRejected(err) {
			t.Fatal("allowed server drift")
		}
		b, err := s.ClaimReuseSession(t.Context(), server, portalTenant, portalEnrollment, portalAttemptID)
		if tc.lost {
			if err == nil || IsClaimRejected(err) || strings.Contains(err.Error(), portalGrant) {
				t.Fatal("unsafe lost reply")
			}
			b, err = s.RecoverReuseBinding(t.Context(), server, portalTenant, portalWorkspace)
		}
		got, found, readErr := readPersistedState(root, path)
		if readErr != nil || !found || got.Grant != st.Grant || got.LinkBinding == nil || p.claims.Load() != 1 {
			t.Fatal("original session lost or claim replayed")
		}
		if tc.other {
			if !errors.Is(err, ErrLinkBindingMismatch) || !IsPortalBindingAbsent(err) || *got.LinkBinding != *st.LinkBinding || got.Revision != 9 {
				t.Fatal("accepted another session's binding")
			}
		} else if err != nil || b.BindingVersion != 8 || b.WorkspaceID != portalWorkspace || *got.LinkBinding != b || got.Revision != 10 {
			t.Fatalf("binding not replaced: %v", err)
		}
		got.ExpiresAt = timePtrIfNonZero(time.Now().Add(-time.Minute))
		if err = writePersistedState(root, got); err != nil {
			t.Fatal(err)
		}
		if summary, ok, summaryErr := ReadStateSummary(dir); summaryErr != nil || !ok || summary.Mode != owneripc.ModeExpired {
			t.Fatal("expired session still active")
		}
		if stored, _, loadErr := readPersistedState(root, path); loadErr != nil || stored.Mode != owneripc.ModeActive {
			t.Fatal("summary edited the state")
		}
	}
}

func TestReadPortalBindingRevision(t *testing.T) {
	for _, revision := range []int64{0, 1<<40 + 7} {
		s, p, dir := newPortalFixture(t)
		p.binding = &workspacev1.GetWorkspaceNativeBindingResponse{
			WorkspaceId: portalWorkspace, Bound: true, BoundToCallerSession: true,
			CredentialId: portalCredential, OwnerScope: portalScope, AccessRevision: revision,
		}
		server := servePortal(p)
		b, err := s.ClaimNewSession(t.Context(), server, portalTenant, portalEnrollment, portalAttemptID)
		if err != nil {
			t.Fatal(err)
		}
		lock, err := AcquireOwnerInstanceLock(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Release() })
		before, err := os.ReadFile(StateFilePath(dir))
		if err != nil {
			t.Fatal(err)
		}
		got, err := ReadPortalBindingRevision(t.Context(), dir, server, portalTenant, portalSession, 3, b)
		if err != nil || got != revision || p.tickets.Load() != 1 {
			t.Fatalf("revision = %d, want %d: %v", got, revision, err)
		}
		after, err := os.ReadFile(StateFilePath(dir))
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("revision lookup changed owner state")
		}
	}
}

func TestReadPortalBindingRevisionRejectsLocalDrift(t *testing.T) {
	s, p, dir := newPortalFixture(t)
	server := servePortal(p)
	b, err := s.ClaimNewSession(t.Context(), server, portalTenant, portalEnrollment, portalAttemptID)
	if err != nil {
		t.Fatal(err)
	}
	stale := b
	stale.BindingVersion++
	for _, tc := range []struct {
		server, tenant, session string
		generation              uint64
		binding                 LinkBinding
	}{
		{"https://elsewhere.example", portalTenant, portalSession, 3, b},
		{server, "tnt_00000000000000000000000009", portalSession, 3, b},
		{server, portalTenant, "ses_00000000000000000000000009", 3, b},
		{server, portalTenant, portalSession, 4, b},
		{server, portalTenant, portalSession, 3, stale},
	} {
		_, err = ReadPortalBindingRevision(t.Context(), dir, tc.server, tc.tenant, tc.session, tc.generation, tc.binding)
		if !errors.Is(err, ErrLinkBindingMismatch) || IsPortalBindingAbsent(err) || p.tickets.Load() != 0 {
			t.Fatalf("local drift reached ticket issuance or was misclassified: %v", err)
		}
	}
	empty := t.TempDir()
	if _, err = ReadPortalBindingRevision(t.Context(), empty, server, portalTenant, portalSession, 3, b); err == nil || IsPortalBindingAbsent(err) {
		t.Fatal("missing state treated as a confirmed lookup")
	}
	if _, err = os.Stat(OwnerDir(empty)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read created the owner directory")
	}
}

func TestPortalBindingLookupFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*portalServer)
		absent bool
	}{
		{"ticket not found", func(p *portalServer) { p.ticketErr = connectrpc.NewError(connectrpc.CodeNotFound, portalGrant) }, false},
		{"workspace not found", func(p *portalServer) { p.bindingErr = connectrpc.NewError(connectrpc.CodeNotFound, portalGrant) }, true},
		{"unavailable", func(p *portalServer) { p.bindingErr = connectrpc.NewError(connectrpc.CodeUnavailable, portalGrant) }, false},
		{"lost reply", func(p *portalServer) { p.dropBindingReply = true }, false},
		{"permission denied", func(p *portalServer) {
			p.bindingErr = connectrpc.NewError(connectrpc.CodePermissionDenied, portalGrant)
		}, false},
		{"unbound", func(p *portalServer) {
			p.binding = &workspacev1.GetWorkspaceNativeBindingResponse{WorkspaceId: portalWorkspace, OwnerScope: portalScope}
		}, true},
		{"other session", func(p *portalServer) { p.binding.BoundToCallerSession = false }, true},
		{"wrong workspace", func(p *portalServer) {
			p.binding = &workspacev1.GetWorkspaceNativeBindingResponse{WorkspaceId: "wks_00000000000000000000000009"}
		}, false},
		{"wrong credential", func(p *portalServer) { p.binding.CredentialId = "wcr_00000000000000000000000009" }, false},
		{"negative revision", func(p *portalServer) { p.binding.AccessRevision = -1 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, dir := newPortalFixture(t)
			p.binding = &workspacev1.GetWorkspaceNativeBindingResponse{
				WorkspaceId: portalWorkspace, Bound: true, BoundToCallerSession: true,
				CredentialId: portalCredential, OwnerScope: portalScope, AccessRevision: 42,
			}
			tc.setup(p)
			server := servePortal(p)
			b, err := s.ClaimNewSession(t.Context(), server, portalTenant, portalEnrollment, portalAttemptID)
			if err != nil {
				t.Fatal(err)
			}
			rev, err := ReadPortalBindingRevision(t.Context(), dir, server, portalTenant, portalSession, 3, b)
			if err == nil || rev >= 0 || IsPortalBindingAbsent(err) != tc.absent || strings.Contains(err.Error(), portalGrant) {
				t.Fatalf("unexpected lookup result: %d, %v", rev, err)
			}
			_, err = s.RecoverReuseBinding(t.Context(), server, portalTenant, portalWorkspace)
			if err == nil || IsPortalBindingAbsent(fmt.Errorf("recover: %w", err)) != tc.absent || strings.Contains(err.Error(), portalGrant) {
				t.Fatalf("unexpected recovery classification: %v", err)
			}
		})
	}
}
