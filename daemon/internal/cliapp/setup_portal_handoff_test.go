package cliapp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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
	handoffEnrollment = "wen_00000000000000000000000004"
	handoffCredential = "wcr_00000000000000000000000003"
	handoffScope      = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
)

type handoffRPC struct {
	iamv1connect.UnimplementedNativeSessionServiceHandler
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler
	f         *replaceFixture
	claimErr  error
	input     portalenrollment.SASInput
	proof     string
	claims    atomic.Int32
	polls     atomic.Int32
	completes atomic.Int32
}

type portalHandoff struct {
	*replaceFixture
	a  *portalSetup
	rc replacementContext
}

func (s *handoffRPC) ClaimWorkspaceEnrollment(_ context.Context, req *iamv1.ClaimWorkspaceEnrollmentRequest) (*iamv1.ClaimWorkspaceEnrollmentResponse, error) {
	s.f.recordEvent("claim")
	if s.claims.Add(1) != 1 || req.GetTenantId() != testTeamID || req.GetEnrollmentId() != handoffEnrollment ||
		req.GetAttemptId() != s.input.AttemptID.String() || sha256.Sum256([]byte(req.GetCodeVerifier())) != s.input.CodeChallengeSHA256 {
		s.f.t.Error("replayed claim or incorrect target or verifier")
	}
	staged, found, err := s.f.readStaged()
	if err != nil || !found || !staged.ClaimAttempted || staged.NewBindingPersisted || staged.OldBindingFrozen ||
		staged.ClaimAttemptedAt.IsZero() || !staged.ClaimExpiresAt.After(time.Now()) ||
		staged.AttemptID != req.GetAttemptId() || staged.NewWorkspaceID != replaceNewWS {
		s.f.t.Errorf("claim must follow the durable attempted checkpoint: %v", err)
	}
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	return &iamv1.ClaimWorkspaceEnrollmentResponse{
		SessionId: "ses_00000000000000000000000005", UserId: "usr_00000000000000000000000006",
		TenantId: testTeamID, ContextGeneration: 1, RootGrant: "synthetic-handoff-grant",
		ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)), WorkspaceId: replaceNewWS,
		CredentialId: handoffCredential, OwnerScope: handoffScope,
	}, nil
}

func (s *handoffRPC) GetPortalEnrollmentProgress(_ context.Context, req *workspacev1.GetPortalEnrollmentProgressRequest) (*workspacev1.GetPortalEnrollmentProgressResponse, error) {
	s.f.recordEvent("progress")
	if s.polls.Add(1) != 1 || req.GetAttemptId() != s.input.AttemptID.String() || req.GetPollProof() != s.proof {
		s.f.t.Error("unexpected claim recovery poll or proof")
	}
	return &workspacev1.GetPortalEnrollmentProgressResponse{
		State: portalApproved, EnrollmentId: handoffEnrollment, TenantId: testTeamID, ReservedWorkspaceId: replaceNewWS,
		SessionMode: workspacev1.PortalSessionMode_PORTAL_SESSION_MODE_NEW_SESSION, OwnerScope: handoffScope,
		VerificationFingerprint: portalenrollment.Fingerprint(s.input),
	}, nil
}

func (s *handoffRPC) CompleteWorkspaceEnrollment(_ context.Context, req *iamv1.CompleteWorkspaceEnrollmentRequest) (*iamv1.CompleteWorkspaceEnrollmentResponse, error) {
	s.f.recordEvent("complete")
	if s.completes.Add(1) != 1 || req.GetWorkspaceId() != replaceNewWS ||
		req.GetEnrollmentId() != handoffEnrollment || req.GetCredentialId() != handoffCredential {
		s.f.t.Error("repeated completion or incorrect completion target")
	}
	return &iamv1.CompleteWorkspaceEnrollmentResponse{Completed: true}, nil
}

func newPortalHandoff(t *testing.T, claimErr error) *portalHandoff {
	t.Helper()
	f := newReplaceFixture(t)
	s := &handoffRPC{f: f, claimErr: claimErr}
	rpc := connectrpc.NewServer()
	iamv1connect.RegisterNativeSessionServiceHandler(rpc, s)
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "ClaimWorkspaceEnrollment", "GetPortalEnrollmentProgress", "CompleteWorkspaceEnrollment":
			mux.ServeHTTP(w, r)
		default:
			t.Errorf("unexpected handoff RPC: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	old := registration{Server: server.URL, Connector: server.URL, Workdir: f.project, Workspace: replaceOldWS}
	f.seedBoundRegistration(old, true)
	next := registration{
		Server: server.URL, Connector: server.URL, Workdir: f.otherProj,
		Workspace: replaceNewWS, TenantID: testTeamID, OwnerScope: scopeUserValue,
	}
	insp, err := f.local.inspectExistingState(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := f.local.prepare(next)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := ownerauth.NewPortalClaimSession(f.serviceDir, server.URL, replaceNewWS, handoffScope)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claim.Close)
	challenge, err := base64.RawURLEncoding.DecodeString(claim.CodeChallenge())
	if err != nil || len(challenge) != sha256.Size {
		t.Fatal("invalid portal challenge")
	}
	s.proof = claim.PollProof()
	s.input = portalenrollment.SASInput{
		Environment: testPairEnv, TenantID: testTeamID, EnrollmentID: handoffEnrollment, AttemptID: uuid.NewV4(),
		ReservedWorkspaceID: replaceNewWS, OwnerScope: scopeUserValue, SessionMode: portalNew,
		CodeChallengeSHA256: [sha256.Size]byte(challenge),
	}
	staged := setupReplacementRecord{
		Schema: setupReplacementSchema, Previous: buildPreviousRecord(old, true), AttemptID: s.input.AttemptID.String(),
		RequestedServer: server.URL, RequestedConnector: server.URL, RequestedWorkdir: next.Workdir,
		RequestedScope: scopeUserValue, RequestedHosting: platformDefaultHostingMode(),
		NewWorkspaceID: replaceNewWS, NewTenantID: testTeamID, NewOwnerScope: scopeUserValue, ReceiptConfirmed: true,
	}
	staged.PortalMode, staged.EnrollmentID = portalNew, handoffEnrollment
	staged.ClaimExpiresAt = time.Now().UTC().Add(5 * time.Minute)
	a := &portalSetup{staged: staged, replacement: true, claim: claim, sas: s.input, client: newPairingClient(server.URL, newTransport)}
	if err := a.save(f.local); err != nil {
		t.Fatal(err)
	}
	rc := buildResumeContext(staged, next, plan, hostingModeSystemd, insp, false, setupCard{})
	rc.isResume = false
	return &portalHandoff{replaceFixture: f, a: a, rc: rc}
}

func (h *portalHandoff) checkRegistration(want registration) {
	h.t.Helper()
	if got, found, err := h.readReg(); err != nil || !found || got != want {
		h.t.Fatalf("registration = %+v, found=%t, err=%v; want %+v", got, found, err, want)
	}
}

func (h *portalHandoff) checkEvents(want ...string) {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !slices.Equal(h.events, want) {
		h.t.Fatalf("handoff events = %v, want %v", h.events, want)
	}
}

func (h *portalHandoff) resume() (string, error) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 5*time.Second)
	defer cancel()
	var out strings.Builder
	err := h.runSetup(ctx, pairing{resumeReplacement: replaceNewWS}, nil, &out, &out)
	return out.String(), err
}

func (h *portalHandoff) startReadyOwner(ctx context.Context) {
	h.t.Helper()
	host, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir: h.serviceDir, defaultServer: h.rc.newReg.Server,
		remote: staticTicketRemote{token: "synthetic-ticket"},
		localWorkspace: &owneripc.LocalWorkspaceInfo{
			WorkspaceID: replaceNewWS, APIBase: h.rc.newReg.Server, ConnectorBase: h.rc.newReg.Connector,
		},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if closeErr := host.Close(stop); closeErr != nil {
			h.t.Errorf("close replacement owner: %v", closeErr)
		}
	})
	if err := host.PublishIPC(nil); err != nil { //nolint:contextcheck // PublishIPC takes no context; the owner outlives setup and is closed by test cleanup.
		h.t.Fatal(err)
	}
	generation := host.beginLinkAttempt(handoffCredential)
	host.markLinkConnected(generation)
	if !host.markLinkReady(generation, handoffCredential) {
		h.t.Fatal("failed to mark the approved link ready")
	}
}

func (h *portalHandoff) requireUnlockedRestore() {
	h.t.Helper()
	local := h.ensureOpenLocal()
	manage := local.manage
	local.manage = func(cmd service.Command, ctx context.Context, launcher string, out io.Writer) error {
		if _, id, _ := cmd.Pairing(); id == replaceOldWS {
			owner, err := ownerauth.AcquireOwnerInstanceLock(h.serviceDir)
			if err != nil {
				h.t.Fatalf("owner lock still held during restore: %v", err)
			}
			defer func() { _ = owner.Release() }()
			workspace, err := statelock.Acquire(filepath.Join(h.serviceDir, replaceOldWS))
			if err != nil {
				h.t.Fatalf("workspace lock still held during restore: %v", err)
			}
			defer func() { _ = workspace.Release() }()
		}
		return manage(cmd, ctx, launcher, out)
	}
}

func (h *portalHandoff) checkRestored() {
	h.t.Helper()
	h.checkRegistration(h.rc.oldReg)
	if h.serviceSnap != h.rc.priorSnap {
		h.t.Fatalf("restored service = %+v, want %+v", h.serviceSnap, h.rc.priorSnap)
	}
	if _, found, err := h.readStaged(); err != nil || found {
		h.t.Fatalf("checkpoint after restore: found=%t, err=%v", found, err)
	}
}

func TestPortalHandoffExplicitRejectionRestoresPreviousService(t *testing.T) {
	h := newPortalHandoff(t, connectrpc.NewError(connectrpc.CodeFailedPrecondition, "refused"))
	h.requireUnlockedRestore()
	err := h.a.claimAndPublish(t.Context(), h.local, h.rc)
	if err == nil || !strings.Contains(err.Error(), "rejected the workspace claim") {
		t.Fatalf("expected a confirmed claim refusal: %v", err)
	}
	h.checkEvents("unregister", "check_absent", "claim", "activate:"+replaceOldWS, "status")
	h.checkRestored()
}

func TestPortalHandoffFailedAbsenceCheckRestoresStoppedService(t *testing.T) {
	h := newPortalHandoff(t, nil)
	h.requireUnlockedRestore()
	manage := h.local.manage
	h.local.manage = func(cmd service.Command, ctx context.Context, launcher string, out io.Writer) error {
		if err := manage(cmd, ctx, launcher, out); err != nil {
			return err
		}
		if cmd == service.CheckAbsent() {
			return errors.New("absence check failed after unregister")
		}
		return nil
	}
	err := h.a.claimAndPublish(t.Context(), h.local, h.rc)
	if err == nil || !strings.Contains(err.Error(), "absence check failed") {
		t.Fatalf("lost stop error: %v", err)
	}
	h.checkEvents("unregister", "check_absent", "activate:"+replaceOldWS, "status")
	h.checkRestored()
}

func TestPortalHandoffFailedUnregisterDoesNotDuplicateService(t *testing.T) {
	h := newPortalHandoff(t, nil)
	h.failUnregister = true
	if err := h.a.claimAndPublish(t.Context(), h.local, h.rc); err == nil {
		t.Fatal("expected unregister failure")
	}
	h.checkEvents("unregister")
	h.checkRegistration(h.rc.oldReg)
}

func TestPortalHandoffFailedCheckpointPreservesPreviousSnapshot(t *testing.T) {
	h := newPortalHandoff(t, nil)
	seedTestOwnerLinkBinding(t, h.serviceDir, h.rc.oldReg.Server, replaceOldWS, "wcr_original")
	snap, err := portalOwnerSnapshot(h.serviceDir)
	if err != nil || !snap.hasBinding {
		t.Fatalf("missing original binding: %v", err)
	}
	h.rc.expectedOwnerSnap = &snap
	h.requireUnlockedRestore()
	// Force JSON persistence to fail before the atomic rename, leaving the
	// original file intact. Both copies initially share the previous record.
	h.a.staged.ClaimExpiresAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	err = h.a.claimAndPublish(t.Context(), h.local, h.rc)
	if err == nil || !strings.Contains(err.Error(), "cannot save staged replacement") {
		t.Fatalf("expected a failed checkpoint write: %v", err)
	}
	if h.rc.staged.Previous.NativeCredentialID != "" || h.a.staged.Previous.NativeCredentialID != snap.binding.CredentialID {
		t.Fatal("pre-write snapshot was not isolated")
	}
	h.checkEvents("unregister", "check_absent", "activate:"+replaceOldWS, "status")
	h.checkRestored()
}

func TestPortalHandoffWorkdirDriftRestoresWithoutClaim(t *testing.T) {
	h := newPortalHandoff(t, nil)
	h.requireUnlockedRestore()
	if err := os.Remove(h.rc.newReg.Workdir); err != nil {
		t.Fatal(err)
	}
	err := h.a.claimAndPublish(t.Context(), h.local, h.rc)
	if err == nil || !strings.Contains(err.Error(), "directory changed") {
		t.Fatalf("expected local workdir drift before claim: %v", err)
	}
	h.checkEvents("unregister", "check_absent", "activate:"+replaceOldWS, "status")
	h.checkRestored()
}

func newAmbiguousPortalHandoff(t *testing.T) (*portalHandoff, setupReplacementRecord) {
	t.Helper()
	h := newPortalHandoff(t, connectrpc.NewError(connectrpc.CodeUnavailable, "response lost"))
	err := h.a.claimAndPublish(t.Context(), h.local, h.rc)
	if err == nil || !strings.Contains(err.Error(), "claim outcome unknown") {
		t.Fatalf("APPROVED is not proof of claim failure: %v", err)
	}
	before, found, err := h.readStaged()
	if err != nil || !found || !before.ClaimAttempted || before.NewBindingPersisted || before.OldBindingFrozen {
		t.Fatalf("missing unresolved checkpoint: %v", err)
	}
	h.local.close()
	h.a.claim.Close()
	return h, before
}

func TestPortalHandoffApprovedAfterAmbiguousClaimDoesNotRestoreOrReplay(t *testing.T) {
	h, before := newAmbiguousPortalHandoff(t)
	out, err := h.resume()
	if err == nil || !strings.Contains(err.Error(), "claim outcome is unresolved") || strings.Contains(out, "Online") {
		t.Fatalf("resume should preserve the unresolved claim: %v, output=%q", err, out)
	}
	h.checkRegistration(h.rc.oldReg)
	h.checkEvents("unregister", "check_absent", "claim", "progress")
	after, found, err := h.readStaged()
	if err != nil || !found || !after.equal(before) || h.serviceSnap.State != service.SnapshotAbsent {
		t.Fatalf("resume changed the unresolved checkpoint or restarted a service: %v", err)
	}
}

func TestPortalHandoffFastLocalClockDoesNotCloseClaim(t *testing.T) {
	h, staged := newAmbiguousPortalHandoff(t)
	staged.ClaimExpiresAt = time.Now().UTC().Add(-time.Minute)
	staged.ClaimAttemptedAt = time.Now().UTC().Add(-3 * time.Second)
	if err := h.ensureOpenLocal().writeReplacement(staged); err != nil {
		t.Fatal(err)
	}
	h.local.close()
	if _, err := h.resume(); err == nil || !strings.Contains(err.Error(), "claim outcome is unresolved") {
		t.Fatalf("fast clock closed the claim window: %v", err)
	}
	h.checkEvents("unregister", "check_absent", "claim", "progress")
	if got, found, err := h.readStaged(); err != nil || !found || !got.equal(staged) {
		t.Fatalf("unresolved checkpoint changed: %v", err)
	}
}

func TestPortalHandoffExpiredClaimRestoresAndAllowsSetup(t *testing.T) {
	h, staged := newAmbiguousPortalHandoff(t)
	staged.ClaimExpiresAt = time.Now().UTC().Add(-time.Hour)
	staged.ClaimAttemptedAt = time.Now().UTC().Add(-time.Hour)
	if err := h.ensureOpenLocal().writeReplacement(staged); err != nil {
		t.Fatal(err)
	}
	h.local.close()
	h.requireUnlockedRestore()
	out, err := h.resume()
	if err == nil || strings.Contains(out, "Online") {
		t.Fatalf("expired replacement reported success: err=%v, output=%q", err, out)
	}
	h.checkEvents("unregister", "check_absent", "claim", "progress", "activate:"+replaceOldWS, "status")
	h.checkRestored()

	h.local.close()
	svc, srv := newSequencedPairingServer(t, replaceThirdWS)
	p := pairing{server: srv.URL, connector: srv.URL, scope: handoffScope, name: "retry", workdir: h.otherProj}
	if err := h.runSetup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); err != nil {
		t.Fatalf("new setup after expiry: %v", err)
	}
	if svc.calls.Load() != 1 || !h.serviceSnap.Running || h.serviceSnap.WorkspaceID != replaceThirdWS {
		t.Fatalf("new setup: redemptions=%d, service=%+v", svc.calls.Load(), h.serviceSnap)
	}
}

func TestPortalHandoffResumePersistedBindingWithoutFreezing(t *testing.T) {
	for _, window := range []string{"binding only", "expired binding only", "binding checkpoint", "registration published"} {
		t.Run(window, func(t *testing.T) {
			h := newPortalHandoff(t, nil)
			if err := h.a.claimAndPublish(t.Context(), h.local, h.rc); err != nil {
				t.Fatal(err)
			}
			h.a.claim.Close()
			h.checkRegistration(h.rc.newReg)
			staged, found, err := h.readStaged()
			if err != nil || !found || !staged.NewBindingPersisted || staged.NewCredentialID != handoffCredential || staged.OldBindingFrozen {
				t.Fatalf("missing committed binding checkpoint: %v", err)
			}
			bound, err := portalOwnerSnapshot(h.serviceDir)
			if err != nil || !bound.hasBinding || bound.binding.WorkspaceID != replaceNewWS || bound.binding.CredentialID != handoffCredential {
				t.Fatalf("claim did not persist the new owner binding: %v", err)
			}
			// Rewind only the writes that would not have landed at this crash boundary.
			// Keep the actual claim's owner state and discard all in-memory proofs.
			if window != "registration published" {
				if writeErr := h.local.write(h.rc.oldReg); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			if window == "expired binding only" {
				staged.ClaimExpiresAt = time.Now().UTC().Add(-time.Hour)
				staged.ClaimAttemptedAt = time.Now().UTC().Add(-time.Hour)
			}
			if window == "binding only" || window == "expired binding only" {
				staged.NewBindingPersisted, staged.NewCredentialID = false, ""
				if writeErr := h.local.writeReplacement(staged); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			h.local.close()
			local := h.ensureOpenLocal()
			manage := local.manage
			local.manage = func(cmd service.Command, ctx context.Context, launcher string, out io.Writer) error {
				if manageErr := manage(cmd, ctx, launcher, out); manageErr != nil {
					return manageErr
				}
				if _, id, _ := cmd.Pairing(); id == replaceNewWS {
					saved, exists, readErr := h.readStaged()
					if readErr != nil || !exists || !saved.NewBindingPersisted || saved.NewCredentialID != handoffCredential || saved.OldBindingFrozen {
						t.Fatalf("resume did not preserve the new binding before launch: %v", readErr)
					}
					h.startReadyOwner(ctx)
				}
				return nil
			}
			out, err := h.resume()
			if err != nil || !strings.Contains(out, "Machine: Online · Personal session: Signed in · Workspace: Bound") {
				t.Fatalf("resume failed: %v, output=%q", err, out)
			}
			h.checkRegistration(h.rc.newReg)
			h.checkEvents("unregister", "check_absent", "claim", "activate:"+replaceNewWS, "complete", "purge_legacy")
			current, err := portalOwnerSnapshot(h.serviceDir)
			if err != nil || current != bound {
				t.Fatalf("resume changed or froze the committed owner binding: %v", err)
			}
			if _, exists, readErr := h.readStaged(); readErr != nil || exists ||
				!slices.Equal(h.purgedTargets, []string{h.rc.oldReg.Connector + "|" + replaceOldWS}) {
				t.Fatalf("incorrect cleanup after completion: %v, purged=%v", readErr, h.purgedTargets)
			}
		})
	}
}
