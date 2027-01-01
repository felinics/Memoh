package cliapp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"strings"
	"time"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	portalNew        = "new_session"
	portalReuse      = "reuse_session"
	portalApproved   = workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_APPROVED
	portalAwaiting   = workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_AWAITING_APPROVAL
	portalClaimed    = workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_CLAIMED_BOUND
	portalStartOver  = "Return to Settings > Workspaces in 1.5 Web to start a new connection."
	portalClockGrace = 30 * time.Second
	maxApprovalWait  = 11 * time.Minute
)

var errPortalClaimClosed = errors.New("portal claim window closed")

type setupAuthorization struct {
	sessionID, teamID string
}

// Only non-secret transaction coordinates survive a process restart.
type portalCheckpoint struct {
	PortalMode          string      `json:"portal_mode,omitempty"`
	EnrollmentID        string      `json:"enrollment_id,omitempty"`
	ReuseSessionID      string      `json:"reuse_session_id,omitempty"`
	ClaimAttempted      bool        `json:"claim_attempted,omitzero"`
	ClaimAttemptedAt    time.Time   `json:"claim_attempted_at,omitzero"`
	ClaimExpiresAt      time.Time   `json:"claim_expires_at,omitzero"`
	PreviousHosting     hostingMode `json:"previous_hosting,omitempty"`
	PreviousManaged     bool        `json:"previous_managed,omitzero"`
	ReuseGeneration     uint64      `json:"reuse_generation,omitzero"`
	NewBindingPersisted bool        `json:"new_binding_persisted,omitzero"`
	NewCredentialID     string      `json:"new_credential_id,omitempty"`
}

type portalSetup struct {
	staged         setupReplacementRecord
	replacement    bool
	client         workspacev1connect.WorkspacePairingServiceClient
	claim          *ownerauth.PortalClaimSession
	sas            portalenrollment.SASInput
	claimExpiresAt time.Time
	claimStarted   time.Time
}

func checkEnrollmentEnvironment(server string, lookup func(string) (string, bool), tty func() bool) error {
	if isNonInteractiveSetupEnv(lookup) || !tty() {
		return clikit.Configf("setup requires an interactive controlling terminal outside CI or a managed terminal; the code was not used")
	}
	if env := detectExplicitPersonalEnvOverrides(server, lookup); len(env) != 0 {
		return clikit.Configf("unset %s before setup; the code was not used", strings.Join(env, ", "))
	}
	return nil
}

// A running owner can be authorizing or revoking even though its last durable
// state looks idle. Probe both IPC operations before touching the registration.
func checkOwnerCapability(ctx context.Context, dir string, snap ownerBindingSnapshot) error {
	lock, err := ownerauth.AcquireOwnerInstanceLock(dir)
	if err == nil {
		return lock.Release()
	}
	unavailable := clikit.Configf("cannot verify the running daemon's owner and workspace status; upgrade or restart the daemon before setup")
	if !errors.Is(err, ownerauth.ErrLockHeld) {
		return unavailable
	}
	rec, err := owneripc.ReadEndpointRecord(dir)
	if err != nil {
		return unavailable
	}
	client, err := owneripc.NewClientForRecord(rec, owneripc.ClientConfig{ServiceDir: dir, RequestTimeout: 2 * time.Second})
	if err != nil {
		return unavailable
	}
	st, err := client.Status(ctx, owneripc.StatusRequest{})
	if err != nil {
		return unavailable
	}
	ws, err := client.WorkspaceStatus(ctx)
	if err != nil || ws.RegistrationState == "" {
		return unavailable
	}
	return checkLiveSession(st, snap)
}

func checkLiveSession(st owneripc.StatusResponse, snap ownerBindingSnapshot) error {
	if st.Mode == owneripc.ModeRevoking || st.Mode == owneripc.ModeAuthorizing {
		return clikit.Configf("a session change is in progress; finish it before setup")
	}
	if st.Mode == owneripc.ModeActive || snap.mode == owneripc.ModeActive {
		if st.Mode != snap.mode || st.SessionID != snap.sessionID || st.TeamID != snap.teamID || st.ContextGeneration != snap.contextGeneration || !sameNormalizedOrigin(st.Server, snap.server) {
			return clikit.Configf("the active owner session changed; check the daemon before setup")
		}
	}
	return nil
}

func authorizeSetup(ctx context.Context, portal bool, snap ownerBindingSnapshot, r registration, summary replacementSummary, replace bool, prompt func(context.Context, confirmationPrompt) (bool, error)) (*setupAuthorization, error) {
	var body strings.Builder
	if !replace {
		writeNewTargetSummary(&body, summary)
	}
	q := confirmationPrompt{Question: "Connect this workspace?", DefaultYes: true}
	auth := &setupAuthorization{}
	switch snap.mode {
	case owneripc.ModeActive:
		if !sameNormalizedOrigin(snap.server, r.Server) || snap.teamID == "" || snap.userID == "" || snap.sessionID == "" {
			if !portal {
				return nil, legacySessionRequired()
			}
			return nil, clikit.Configf("the active session does not match this server; the code was not used")
		}
		fmt.Fprintf(&body, "\nAccount: %s\nTeam: %s\n", displayValue(snap.userID), displayValue(snap.teamID))
		q.Question = "Reuse this account and team?"
		q.DefaultYes = false
		auth.sessionID, auth.teamID = snap.sessionID, snap.teamID
	case "", owneripc.ModeSignedOut, owneripc.ModeExpired, owneripc.ModeRevoked:
		if !portal {
			return nil, legacySessionRequired()
		}
		if replace {
			return auth, nil
		}
	default:
		return nil, clikit.Configf("finish the current session change before setup; the code was not used")
	}
	q.Body = body.String()
	ok, err := prompt(ctx, q)
	if err != nil {
		return nil, mapReplacementPromptError(err)
	}
	if !ok {
		return nil, clikit.Configf("setup declined; the code was not used")
	}
	return auth, nil
}

func legacySessionRequired() error {
	return clikit.Configf("this code requires an existing session signed in to the same server on this device; the code was not used. %s", portalStartOver)
}

func (i *installation) confirmEnrollment(ctx context.Context, insp setupInspection, p *pairing, r registration, portal bool) (*installation, error) {
	if p.authorization != nil {
		return i, nil
	}
	if err := checkEnrollmentEnvironment(r.Server, os.LookupEnv, hasControllingTerminal); err != nil {
		return i, err
	}
	if err := checkOwnerCapability(ctx, i.root.Name(), insp.ownerSnap); err != nil {
		return i, err
	}
	summary := buildReplacementSummary(insp, scopeString(p.scope), r.Server, r.Connector, r.Workdir, insp.requestedHosting)
	current, err := i.reopenFresh(func() error {
		var promptErr error
		p.authorization, promptErr = authorizeSetup(ctx, portal, insp.ownerSnap, r, summary, insp.needsReplace, promptControllingTerminalYesNo)
		return promptErr
	})
	if err != nil {
		return nil, err
	}
	i = current
	if err = i.verifyNoSetupDrift(ctx, insp, p.foreground, nil); err != nil {
		return i, err
	}
	if !portal {
		i.confirmedSession = p.authorization.sessionID
	}
	return i, checkOwnerCapability(ctx, i.root.Name(), insp.ownerSnap)
}

func (i *installation) authorizeAndEnroll(ctx context.Context, insp setupInspection, p pairing, r registration, plan service.Command, code enrollmentCode, card setupCard, out, diag io.Writer) (*installation, setupMachineOutcome, error) {
	current, err := i.confirmEnrollment(ctx, insp, &p, r, code.portal)
	if err != nil {
		return current, setupMachineOutcome{}, err
	}
	i = current
	if code.portal {
		err = i.setupPortal(ctx, insp, p, r, plan, code, card, out, diag)
		return nil, setupMachineOutcome{portal: true}, mapSetupContextError(err)
	}
	var result setupMachineOutcome
	if insp.needsReplace {
		result, err = i.redeemAndStageReplacement(ctx, insp, p, r, plan, code, card, out, diag)
	} else {
		result, err = i.enroll(ctx, insp.requestedMode, plan, r, p, code, card, out, diag)
	}
	result.expectedSessionID = p.authorization.sessionID
	return i, result, err
}

func (a *portalSetup) pending() pendingEnrollmentRecord {
	s := a.staged
	return pendingEnrollmentRecord{
		portalCheckpoint: s.portalCheckpoint, Schema: pendingEnrollmentSchema, AttemptID: s.AttemptID,
		ServerOrigin: s.RequestedServer, ConnectorOrigin: s.RequestedConnector, OwnerScope: s.RequestedScope,
		Workdir: s.RequestedWorkdir, Hosting: s.RequestedHosting, NewWorkspaceID: s.NewWorkspaceID, NewTenantID: s.NewTenantID,
	}
}

func (a *portalSetup) save(i *installation) error {
	a.staged.ClaimExpiresAt = a.staged.ClaimExpiresAt.UTC()
	if a.replacement {
		return i.writeReplacement(a.staged)
	}
	return i.writePendingEnrollment(a.pending())
}

func (a *portalSetup) remove(i *installation) error {
	if a.replacement {
		r, found, err := i.readReplacement()
		if err != nil || !found || !r.equal(a.staged) {
			return clikit.Configf("staged replacement changed during setup")
		}
		return i.removeReplacement()
	}
	r, found, err := i.readPendingEnrollment()
	if err != nil || !found || r != a.pending() {
		return clikit.Configf("pending enrollment changed during setup")
	}
	return i.removePendingEnrollment()
}

func (i *installation) pinReuse(ctx context.Context, insp setupInspection, p pairing, req *workspacev1.RedeemPortalEnrollmentRequest) (*installation, error) {
	snap := insp.ownerSnap
	if snap.contextGeneration == 0 || snap.contextGeneration > math.MaxInt64 || snap.sessionID != p.authorization.sessionID || snap.teamID != p.authorization.teamID {
		return nil, clikit.Configf("cannot verify the active session generation; the code was not used")
	}
	gen := int64(snap.contextGeneration)
	req.ExpectedContextGeneration = &gen
	req.SessionMode = workspacev1.PortalSessionMode_PORTAL_SESSION_MODE_REUSE_SESSION
	req.ExpectedReuseSessionId = snap.sessionID
	b := insp.oldNativeBinding
	if b == nil && !snap.hasBinding {
		return i, nil
	}
	if !insp.matchesPortalBinding(p.server) {
		return nil, clikit.Configf("the existing workspace binding does not match the registration; the code was not used")
	}
	// Neither the service lock nor the owner lock belongs to this network
	// read. Check the full local snapshot again before spending the token.
	dir := i.root.Name()
	current, err := i.reopenFresh(func() error {
		revision, readErr := ownerauth.ReadPortalBindingRevision(ctx, dir, p.server, snap.teamID, snap.sessionID, snap.contextGeneration, *b)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if readErr != nil || revision < 0 {
			return clikit.Configf("cannot verify the existing workspace binding and access revision; the code was not used")
		}
		req.ExpectedOldWorkspaceId, req.ExpectedOldCredentialId = b.WorkspaceID, b.CredentialID
		req.ExpectedOldAccessRevision = &revision
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err = current.verifyNoSetupDrift(ctx, insp, p.foreground, nil); err == nil {
		err = checkOwnerCapability(ctx, dir, snap)
	}
	if err != nil {
		current.close()
		return nil, err
	}
	return current, nil
}

func (insp setupInspection) matchesPortalBinding(server string) bool {
	b := insp.oldNativeBinding
	return b != nil && insp.hasReg && insp.ownerSnap.hasBinding && *b == insp.ownerSnap.binding &&
		b.WorkspaceID == insp.prevReg.Workspace && sameNormalizedOrigin(b.APIBase, server)
}

func (i *installation) setupPortal(ctx context.Context, insp setupInspection, p pairing, r registration, plan service.Command, code enrollmentCode, card setupCard, out, diag io.Writer) error {
	defer i.close()
	host, err := os.Hostname()
	if err != nil || host == "" || displayValue(host) != host || displayValue(r.Workdir) != r.Workdir || displayValue(p.name) != p.name {
		return clikit.Configf("cannot safely identify the device or directory; the code was not used")
	}
	dir := i.root.Name()
	claim, err := ownerauth.NewPortalClaimSession(dir, r.Connector, "", p.scope)
	if err != nil {
		return clikit.Configf("cannot prepare portal approval")
	}
	defer claim.Close()
	attempt := uuid.NewV4()
	s := setupReplacementRecord{
		Schema: setupReplacementSchema, Previous: buildPreviousRecord(insp.prevReg, insp.hasReg), AttemptID: attempt.String(),
		RequestedServer: r.Server, RequestedConnector: r.Connector, RequestedWorkdir: r.Workdir,
		RequestedScope: scopeString(p.scope), RequestedHosting: insp.requestedHosting,
	}
	s.PortalMode, s.ReuseSessionID = portalNew, p.authorization.sessionID
	req := &workspacev1.RedeemPortalEnrollmentRequest{
		Token: code.raw, AttemptId: s.AttemptID, CodeChallenge: claim.CodeChallenge(), PollProofSha256: claim.PollProofSHA256(),
		OwnerScope: p.scope, Hostname: host, DeviceName: p.name, WorkspaceName: p.explicitName, Workdir: r.Workdir,
		Platform: runtime.GOOS, Arch: runtime.GOARCH, ClientVersion: clientversion.SemVer(),
		SessionMode: workspacev1.PortalSessionMode_PORTAL_SESSION_MODE_NEW_SESSION,
	}
	if s.ReuseSessionID != "" {
		s.PortalMode = portalReuse
		s.ReuseGeneration = insp.ownerSnap.contextGeneration
		i, err = i.pinReuse(ctx, insp, p, req)
		if err != nil {
			return err
		}
		defer i.close()
	}
	challenge, err := base64.RawURLEncoding.DecodeString(req.GetCodeChallenge())
	if err != nil || len(challenge) != 32 {
		return clikit.Configf("cannot prepare portal verification")
	}
	a := portalSetup{
		staged: s, replacement: insp.needsReplace, client: newPairingClient(r.Server, newTransport), claim: claim,
		sas: portalenrollment.SASInput{Environment: code.environment, AttemptID: attempt, OwnerScope: s.RequestedScope, SessionMode: s.PortalMode, CodeChallengeSHA256: [32]byte(challenge)},
	}
	if err = a.save(i); err != nil {
		return err
	}
	return a.finishApproval(ctx, i, insp, p, r, plan, req, card, out, diag)
}

func (a *portalSetup) finishApproval(ctx context.Context, i *installation, insp setupInspection, p pairing, r registration, plan service.Command, req *workspacev1.RedeemPortalEnrollmentRequest, card setupCard, out, diag io.Writer) error {
	s := a.staged
	dir := i.root.Name()
	before := insp
	if a.replacement {
		before.priorRec, before.hasPrior = s, true
	} else {
		before.pendingEnroll, before.hasPendingEnroll = a.pending(), true
	}
	// Do not hold G during browser approval. The checkpoint and all snapshots
	// are compared again before a service can be stopped.
	var approvalErr error
	local, err := i.reopenFresh(func() error {
		approvalErr = a.awaitApproval(ctx, req, out)
		if approvalErr == nil && !a.replacement {
			approvalErr = handoffOwnerOnlyDaemon(ctx, dir)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	defer local.close()
	if approvalErr != nil {
		a.discard(local, insp)
		return approvalErr
	}
	if err = local.verifyNoSetupDrift(ctx, before, p.foreground, nil); err != nil {
		a.discard(local, insp)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return clikit.ConfigWithHint("local state changed during portal approval", portalStartOver)
	}
	if err = checkOwnerCapability(ctx, dir, insp.ownerSnap); err != nil {
		a.discard(local, insp)
		return err
	}
	return a.finishHandoff(ctx, local, insp, r, plan, card, out, diag)
}

func (a *portalSetup) finishHandoff(ctx context.Context, local *installation, insp setupInspection, r registration, plan service.Command, card setupCard, out, diag io.Writer) error {
	r.Workspace, r.TenantID, r.OwnerScope = a.sas.ReservedWorkspaceID, a.sas.TenantID, a.staged.RequestedScope
	if a.staged.PortalMode == portalReuse && r.TenantID != insp.ownerSnap.teamID {
		a.discard(local, insp)
		return clikit.Configf("approval does not match the confirmed team")
	}
	if r.Workspace == insp.prevReg.Workspace || ensureFreshWorkspaceStateDir(local.root, r.Workspace, local.hosting.checkLock) != nil {
		a.discard(local, insp)
		return clikit.Configf("reserved workspace conflicts with local state")
	}
	a.staged.NewWorkspaceID, a.staged.NewTenantID, a.staged.NewOwnerScope = r.Workspace, r.TenantID, r.OwnerScope
	a.staged.EnrollmentID, a.staged.ReceiptConfirmed = a.sas.EnrollmentID, true
	a.staged.ClaimExpiresAt = a.claimExpiresAt
	if err := a.save(local); err != nil {
		return err
	}
	rc := buildResumeContext(a.staged, r, plan, insp.requestedMode, insp, false, card)
	rc.isResume = false
	if err := a.claimAndPublish(ctx, local, rc); err != nil {
		return err
	}
	a.claim.Close()
	return a.activate(ctx, local, rc, out, diag)
}

func (a *portalSetup) discard(local *installation, insp setupInspection) {
	if !a.replacement || !insp.hasPrior {
		_ = a.remove(local)
		return
	}
	if current, ok, err := local.readReplacement(); err == nil && ok && current.equal(a.staged) {
		_ = local.writeReplacement(insp.priorRec)
	}
}

func (a *portalSetup) cancel(ctx context.Context) {
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, _ = a.client.CancelPortalEnrollmentByProof(stop, &workspacev1.CancelPortalEnrollmentByProofRequest{AttemptId: a.staged.AttemptID, PollProof: a.claim.PollProof()})
}

func (a *portalSetup) progress(ctx context.Context) (*workspacev1.GetPortalEnrollmentProgressResponse, error) {
	poll, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return a.client.GetPortalEnrollmentProgress(poll, &workspacev1.GetPortalEnrollmentProgressRequest{AttemptId: a.staged.AttemptID, PollProof: a.claim.PollProof()})
}

func portalIdentifier(id, prefix string) bool {
	got, v, err := typeid.ParseAny(id)
	return err == nil && got == prefix && v != uuid.Nil()
}

func (a *portalSetup) verifyReceipt(req *workspacev1.RedeemPortalEnrollmentRequest, res *workspacev1.GetPortalEnrollmentProgressResponse) error {
	sas := a.sas
	sas.TenantID, sas.EnrollmentID, sas.ReservedWorkspaceID = res.GetTenantId(), res.GetEnrollmentId(), res.GetReservedWorkspaceId()
	if !portalIdentifier(sas.TenantID, "tnt") || !portalIdentifier(sas.EnrollmentID, "wen") ||
		res.GetSessionMode() != req.GetSessionMode() || res.GetOwnerScope() != req.GetOwnerScope() ||
		(a.sas.EnrollmentID != "" && a.sas != sas) || !portalenrollment.VerifyFingerprint(sas, res.GetVerificationFingerprint()) ||
		a.claim.ExpectWorkspace(sas.ReservedWorkspaceID) != nil {
		return clikit.Configf("portal verification fingerprint or target mismatch; do not approve")
	}
	a.sas = sas
	return nil
}

func (a *portalSetup) awaitApproval(ctx context.Context, req *workspacev1.RedeemPortalEnrollmentRequest, out io.Writer) (err error) {
	defer func() {
		if ctx.Err() != nil {
			a.cancel(ctx)
			err = ctx.Err()
		}
	}()
	redeem, cancel := context.WithTimeout(ctx, requestTimeout)
	receipt, rpcErr := a.client.RedeemPortalEnrollment(redeem, req)
	cancel()
	req.Token = ""
	var res *workspacev1.GetPortalEnrollmentProgressResponse
	if rpcErr == nil && receipt != nil {
		res = &workspacev1.GetPortalEnrollmentProgressResponse{
			EnrollmentId: receipt.GetEnrollmentId(), TenantId: receipt.GetTenantId(), ReservedWorkspaceId: receipt.GetReservedWorkspaceId(),
			OwnerScope: receipt.GetOwnerScope(), SessionMode: receipt.GetSessionMode(), VerificationFingerprint: receipt.GetVerificationFingerprint(),
			ApprovalExpiresAt: receipt.GetApprovalExpiresAt(), PollIntervalSeconds: receipt.GetPollIntervalSeconds(), State: portalAwaiting,
		}
	} else if rpcErr != nil && classifyPairingRPCError(rpcErr).outcome == pairingOutcomeRejected {
		return formatPairingRPCError("redeem portal enrollment", rpcErr)
	}
	return a.pollApproval(ctx, req, res, out)
}

func approvalBudget(expires *timestamppb.Timestamp) time.Duration {
	if !expires.IsValid() {
		return maxApprovalWait
	}
	return max(0, min(maxApprovalWait-portalClockGrace, time.Until(expires.AsTime()))+portalClockGrace)
}

func (a *portalSetup) pollApproval(ctx context.Context, req *workspacev1.RedeemPortalEnrollmentRequest, res *workspacev1.GetPortalEnrollmentProgressResponse, out io.Writer) error {
	// An ambiguous response is recovered only by proof, never by replaying
	// redemption. Pin the first verified receipt across all later polls.
	if res == nil {
		recoverCtx, stop := context.WithTimeout(ctx, maxApprovalWait)
		defer stop()
		var err error
		res, err = a.nextProgress(ctx, recoverCtx, 0)
		if err != nil {
			return err
		}
	}
	limited, stop := context.WithTimeout(ctx, approvalBudget(res.GetApprovalExpiresAt()))
	defer stop()
	for shown := false; ; shown = true {
		if err := checkApprovalState(res.GetState()); err != nil {
			return err
		}
		if err := a.verifyReceipt(req, res); err != nil {
			a.cancel(ctx)
			return err
		}
		if !shown {
			if _, err := fmt.Fprintf(out, "Device: %s (%s)\nDirectory: %s\nVerification fingerprint: %s\nCompare these details in the original 1.5 Web dialog. Click Approve only if they match.\n", displayValue(req.GetDeviceName()), displayValue(req.GetHostname()), displayValue(req.GetWorkdir()), res.GetVerificationFingerprint()); err != nil {
				a.cancel(ctx)
				return clikit.Configf("cannot display the verification fingerprint")
			}
		}
		if res.GetState() == portalApproved {
			if !res.GetClaimExpiresAt().IsValid() {
				return clikit.Configf("approved enrollment has no valid claim deadline")
			}
			a.claimExpiresAt = res.GetClaimExpiresAt().AsTime()
			return nil
		}
		delay := time.Duration(max(res.GetPollIntervalSeconds(), 1)) * time.Second
		next, err := a.nextProgress(ctx, limited, delay)
		if err != nil {
			return err
		}
		res = next
	}
}

func (a *portalSetup) nextProgress(ctx, limited context.Context, delay time.Duration) (*workspacev1.GetPortalEnrollmentProgressResponse, error) {
	for limited.Err() == nil {
		select {
		case <-limited.Done():
			continue
		case <-time.After(delay):
		}
		res, err := a.progress(limited)
		if err == nil {
			return res, nil
		}
		if limited.Err() == nil && classifyPairingRPCError(err).outcome == pairingOutcomeRejected {
			return nil, clikit.Configf("portal enrollment progress unavailable; check the original Web dialog")
		}
		delay = 2 * time.Second
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A decision can commit just as the local timer fires. Read once more
	// under the parent context, never under the expired polling deadline.
	final, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := a.progress(final)
	if err != nil || res.GetState() == portalAwaiting {
		return nil, clikit.Configf("portal approval timed out; check the original Web dialog")
	}
	return res, nil
}

func checkApprovalState(state workspacev1.PortalEnrollmentState) error {
	switch state {
	case portalAwaiting, portalApproved:
		return nil
	case workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_DENIED:
		return clikit.Configf("portal approval denied")
	case workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_CANCELED:
		return clikit.Configf("portal approval canceled")
	case workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_EXPIRED:
		return clikit.Configf("portal approval expired")
	default:
		return clikit.Configf("unexpected portal enrollment state")
	}
}

func portalOwnerSnapshot(dir string) (ownerBindingSnapshot, error) {
	st, exists, err := ownerauth.ReadStateSummary(dir)
	if err != nil {
		return ownerBindingSnapshot{}, clikit.Configf("cannot verify local owner state")
	}
	snap := ownerBindingSnapshot{
		hasState: exists, mode: st.Mode, sessionID: st.SessionID, teamID: st.TeamID,
		userID: st.UserID, server: st.Server, connector: st.Connector, contextGeneration: st.ContextGeneration,
	}
	if st.LinkBinding != nil {
		snap.hasBinding = true
		snap.binding = *st.LinkBinding
	}
	return snap, nil
}

func waitOwnerHandoff(ctx context.Context, dir string) (*ownerauth.OwnerInstanceLock, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		lock, err := ownerauth.AcquireOwnerInstanceLock(dir)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, ownerauth.ErrLockHeld) {
			return nil, clikit.Configf("cannot secure the local session")
		}
		select {
		case <-wait.Done():
			return nil, wait.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (a *portalSetup) resumeHint() string {
	if a.replacement {
		return "Run 'memoh setup --resume-replacement " + a.staged.NewWorkspaceID + "' without a new code."
	}
	return "Run 'memoh setup --resume-enrollment' without a new code."
}

func (a *portalSetup) handleStopFailure(ctx context.Context, i *installation, rc replacementContext, cause error) error {
	if ctx.Err() != nil {
		return mapSetupContextError(ctx.Err())
	}
	state := i.previousServiceState(ctx, rc)
	if ctx.Err() != nil {
		return mapSetupContextError(ctx.Err())
	}
	if state != instanceStateStopped {
		return cause
	}
	// Unregistration can finish before the old process releases its lock.
	// Confirm the handoff without holding W across service activation.
	release, err := i.lockPreviousWorkspace(ctx, rc)
	if err != nil {
		if ctx.Err() != nil {
			return mapSetupContextError(ctx.Err())
		}
		return errors.Join(cause, err)
	}
	release()
	return a.abortBeforeCommit(ctx, i, rc, cause)
}

func (a *portalSetup) claimAndPublish(ctx context.Context, i *installation, rc replacementContext) (result error) {
	if err := i.stopReplacementService(ctx, rc); err != nil {
		return a.handleStopFailure(ctx, i, rc, err)
	}
	// This defer runs after W and O are released. Only a known non-commit
	// permits restoration; transport errors and failed publication do not.
	restore := true
	defer func() {
		if restore {
			result = a.abortBeforeCommit(ctx, i, rc, result)
		}
	}()
	release, err := i.lockPreviousWorkspace(ctx, rc)
	if err != nil {
		return err
	}
	defer release()
	dir := i.root.Name()
	lock, err := waitOwnerHandoff(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	if err = a.prepareClaim(ctx, i, rc); err != nil {
		return err
	}
	restore = false
	binding, err := a.sendClaim(ctx)
	if ownerauth.IsClaimRejected(err) {
		restore = true
		return clikit.ConfigWithHint("the server rejected the workspace claim", portalStartOver)
	}
	if err != nil {
		binding, err = a.resolveClaim(ctx)
		if err != nil {
			return err
		}
	}
	return a.publish(i, rc, binding)
}

func (a *portalSetup) sendClaim(ctx context.Context) (ownerauth.LinkBinding, error) {
	claim := a.claim.ClaimNewSession
	if a.staged.PortalMode == portalReuse {
		claim = a.claim.ClaimReuseSession
	}
	s := a.staged
	return claim(ctx, s.RequestedServer, s.NewTenantID, s.EnrollmentID, s.AttemptID)
}

func previousServiceManaged(rc replacementContext) bool {
	return rc.hasOldReg && rc.oldReg.Workspace != "" && (rc.priorRunning || rc.priorSnap.State == service.SnapshotOwned || rc.priorHosting.mode == hostingModeDetached)
}

func (a *portalSetup) abortBeforeCommit(ctx context.Context, i *installation, rc replacementContext, cause error) error {
	if ctx.Err() != nil {
		return mapSetupContextError(ctx.Err())
	}
	if !a.replacement {
		return errors.Join(cause, a.remove(i))
	}
	if previousServiceManaged(rc) && !restorePortalService(ctx, i, rc) {
		return errors.Join(cause, clikit.Configf("previous service could not be safely restored; check the local registration and daemon status"))
	}
	// A failed durable write may have left either the old or the new
	// checkpoint on disk. Remove only this attempt, never its successor.
	record, found, err := i.readReplacement()
	if err != nil {
		return errors.Join(cause, err)
	}
	if found && (record.equal(rc.staged) || record.equal(a.staged)) {
		return errors.Join(cause, i.removeReplacement())
	}
	return cause
}

func restorePortalService(ctx context.Context, i *installation, rc replacementContext) bool {
	if !i.valid() || checkNoActiveUpdate(i.root) != nil || rc.expectedOwnerSnap == nil {
		return false
	}
	current, ok, err := i.read()
	if err != nil || !ok || current != rc.oldReg {
		return false
	}
	snap, err := portalOwnerSnapshot(i.root.Name())
	if err != nil || snap != *rc.expectedOwnerSnap {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	return i.tryRestoreOldService(ctx, rc)
}

func (a *portalSetup) prepareClaim(ctx context.Context, i *installation, rc replacementContext) error {
	snap, err := portalOwnerSnapshot(i.root.Name())
	if err != nil || rc.expectedOwnerSnap == nil || snap != *rc.expectedOwnerSnap {
		return clikit.ConfigWithHint("local session changed before claim", portalStartOver)
	}
	if err = a.checkTarget(i, rc); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	a.staged.PreviousManaged = previousServiceManaged(rc)
	a.staged.PreviousHosting = rc.priorHosting.mode
	if prev := a.staged.Previous; prev != nil && snap.hasBinding {
		// Preserve the pre-write snapshot for cleanup if persistence fails.
		previous := *prev
		previous.NativeCredentialID = snap.binding.CredentialID
		previous.NativeLinkTenantID = snap.binding.LinkTenantID
		a.staged.Previous = &previous
	}
	a.claimStarted = time.Now()
	a.staged.ClaimAttemptedAt = a.claimStarted.UTC()
	a.staged.ClaimAttempted = true
	return a.save(i)
}

func (a *portalSetup) checkTarget(i *installation, rc replacementContext) error {
	r, exists, err := i.read()
	workdir, pathErr := projectDir(rc.newReg.Workdir)
	if !i.valid() || err != nil || pathErr != nil || workdir != rc.newReg.Workdir || !matchesStagedPrevious(a.staged.Previous, r, exists) {
		return clikit.Configf("registration or directory changed before portal handoff")
	}
	return checkNoActiveUpdate(i.root)
}

func (a *portalSetup) resolveClaim(ctx context.Context) (ownerauth.LinkBinding, error) {
	s := a.staged
	progress, err := a.progress(ctx)
	if err == nil && progress.GetState() == portalClaimed && progress.GetEnrollmentId() == s.EnrollmentID &&
		progress.GetReservedWorkspaceId() == s.NewWorkspaceID && progress.GetTenantId() == s.NewTenantID &&
		portalenrollment.VerifyFingerprint(a.sas, progress.GetVerificationFingerprint()) {
		if s.PortalMode == portalNew {
			return ownerauth.LinkBinding{}, clikit.ConfigWithHint("the new session was claimed but could not be saved; it will expire unconfirmed in five minutes", portalStartOver)
		}
		if binding, recoverErr := a.claim.RecoverReuseBinding(ctx, s.RequestedServer, s.NewTenantID, s.NewWorkspaceID); recoverErr == nil {
			return binding, nil
		}
	}
	if ctx.Err() != nil {
		return ownerauth.LinkBinding{}, ctx.Err()
	}
	return ownerauth.LinkBinding{}, clikit.ConfigWithHint("claim outcome unknown; do not repeat setup or restart the previous service", a.resumeHint())
}

// A matching owner binding is the commit witness, even if a crash prevented
// the checkpoint update. Portal Claim already migrated the old binding.
func (a *portalSetup) publish(i *installation, rc replacementContext, binding ownerauth.LinkBinding) error {
	s := &a.staged
	if binding.WorkspaceID != s.NewWorkspaceID || binding.CredentialID == "" || binding.LinkTenantID != s.NewTenantID ||
		!sameNormalizedOrigin(binding.APIBase, s.RequestedServer) || !sameNormalizedOrigin(binding.ConnectorBase, s.RequestedConnector) ||
		(s.NewCredentialID != "" && binding.CredentialID != s.NewCredentialID) {
		return clikit.Configf("the local binding does not match the approved workspace")
	}
	s.NewCredentialID, s.NewBindingPersisted = binding.CredentialID, true
	if err := a.save(i); err != nil {
		return clikit.ConfigWithHint("could not record the new binding", a.resumeHint())
	}
	if !rc.alreadyPublished {
		if err := i.write(rc.newReg); err != nil {
			return clikit.ConfigWithHint("could not publish the approved workspace", a.resumeHint())
		}
	}
	if i.installMeta != nil {
		if err := i.writeInstallation(*i.installMeta); err != nil {
			return clikit.ConfigWithHint("cannot save installation metadata", a.resumeHint())
		}
	}
	if a.replacement {
		return i.removePendingEnrollment()
	}
	return nil
}

func (a *portalSetup) activate(ctx context.Context, i *installation, rc replacementContext, out, diag io.Writer) error {
	s := a.staged
	c := portalCompletion{EnrollmentID: s.EnrollmentID, WorkspaceID: s.NewWorkspaceID, CredentialID: s.NewCredentialID, ServerURL: s.RequestedServer}
	dir := i.root.Name()
	if rc.requestedMode == hostingModeForeground {
		if err := writePendingPortalComplete(dir, c); err != nil {
			return err
		}
		if err := a.cleanup(ctx, i, rc, diag); err != nil {
			return err
		}
		if err := i.releasePortalLock(); err != nil {
			return err
		}
		rc.card.name, rc.card.workspaceID, rc.card.tenantID = s.NewWorkspaceID, s.NewWorkspaceID, s.NewTenantID
		return i.activateSetupForeground(ctx, rc.newReg, rc.card, out, diag)
	}
	if err := startPortalBackground(ctx, i, rc); err != nil {
		return clikit.ConfigWithHint("cannot start the approved workspace", a.resumeHint())
	}
	i.close()
	if err := waitPortalComplete(ctx, dir, c); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return clikit.ConfigWithHint("workspace heartbeat or server completion was not confirmed", a.resumeHint())
	}
	current, err := openInstallation(i.launcher, dir)
	if err != nil {
		return err
	}
	defer current.close()
	current.purgeLegacyTarget = i.purgeLegacyTarget
	if reg, ok, readErr := current.read(); readErr != nil || !ok || reg != rc.newReg {
		return clikit.Configf("registration changed during portal completion")
	}
	if err = a.cleanup(ctx, current, rc, diag); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "Machine: Online · Personal session: Signed in · Workspace: Bound")
	return nil
}

func (a *portalSetup) cleanup(ctx context.Context, i *installation, rc replacementContext, diag io.Writer) error {
	if rc.hasOldReg && rc.oldReg.Workspace != "" && rc.oldReg.Workspace != rc.newReg.Workspace {
		if err := i.purgeLegacyCredential(ctx, rc.oldReg.Connector, rc.oldReg.Workspace); err != nil {
			writeCleanupWarning(diag, rc.oldReg.Workspace, "check the local credential store")
		}
	}
	return a.remove(i)
}

// Retain the directory handle for the existing hosting handshake, but never
// retain G while starting the daemon or waiting for the first heartbeat.
func (i *installation) releasePortalLock() error {
	if !i.valid() {
		return clikit.Configf("registration lock changed during handoff")
	}
	err := i.lock.Release()
	i.lock = nil
	return err
}

func startPortalBackground(ctx context.Context, i *installation, rc replacementContext) error {
	if rc.alreadyPublished && rc.priorRunning {
		return i.releasePortalLock()
	}
	r := rc.newReg
	if rc.requestedMode == hostingModeDetached {
		return i.startPortalDetached(ctx, r)
	}
	plan := rc.plan
	if rc.alreadyPublished && rc.priorSnap.State == service.SnapshotOwned {
		plan = plan.Replacing(rc.priorSnap)
	}
	cmd, err := plan.Bind(r.Workspace, registerCommand)
	if err != nil {
		return err
	}
	if i.hosting.nonSystemd {
		if err = i.writeSystemdHosting(r); err != nil {
			return err
		}
	}
	if err = i.releasePortalLock(); err != nil {
		return err
	}
	return i.manage(cmd, ctx, i.launcher, io.Discard)
}

func (i *installation) startPortalDetached(ctx context.Context, r registration) error {
	wsDir, err := i.prepareDetachedLaunchAuthorized(ctx, r, true)
	if err != nil {
		return err
	}
	host, err := i.recordDetachedStarting(r)
	if err != nil {
		return err
	}
	if i.hosting.startDetached == nil {
		return clikit.Configf("detached hosting is unavailable")
	}
	if err = i.releasePortalLock(); err != nil {
		return err
	}
	if err = i.hosting.startDetached(ctx, i, r, host.InstanceID, wsDir); err != nil {
		return i.handleDetachedLaunchError(err, host, wsDir)
	}
	return nil
}

func (i *installation) resumePortal(ctx context.Context, p pairing, stdin *os.File, out, diag io.Writer) (bool, error) {
	staged, exists, err := i.readReplacement()
	if err != nil {
		return false, err
	}
	a := portalSetup{replacement: exists && staged.PortalMode != ""}
	switch {
	case a.replacement:
		if p.resumeReplacement != "" && p.resumeReplacement != staged.NewWorkspaceID {
			return true, clikit.Configf("workspace does not match the staged replacement")
		}
		if p.resumeEnrollment && staged.NewWorkspaceID != "" {
			return true, clikit.Configf("use --resume-replacement %s for this approved workspace", staged.NewWorkspaceID)
		}
		a.staged = staged
	case p.resumeEnrollment:
		pending, ok, readErr := i.readPendingEnrollment()
		if readErr != nil || !ok || pending.PortalMode == "" {
			return false, readErr
		}
		a.staged = setupReplacementRecord{
			Schema: setupReplacementSchema, portalCheckpoint: pending.portalCheckpoint,
			AttemptID: pending.AttemptID, RequestedServer: pending.ServerOrigin, RequestedConnector: pending.ConnectorOrigin,
			RequestedWorkdir: pending.Workdir, RequestedScope: pending.OwnerScope, RequestedHosting: pending.Hosting,
			NewWorkspaceID: pending.NewWorkspaceID, NewTenantID: pending.NewTenantID, NewOwnerScope: pending.OwnerScope,
		}
	default:
		return false, nil
	}
	if isPipeStdin(stdin) {
		return true, clikit.Usagef("cannot pass a code when resuming portal setup")
	}
	if err = checkNoActiveUpdate(i.root); err != nil {
		return true, err
	}
	return true, a.resume(ctx, i, out, diag)
}

func (a *portalSetup) resume(ctx context.Context, i *installation, out, diag io.Writer) error {
	s := a.staged
	if !s.ClaimAttempted {
		if err := a.remove(i); err != nil {
			return err
		}
		return clikit.ConfigWithHint("portal approval cannot be resumed after its verification secret was lost", portalStartOver)
	}
	r := registration{Server: s.RequestedServer, Connector: s.RequestedConnector, Workdir: s.RequestedWorkdir, Workspace: s.NewWorkspaceID, TenantID: s.NewTenantID, OwnerScope: s.RequestedScope}
	if !r.valid() || !portalIdentifier(s.EnrollmentID, "wen") || !portalIdentifier(r.TenantID, "tnt") {
		return clikit.Configf("invalid approved workspace record")
	}
	mode, err := resolveResumeHostingMode(s.RequestedHosting, i.hosting.nonSystemd)
	if err != nil {
		return err
	}
	insp, err := i.inspectExistingState(ctx, mode == hostingModeForeground)
	if err != nil {
		return err
	}
	published := insp.hasReg && insp.prevReg == r
	rc := buildResumeContext(s, r, service.Command{}, mode, insp, published, setupCard{})
	if !published && !matchesStagedPrevious(s.Previous, insp.prevReg, insp.hasReg) {
		return clikit.Configf("current registration no longer matches the staged replacement")
	}
	if err = checkOwnerCapability(ctx, i.root.Name(), insp.ownerSnap); err != nil {
		return err
	}
	if err = a.resumeBinding(ctx, i, &rc, insp.ownerSnap); err != nil {
		if errors.Is(err, errPortalClaimClosed) {
			return a.finishExpiredClaim(ctx, i, rc, insp)
		}
		return err
	}
	return a.activate(ctx, i, rc, out, diag)
}

func (a *portalSetup) resumeBinding(ctx context.Context, i *installation, rc *replacementContext, snap ownerBindingSnapshot) error {
	if !rc.alreadyPublished {
		lock, err := waitOwnerHandoff(ctx, i.root.Name())
		if err != nil {
			return err
		}
		defer func() { _ = lock.Release() }()
		current, err := portalOwnerSnapshot(i.root.Name())
		if err != nil || current != snap {
			return clikit.Configf("session changed while resuming portal setup")
		}
	}
	return a.publishRecovered(ctx, i, rc, snap)
}

func (a *portalSetup) publishRecovered(ctx context.Context, i *installation, rc *replacementContext, snap ownerBindingSnapshot) error {
	s := a.staged
	binding, err := a.recoverClaim(ctx, i, *rc, snap)
	if err != nil {
		return err
	}
	rc.plan, err = i.prepare(rc.newReg)
	if err != nil {
		return err
	}
	rc.card, err = newSetupCard(rc.newReg.Workdir, parseScopeValue(s.RequestedScope))
	if err != nil {
		return err
	}
	if !rc.alreadyPublished {
		if err = a.checkTarget(i, *rc); err != nil {
			return err
		}
	}
	return a.publish(i, *rc, binding)
}

func (a *portalSetup) recoverClaim(ctx context.Context, i *installation, rc replacementContext, snap ownerBindingSnapshot) (ownerauth.LinkBinding, error) {
	s := a.staged
	active := snap.mode == owneripc.ModeActive && snap.teamID == s.NewTenantID
	if active && snap.hasBinding && snap.binding.WorkspaceID == s.NewWorkspaceID {
		if s.PortalMode == portalReuse && snap.sessionID != s.ReuseSessionID {
			return ownerauth.LinkBinding{}, clikit.Configf("the approved session changed")
		}
		return snap.binding, nil
	}
	if s.PortalMode == portalReuse && !rc.alreadyPublished && !s.NewBindingPersisted && s.matchesReuseSnapshot(snap) {
		claim, err := ownerauth.NewPortalClaimSession(i.root.Name(), s.RequestedConnector, s.NewWorkspaceID, rc.ownerScope)
		if err != nil {
			return ownerauth.LinkBinding{}, err
		}
		defer claim.Close()
		binding, err := claim.RecoverReuseBinding(ctx, s.RequestedServer, s.NewTenantID, s.NewWorkspaceID)
		if err == nil {
			return binding, nil
		}
		if !ownerauth.IsPortalBindingAbsent(err) {
			return ownerauth.LinkBinding{}, clikit.ConfigWithHint("claim outcome is unresolved; authenticated verification failed", a.resumeHint())
		}
	}
	if a.claimWindowClosed(i) {
		return ownerauth.LinkBinding{}, errPortalClaimClosed
	}
	return ownerauth.LinkBinding{}, clikit.Configf("no matching local binding; claim outcome is unresolved. Do not replay the claim. An unconfirmed new session expires after five minutes")
}

func (a *portalSetup) claimWindowClosed(i *installation) bool {
	// Keep the monotonic clock in-process. Across restarts the persisted
	// local start still protects against a constant offset from server time.
	started := a.claimStarted
	if started.IsZero() {
		started = a.staged.ClaimAttemptedAt
	}
	if started.IsZero() {
		// Older checkpoints lack a local start; wait from the last write.
		name := pendingEnrollmentFile
		if a.replacement {
			name = setupReplacementFile
		}
		info, err := i.root.Lstat(name)
		if err != nil {
			return false
		}
		started = info.ModTime()
	}
	now := time.Now()
	return now.After(a.staged.ClaimExpiresAt.Add(portalClockGrace)) &&
		now.Sub(started) >= 2*time.Minute+portalClockGrace
}

func (s setupReplacementRecord) matchesReuseSnapshot(snap ownerBindingSnapshot) bool {
	if snap.mode != owneripc.ModeActive || snap.sessionID != s.ReuseSessionID || snap.teamID != s.NewTenantID || snap.contextGeneration != s.ReuseGeneration {
		return false
	}
	if s.Previous == nil || s.Previous.NativeCredentialID == "" {
		return !snap.hasBinding
	}
	return snap.hasBinding && snap.binding.WorkspaceID == s.Previous.Workspace && snap.binding.CredentialID == s.Previous.NativeCredentialID
}

// Called only after the owner lock has been released. Expiry closes the
// claim window; it does not by itself prove the old binding is still valid.
func (a *portalSetup) finishExpiredClaim(ctx context.Context, i *installation, rc replacementContext, insp setupInspection) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s := a.staged
	message := "portal claim expired without a recoverable binding"
	if s.PreviousManaged && !rc.alreadyPublished && !s.NewBindingPersisted && !rc.priorRunning && a.canRestoreExpired(ctx, i, insp.ownerSnap) {
		rc.priorRunning = true
		rc.priorHosting.mode = s.PreviousHosting
		if restorePortalService(ctx, i, rc) {
			message += "; the previous service was restored"
		} else {
			message += "; the previous service could not be restored"
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := a.remove(i); err != nil {
		return err
	}
	return clikit.ConfigWithHint(message, portalStartOver)
}

func (a *portalSetup) canRestoreExpired(ctx context.Context, i *installation, snap ownerBindingSnapshot) bool {
	s := a.staged
	if s.PortalMode == portalNew {
		return snap.mode != owneripc.ModeActive && !snap.hasBinding
	}
	if !s.matchesReuseSnapshot(snap) || !snap.hasBinding {
		return false
	}
	_, err := ownerauth.ReadPortalBindingRevision(ctx, i.root.Name(), s.RequestedServer, s.NewTenantID, s.ReuseSessionID, s.ReuseGeneration, snap.binding)
	return err == nil
}
