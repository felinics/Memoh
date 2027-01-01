package ownerauth

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"os"
	"strings"
	"sync"
	"time"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

var errPortalBindingAbsent = errors.New("ownerauth: workspace not bound to the caller session")

type portalBindingReceipt interface {
	GetWorkspaceId() string
	GetCredentialId() string
	GetOwnerScope() workspacev1.WorkspaceOwnerScope
}

// PortalClaimSession holds the secrets of one enrollment attempt. Even copies
// share the same single-use verifier. The caller holds the owner instance lock
// during Claim and Recover, not while waiting for browser approval.
type PortalClaimSession struct {
	attempt *portalAttempt
}

type portalAttempt struct {
	mu                                 sync.Mutex
	serviceDir, connector, workspaceID string
	scope                              workspacev1.WorkspaceOwnerScope
	verifier, challenge, proof         string
}

// NewPortalClaimSession accepts an empty workspaceID before redemption.
// Pin the verified reservation with ExpectWorkspace before sending a claim.
func NewPortalClaimSession(serviceDir, connector, workspaceID string, ownerScope workspacev1.WorkspaceOwnerScope) (*PortalClaimSession, error) {
	if strings.TrimSpace(serviceDir) == "" {
		return nil, ErrPrivatePath
	}
	if ownerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER &&
		ownerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT {
		return nil, ErrLinkBindingMismatch
	}
	if workspaceID != "" && !portalID(workspaceID, "wks") {
		return nil, ErrLinkBindingMismatch
	}
	origin, err := portalOrigin(connector)
	if err != nil {
		return nil, err
	}
	verifier, challenge, err := generatePKCEPair()
	if err != nil {
		return nil, err
	}
	proof, _, err := generatePKCEPair()
	if err != nil {
		return nil, err
	}
	return &PortalClaimSession{attempt: &portalAttempt{
		serviceDir: serviceDir, connector: origin, workspaceID: workspaceID, scope: ownerScope,
		verifier: verifier, challenge: challenge, proof: proof,
	}}, nil
}

func portalID(id, prefix string) bool {
	got, _, err := typeid.ParseAny(id)
	return err == nil && got == prefix
}

// ExpectWorkspace pins the reservation for the lifetime of the attempt.
func (s *PortalClaimSession) ExpectWorkspace(workspaceID string) error {
	a := s.attempt
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.proof == "" || !portalID(workspaceID, "wks") || (a.workspaceID != "" && a.workspaceID != workspaceID) {
		return ErrLinkBindingMismatch
	}
	a.workspaceID = workspaceID
	return nil
}

// CodeChallenge returns the unpadded base64url S256 challenge.
func (s *PortalClaimSession) CodeChallenge() string {
	a := s.attempt
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.challenge
}

// PollProof returns the independent proof for polling and cancellation only.
func (s *PortalClaimSession) PollProof() string {
	a := s.attempt
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.proof
}

// PollProofSHA256 returns a fresh copy of the raw proof digest for redemption.
func (s *PortalClaimSession) PollProofSHA256() []byte {
	proof := s.PollProof()
	if proof == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(proof))
	return sum[:]
}

// Close releases all references to the in-memory secrets.
func (s *PortalClaimSession) Close() {
	a := s.attempt
	a.mu.Lock()
	defer a.mu.Unlock()
	a.verifier, a.challenge, a.proof = "", "", ""
}

// ClaimNewSession installs a new native session and its binding together.
func (s *PortalClaimSession) ClaimNewSession(ctx context.Context, serverURL, tenantID, enrollmentID, attemptID string) (LinkBinding, error) {
	return s.attempt.claim(ctx, serverURL, tenantID, enrollmentID, attemptID, false)
}

// ClaimReuseSession changes only the binding of the original native session.
func (s *PortalClaimSession) ClaimReuseSession(ctx context.Context, serverURL, tenantID, enrollmentID, attemptID string) (LinkBinding, error) {
	return s.attempt.claim(ctx, serverURL, tenantID, enrollmentID, attemptID, true)
}

func (a *portalAttempt) claim(ctx context.Context, serverURL, tenantID, enrollmentID, attemptID string, reuse bool) (LinkBinding, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.verifier == "" {
		// A previous request may already have committed.
		return LinkBinding{}, errPortalConsumed
	}
	id, parseErr := uuid.Parse(attemptID)
	if a.workspaceID == "" || !portalID(enrollmentID, "wen") || parseErr != nil || id == uuid.Nil() || id.String() != attemptID {
		return LinkBinding{}, errors.Join(errClaimRejected, ErrLinkBindingMismatch)
	}
	root, st, err := a.open(serverURL, tenantID, reuse)
	if err != nil {
		return LinkBinding{}, errors.Join(errClaimRejected, err)
	}
	defer func() { _ = root.Close() }()
	if err := ctx.Err(); err != nil {
		return LinkBinding{}, errors.Join(errClaimRejected, err)
	}
	verifier := a.verifier
	a.verifier = ""
	client := iamv1connect.NewNativeSessionServiceClient(portalClient(st.Server, st.Grant, ""))
	if reuse {
		return a.reuse(ctx, root, st, client, &iamv1.ClaimWorkspaceEnrollmentReuseRequest{
			TenantId: tenantID, EnrollmentId: enrollmentID, AttemptId: attemptID, CodeVerifier: verifier,
		})
	}
	res, rpcErr := client.ClaimWorkspaceEnrollment(ctx, &iamv1.ClaimWorkspaceEnrollmentRequest{
		TenantId: tenantID, EnrollmentId: enrollmentID, AttemptId: attemptID, CodeVerifier: verifier,
	})
	if rpcErr != nil {
		return LinkBinding{}, claimFailure(rpcErr)
	}
	return a.installNew(root, st, tenantID, res)
}

func (a *portalAttempt) reuse(ctx context.Context, root *os.Root, st PersistedState, client iamv1connect.NativeSessionServiceClient, req *iamv1.ClaimWorkspaceEnrollmentReuseRequest) (LinkBinding, error) {
	res, err := client.ClaimWorkspaceEnrollmentReuse(ctx, req)
	if err != nil {
		return LinkBinding{}, claimFailure(err)
	}
	generation := res.GetContextGeneration()
	if res.GetSessionId() != st.SessionID || res.GetUserId() != st.UserID || res.GetTenantId() != st.TeamID ||
		generation <= 0 || uint64(generation) != st.ContextGeneration {
		return LinkBinding{}, ErrLinkBindingMismatch
	}
	return a.persist(root, st, res)
}

func (a *portalAttempt) installNew(root *os.Root, st PersistedState, tenantID string, res *iamv1.ClaimWorkspaceEnrollmentResponse) (LinkBinding, error) {
	generation := res.GetContextGeneration()
	if res.GetTenantId() != tenantID || !portalID(res.GetUserId(), "usr") || !portalID(res.GetSessionId(), "ses") ||
		generation <= 0 || !res.GetExpiresAt().IsValid() || !res.GetExpiresAt().AsTime().After(time.Now()) ||
		strings.TrimSpace(res.GetRootGrant()) == "" || hasControlChars(res.GetRootGrant()) {
		return LinkBinding{}, ErrLinkBindingMismatch
	}
	st.Mode = owneripc.ModeActive
	st.SessionID, st.UserID, st.TeamID = res.GetSessionId(), res.GetUserId(), tenantID
	st.ContextGeneration = uint64(generation)
	st.Grant = res.GetRootGrant()
	st.ExpiresAt = timePtrIfNonZero(res.GetExpiresAt().AsTime())
	return a.persist(root, st, res)
}

func (a *portalAttempt) open(serverURL, tenantID string, reuse bool) (*os.Root, PersistedState, error) {
	server, err := portalOrigin(serverURL)
	if err != nil || !portalID(tenantID, "tnt") {
		return nil, PersistedState{}, ErrLinkBindingMismatch
	}
	root, dir, err := openOwnerRoot(a.serviceDir)
	if err != nil {
		return nil, PersistedState{}, err
	}
	st, _, err := readPersistedState(root, dir)
	if err != nil {
		_ = root.Close()
		return nil, PersistedState{}, err
	}
	if reuse {
		if !matchesPortalSession(st, server, tenantID, a.connector) {
			_ = root.Close()
			return nil, PersistedState{}, ErrLinkBindingMismatch
		}
		st.Server = server
	} else {
		if st.effectiveMode() == owneripc.ModeActive {
			_ = root.Close()
			return nil, PersistedState{}, ErrLinkBindingMismatch
		}
		st = PersistedState{Schema: StateSchema, Revision: st.Revision, Server: server, Connector: a.connector}
	}
	return root, st, nil
}

func matchesPortalSession(st PersistedState, server, tenantID, connector string) bool {
	api, err := portalOrigin(st.Server)
	if err != nil || api != server || st.effectiveMode() != owneripc.ModeActive || st.TeamID != tenantID ||
		st.ContextGeneration == 0 || st.ContextGeneration > math.MaxInt64 {
		return false
	}
	if st.Connector == "" {
		return true
	}
	conn, err := portalOrigin(st.Connector)
	return err == nil && conn == connector
}

func (a *portalAttempt) persist(root *os.Root, st PersistedState, res portalBindingReceipt) (LinkBinding, error) {
	if res.GetWorkspaceId() != a.workspaceID || res.GetOwnerScope() != a.scope || !portalID(res.GetCredentialId(), "wcr") {
		return LinkBinding{}, ErrLinkBindingMismatch
	}
	b := LinkBinding{
		WorkspaceID: a.workspaceID, CredentialID: res.GetCredentialId(), LinkTenantID: st.TeamID,
		APIBase: st.Server, ConnectorBase: a.connector, BindingVersion: 1,
	}
	if old := st.LinkBinding; old != nil {
		if old.WorkspaceID == b.WorkspaceID && old.CredentialID != b.CredentialID {
			return LinkBinding{}, ErrLinkBindingMismatch
		}
		b.BindingVersion = old.BindingVersion + 1
	}
	st.LinkMigrated = true
	st.LinkBinding = &b
	st.Revision++
	if err := writePersistedState(root, st); err != nil {
		return LinkBinding{}, err
	}
	return b, nil
}

// RecoverReuseBinding verifies the original session's binding after a lost
// reply. Only a short-lived API ticket reaches the workspace service.
func (s *PortalClaimSession) RecoverReuseBinding(ctx context.Context, serverURL, tenantID, workspaceID string) (LinkBinding, error) {
	a := s.attempt
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.proof == "" || workspaceID == "" || workspaceID != a.workspaceID {
		return LinkBinding{}, ErrLinkBindingMismatch
	}
	root, st, err := a.open(serverURL, tenantID, true)
	if err != nil {
		return LinkBinding{}, err
	}
	defer func() { _ = root.Close() }()
	a.verifier = ""
	res, err := queryPortalBinding(ctx, st, workspaceID)
	if err != nil {
		return LinkBinding{}, err
	}
	return a.persist(root, st, res)
}

// IsPortalBindingAbsent reports only a confirmed absence from an authenticated
// workspace lookup, never a local mismatch or a ticket issuance failure.
func IsPortalBindingAbsent(err error) bool {
	return errors.Is(err, errPortalBindingAbsent)
}

// ReadPortalBindingRevision checks the original active session and exact local
// binding without taking the owner lock or changing the persisted state.
func ReadPortalBindingRevision(ctx context.Context, serviceDir, serverURL, tenantID, sessionID string, generation uint64, binding LinkBinding) (int64, error) {
	server, err := portalOrigin(serverURL)
	if err != nil || binding.APIBase != server || binding.LinkTenantID != tenantID ||
		!portalID(tenantID, "tnt") || !portalID(binding.WorkspaceID, "wks") || !portalID(binding.CredentialID, "wcr") {
		return -1, ErrLinkBindingMismatch
	}
	st, err := readPortalBindingState(serviceDir, server, tenantID, binding)
	if err != nil {
		return -1, err
	}
	if st.SessionID != sessionID || st.ContextGeneration != generation {
		return -1, ErrLinkBindingMismatch
	}
	res, err := queryPortalBinding(ctx, st, binding.WorkspaceID)
	if err != nil {
		return -1, err
	}
	if res.GetCredentialId() != binding.CredentialID {
		return -1, ErrLinkBindingMismatch
	}
	return res.GetAccessRevision(), nil
}

// Unlike openOwnerRoot, a read must not create a missing owner directory.
func readPortalBindingState(serviceDir, server, tenantID string, binding LinkBinding) (PersistedState, error) {
	if strings.TrimSpace(serviceDir) == "" {
		return PersistedState{}, ErrPrivatePath
	}
	dir := OwnerDir(serviceDir)
	if err := verifyPrivateDir(dir); err != nil {
		return PersistedState{}, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return PersistedState{}, err
	}
	defer func() { _ = root.Close() }()
	st, _, err := readPersistedState(root, dir)
	if err != nil {
		return PersistedState{}, err
	}
	connector, err := portalOrigin(binding.ConnectorBase)
	if err != nil || !matchesPortalSession(st, server, tenantID, connector) || st.LinkBinding == nil || *st.LinkBinding != binding {
		return PersistedState{}, ErrLinkBindingMismatch
	}
	st.Server = server
	return st, nil
}

func queryPortalBinding(ctx context.Context, st PersistedState, workspaceID string) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
	if st.ContextGeneration > math.MaxInt64 {
		return nil, ErrInvalidState
	}
	generation := int64(st.ContextGeneration)
	tenantID := st.TeamID
	client := iamv1connect.NewNativeSessionServiceClient(portalClient(st.Server, st.Grant, ""))
	ticket, err := client.IssueNativeTicket(ctx, &iamv1.IssueNativeTicketRequest{
		Audience: iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API,
		TenantId: tenantID, ExpectedContextGeneration: generation,
	})
	if err != nil {
		return nil, portalFailure(err)
	}
	if ticket.GetTenantId() != tenantID || ticket.GetContextGeneration() != generation ||
		ticket.GetAccessToken() == "" || ticket.GetAccessToken() == st.Grant {
		return nil, ErrLinkBindingMismatch
	}
	ws := workspacev1connect.NewWorkspaceNativeBindingServiceClient(portalClient(st.Server, ticket.GetAccessToken(), tenantID))
	res, err := ws.GetWorkspaceNativeBinding(ctx, &workspacev1.GetWorkspaceNativeBindingRequest{WorkspaceId: workspaceID})
	if err != nil {
		if remote, ok := errors.AsType[*connectrpc.Error](err); ok && remote.IsRemote() && remote.Code() == connectrpc.CodeNotFound {
			return nil, errors.Join(errPortalBindingAbsent, portalFailure(err))
		}
		return nil, portalFailure(err)
	}
	if err := checkPortalBinding(workspaceID, res); err != nil {
		return nil, err
	}
	return res, nil
}

func checkPortalBinding(workspaceID string, res *workspacev1.GetWorkspaceNativeBindingResponse) error {
	if res.GetWorkspaceId() != workspaceID || res.GetAccessRevision() < 0 {
		return ErrLinkBindingMismatch
	}
	if !res.GetBound() && (res.GetBoundToCallerSession() || res.GetCredentialId() != "") {
		return ErrLinkBindingMismatch
	}
	if res.GetBound() && !portalID(res.GetCredentialId(), "wcr") {
		return ErrLinkBindingMismatch
	}
	if !res.GetBound() || !res.GetBoundToCallerSession() {
		return errors.Join(errPortalBindingAbsent, ErrLinkBindingMismatch)
	}
	return nil
}
