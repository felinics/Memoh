package transport

import (
	"context"
	"time"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const portalPollSeconds = 2

func (h *PairingHandler) CreatePortalEnrollment(ctx context.Context, req *v1.CreatePortalEnrollmentRequest) (*v1.CreatePortalEnrollmentResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if err = h.requireConfigured(); err != nil {
		return nil, err
	}
	scope, err := fromProtoOwnerScope(req.GetOwnerScope(), true, "owner_scope")
	if err != nil {
		return nil, err
	}
	issued, err := h.svc.CreatePortalEnrollment(ctx, ac.TenantID, req.GetDisplayName(), req.GetWorkdir(), scope)
	if err != nil {
		return nil, err
	}
	return &v1.CreatePortalEnrollmentResponse{
		EnrollmentId: domain.EnrollmentIDFromUUID(issued.ID).String(), Token: issued.Token,
		CommandPosix: issued.Command, CommandPowershell: issued.PowerShellCommand,
		InstallTarget: &v1.PortalInstallTarget{
			BaseUrl: issued.Target.BaseURL, Version: issued.Target.Version,
			PosixScriptSha: issued.Target.POSIXScriptSHA, WindowsScriptSha: issued.Target.WindowsScriptSHA,
		},
		ExchangeExpiresAt: timestamppb.New(issued.ExpiresAt), ProtocolVersion: "portal_v1", ScopeVersion: "native_session_v1",
	}, nil
}

func (h *PairingHandler) portalKey(ctx context.Context, raw string) (uuid.UUID, uuid.UUID, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return uuid.Nil(), uuid.Nil(), err
	}
	if err = h.requireConfigured(); err != nil {
		return uuid.Nil(), uuid.Nil(), err
	}
	id, err := domain.ParseEnrollmentID(raw)
	if err != nil || id.IsZero() {
		return uuid.Nil(), uuid.Nil(), invalidID("enrollment_id")
	}
	return ac.TenantID, id.UUID(), nil
}

func (h *PairingHandler) GetPortalEnrollment(ctx context.Context, req *v1.GetPortalEnrollmentRequest) (*v1.GetPortalEnrollmentResponse, error) {
	tenant, id, err := h.portalKey(ctx, req.GetEnrollmentId())
	if err != nil {
		return nil, err
	}
	view, err := h.svc.GetPortalEnrollment(ctx, tenant, id)
	if err != nil {
		return nil, err
	}
	return &v1.GetPortalEnrollmentResponse{Projection: portalProjection(view)}, nil
}

func (h *PairingHandler) DecidePortalEnrollment(ctx context.Context, req *v1.DecidePortalEnrollmentRequest) (*v1.DecidePortalEnrollmentResponse, error) {
	tenant, id, err := h.portalKey(ctx, req.GetEnrollmentId())
	if err != nil {
		return nil, err
	}
	attempt, err := parseEnrollmentAttempt(req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	reserved, err := public.ParseWorkspaceID(req.GetReservedWorkspaceId())
	if err != nil || reserved.IsZero() {
		return nil, invalidID("reserved_workspace_id")
	}
	scope, err := fromProtoOwnerScope(req.GetOwnerScope(), false, "owner_scope")
	if err != nil {
		return nil, err
	}
	approve := req.GetDecision() == v1.PortalEnrollmentDecision_PORTAL_ENROLLMENT_DECISION_APPROVE
	if !approve && req.GetDecision() != v1.PortalEnrollmentDecision_PORTAL_ENROLLMENT_DECISION_DENY {
		return nil, invalidID("decision")
	}
	view, err := h.svc.DecidePortalEnrollment(ctx, tenant, id, pairing.PortalDecision{
		AttemptID: attempt, ReservedWorkspaceID: reserved.UUID(), OwnerScope: scope, Revision: req.GetRevision(), Approve: approve,
	})
	if err != nil {
		return nil, err
	}
	return &v1.DecidePortalEnrollmentResponse{Projection: portalProjection(view)}, nil
}

func (h *PairingHandler) CancelPortalEnrollment(ctx context.Context, req *v1.CancelPortalEnrollmentRequest) (*v1.CancelPortalEnrollmentResponse, error) {
	tenant, id, err := h.portalKey(ctx, req.GetEnrollmentId())
	if err != nil {
		return nil, err
	}
	view, err := h.svc.CancelPortalEnrollment(ctx, tenant, id)
	if err != nil {
		return nil, err
	}
	return &v1.CancelPortalEnrollmentResponse{Projection: portalProjection(view)}, nil
}

func (h *PairingHandler) portalAttempt(ctx context.Context, raw string) (uuid.UUID, error) {
	setNoStoreHeader(ctx)
	if err := requireAnonymousPairing(ctx); err != nil {
		return uuid.Nil(), err
	}
	if err := h.requireConfigured(); err != nil {
		return uuid.Nil(), err
	}
	return parseEnrollmentAttempt(raw)
}

func (h *PairingHandler) RedeemPortalEnrollment(ctx context.Context, req *v1.RedeemPortalEnrollmentRequest) (*v1.RedeemPortalEnrollmentResponse, error) {
	attempt, err := h.portalAttempt(ctx, req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	scope, err := fromProtoOwnerScope(req.GetOwnerScope(), false, "owner_scope")
	if err != nil {
		return nil, err
	}
	var mode string
	switch req.GetSessionMode() {
	case v1.PortalSessionMode_PORTAL_SESSION_MODE_NEW_SESSION:
		mode = pairing.PortalNewSession
	case v1.PortalSessionMode_PORTAL_SESSION_MODE_REUSE_SESSION:
		mode = pairing.PortalReuseSession
	default:
		return nil, invalidID("session_mode")
	}
	p, err := h.svc.RedeemPortalEnrollment(ctx, pairing.PortalExchange{
		Token: req.GetToken(), AttemptID: attempt, OwnerScope: scope, CodeChallenge: req.GetCodeChallenge(),
		PollProofSHA256: req.GetPollProofSha256(), SessionMode: mode, Hostname: req.GetHostname(),
		DeviceName: req.GetDeviceName(), WorkspaceName: req.GetWorkspaceName(), Workdir: req.GetWorkdir(),
		Platform: req.GetPlatform(), Arch: req.GetArch(), ClientVersion: req.GetClientVersion(),
		ReuseSessionID: req.GetExpectedReuseSessionId(), OldWorkspaceID: req.GetExpectedOldWorkspaceId(),
		OldCredentialID: req.GetExpectedOldCredentialId(), OldAccessRevision: req.ExpectedOldAccessRevision,
		ContextGeneration: req.ExpectedContextGeneration,
	})
	if err != nil {
		return nil, err
	}
	return &v1.RedeemPortalEnrollmentResponse{
		EnrollmentId: domain.EnrollmentIDFromUUID(p.EnrollmentID).String(), TenantId: iampub.FormatTenantID(p.TenantID),
		ReservedWorkspaceId: public.WorkspaceIDFromUUID(p.ReservedWorkspaceID).String(), OwnerScope: toProtoOwnerScope(domain.OwnerScope(p.OwnerScope)),
		SessionMode: portalMode(p.SessionMode), VerificationFingerprint: p.VerificationFingerprint,
		ApprovalExpiresAt: timestamppb.New(p.ApprovalExpiresAt), PollIntervalSeconds: portalPollSeconds,
	}, nil
}

func (h *PairingHandler) GetPortalEnrollmentProgress(ctx context.Context, req *v1.GetPortalEnrollmentProgressRequest) (*v1.GetPortalEnrollmentProgressResponse, error) {
	attempt, err := h.portalAttempt(ctx, req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	p, err := h.svc.GetPortalEnrollmentProgress(ctx, attempt, req.GetPollProof())
	if err != nil {
		return nil, err
	}
	return &v1.GetPortalEnrollmentProgressResponse{
		State: portalState(p.State), EnrollmentId: domain.EnrollmentIDFromUUID(p.EnrollmentID).String(),
		TenantId: iampub.FormatTenantID(p.TenantID), ReservedWorkspaceId: public.WorkspaceIDFromUUID(p.ReservedWorkspaceID).String(),
		OwnerScope: toProtoOwnerScope(domain.OwnerScope(p.OwnerScope)), SessionMode: portalMode(p.SessionMode),
		VerificationFingerprint: p.VerificationFingerprint, ApprovalExpiresAt: timestamppb.New(p.ApprovalExpiresAt),
		ClaimExpiresAt: portalTime(p.ClaimExpiresAt), PollIntervalSeconds: portalPollSeconds,
	}, nil
}

func (h *PairingHandler) CancelPortalEnrollmentByProof(ctx context.Context, req *v1.CancelPortalEnrollmentByProofRequest) (*v1.CancelPortalEnrollmentByProofResponse, error) {
	attempt, err := h.portalAttempt(ctx, req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	state, err := h.svc.CancelPortalEnrollmentByProof(ctx, attempt, req.GetPollProof())
	if err != nil {
		return nil, err
	}
	return &v1.CancelPortalEnrollmentByProofResponse{State: portalState(state)}, nil
}

func portalState(state string) v1.PortalEnrollmentState {
	return v1.PortalEnrollmentState(v1.PortalEnrollmentState_value["PORTAL_ENROLLMENT_STATE_"+state])
}

func portalMode(mode string) v1.PortalSessionMode {
	switch mode {
	case pairing.PortalNewSession:
		return v1.PortalSessionMode_PORTAL_SESSION_MODE_NEW_SESSION
	case pairing.PortalReuseSession:
		return v1.PortalSessionMode_PORTAL_SESSION_MODE_REUSE_SESSION
	default:
		return v1.PortalSessionMode_PORTAL_SESSION_MODE_UNSPECIFIED
	}
}

func portalTime(at *time.Time) *timestamppb.Timestamp {
	if at == nil {
		return nil
	}
	return timestamppb.New(*at)
}

func portalString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func portalWorkspace(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return public.WorkspaceIDFromUUID(*id).String()
}

func portalProjection(p pairing.PortalView) *v1.PortalEnrollmentProjection {
	out := &v1.PortalEnrollmentProjection{
		EnrollmentId: domain.EnrollmentIDFromUUID(p.EnrollmentID).String(), State: portalState(p.State), Revision: p.Revision,
		ReservedWorkspaceId: portalWorkspace(p.ReservedWorkspaceID), WorkspaceId: portalWorkspace(p.WorkspaceID),
		OwnerScope: toProtoOwnerScope(domain.OwnerScope(p.OwnerScope)), SessionMode: portalMode(portalString(p.SessionMode)),
		VerificationFingerprint: portalString(p.VerificationFingerprint), WorkspaceDisplayName: p.WorkspaceDisplayName,
		InitiatorDisplay: p.InitiatorDisplay, TenantId: iampub.FormatTenantID(p.TenantID), TenantName: p.TenantName,
		ExpectedOldWorkspaceId: portalWorkspace(p.ExpectedOldWorkspaceID), ExchangeExpiresAt: timestamppb.New(p.ExchangeExpiresAt),
		ApprovalExpiresAt: portalTime(p.ApprovalExpiresAt), ClaimExpiresAt: portalTime(p.ClaimExpiresAt), ConfirmExpiresAt: portalTime(p.ConfirmExpiresAt),
		Platform: portalString(p.Platform), Arch: portalString(p.Arch), ClientVersion: portalString(p.ClientVersion),
	}
	if p.AttemptID != nil {
		out.AttemptId = p.AttemptID.String()
	}
	switch p.State {
	case "AWAITING_APPROVAL", "APPROVED", "CLAIMED_BOUND":
		out.Hostname, out.DeviceName, out.Workdir = p.Hostname, p.DeviceName, p.Workdir
	}
	return out
}
