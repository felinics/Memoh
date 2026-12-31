package transport

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/weburl"
	"github.com/felinics/memoh/v2/server/portalurl"
)

const (
	nativeVerifyModeParam = "mode"
	nativeVerifyModeValue = "native"
)

var _ iamv1connect.NativeSessionServiceHandler = (*NativeSessionHandler)(nil)

// NativeSessionHandler serves customer-plane memoh.iam.v1.NativeSessionService procedures.
type NativeSessionHandler struct {
	svc     NativeSessionService
	options Options
}

// StartNativeLogin begins an anonymous RFC 8628 + PKCE native daemon login ceremony.
func (h *NativeSessionHandler) StartNativeLogin(
	ctx context.Context,
	req *iamv1.StartNativeLoginRequest,
) (*iamv1.StartNativeLoginResponse, error) {
	client := loginClient(ctx)
	out, err := h.svc.StartNativeLogin(ctx, public.StartNativeLoginInput{
		ClientName:        req.GetClientName(),
		VerifierChallenge: req.GetVerifierChallenge(),
		ClientIP:          client.ClientIP,
		UserAgent:         client.UserAgent,
	})
	if err != nil {
		return nil, err
	}
	devicePath := h.options.deviceVerifyPath()
	verifyPath := weburl.AppendQuery(devicePath, url.Values{
		nativeVerifyModeParam: {nativeVerifyModeValue},
	})
	completePath := weburl.AppendQuery(devicePath, url.Values{
		nativeVerifyModeParam:   {nativeVerifyModeValue},
		portalurl.ParamUserCode: {out.UserCode},
	})
	return noStore(ctx, &iamv1.StartNativeLoginResponse{
		DeviceCode:              out.DeviceCode,
		UserCode:                out.UserCode,
		VerificationUri:         h.options.FrontendBaseURL + verifyPath,
		VerificationUriComplete: h.options.FrontendBaseURL + completePath,
		IntervalSeconds:         out.IntervalSeconds,
		ExpiresInSeconds:        out.ExpiresInSeconds,
	}), nil
}

// InspectNativeLogin returns pending native login metadata and eligible teams to an authenticated browser customer.
func (h *NativeSessionHandler) InspectNativeLogin(
	ctx context.Context,
	req *iamv1.InspectNativeLoginRequest,
) (*iamv1.InspectNativeLoginResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.InspectNativeLogin(ctx, actor, req.GetUserCode(), loginClient(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	resp := &iamv1.InspectNativeLoginResponse{
		ClientName:       out.ClientName,
		ExpiresAt:        timestamppb.New(out.ExpiresAt),
		AvailableTeams:   mapItems(out.AvailableTeams, h.options.toProtoMembership),
		ClientIpMasked:   out.ClientIPMasked,
		UserAgentSummary: out.UserAgentSummary,
	}
	if out.CurrentTeam != nil {
		resp.CurrentTeam = h.options.toProtoMembership(*out.CurrentTeam)
	}
	return noStore(ctx, resp), nil
}

// ApproveNativeLogin records authenticated browser approval for a pending native login ceremony.
func (h *NativeSessionHandler) ApproveNativeLogin(
	ctx context.Context,
	req *iamv1.ApproveNativeLoginRequest,
) (*iamv1.ApproveNativeLoginResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	tenantID, hasTenant, err := optionalNativeTenant(req.GetTenantId())
	if err != nil {
		return nil, err
	}
	var tenant *public.TenantID
	if hasTenant {
		tenant = &tenantID
	}
	if err := h.svc.ApproveNativeLogin(ctx, actor, req.GetUserCode(), tenant, loginClient(ctx).ClientIP); err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ApproveNativeLoginResponse{}), nil
}

// DenyNativeLogin records authenticated browser denial for a pending native login ceremony.
func (h *NativeSessionHandler) DenyNativeLogin(
	ctx context.Context,
	req *iamv1.DenyNativeLoginRequest,
) (*iamv1.DenyNativeLoginResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.svc.DenyNativeLogin(ctx, actor, req.GetUserCode(), loginClient(ctx).ClientIP); err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.DenyNativeLoginResponse{}), nil
}

// PollNativeLogin polls a pending native login ceremony and redeems an approved request once with its PKCE verifier.
func (h *NativeSessionHandler) PollNativeLogin(
	ctx context.Context,
	req *iamv1.PollNativeLoginRequest,
) (*iamv1.PollNativeLoginResponse, error) {
	out, err := h.svc.PollNativeLogin(ctx, req.GetDeviceCode(), req.GetVerifier(), loginClient(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	resp := &iamv1.PollNativeLoginResponse{
		Status: toProtoNativeLoginPollStatus(out.Status),
	}
	if out.Status == public.NativeLoginPollApproved {
		resp.GrantToken = out.GrantToken
		resp.SessionId = out.SessionID.String()
		resp.UserId = out.UserID.String()
		if !out.TenantID.IsZero() {
			resp.TenantId = out.TenantID.String()
		}
		resp.ContextGeneration = out.ContextGeneration
		resp.ExpiresAt = timestamppb.New(out.ExpiresAt)
	}
	return noStore(ctx, resp), nil
}

// IssueNativeTicket mints a short-lived API, CONNECTOR, or LINK bearer ticket using the native root grant.
func (h *NativeSessionHandler) IssueNativeTicket(
	ctx context.Context,
	req *iamv1.IssueNativeTicketRequest,
) (*iamv1.IssueNativeTicketResponse, error) {
	userID, sessionID, err := nativeRootActor(ctx)
	if err != nil {
		return nil, err
	}
	audience, err := fromProtoNativeTicketAudience(req.GetAudience())
	if err != nil {
		return nil, err
	}
	parsedTenant, hasTenant, err := optionalNativeTenant(req.GetTenantId())
	if err != nil {
		return nil, err
	}
	var tenantID *public.TenantID
	if hasTenant {
		tenantID = &parsedTenant
	}
	var wsCredID *uuid.UUID
	if rawCred := strings.TrimSpace(req.GetWorkspaceCredentialId()); rawCred != "" {
		parsedCred, credErr := domain.ParseWorkspaceCredentialUUID(rawCred)
		if credErr != nil {
			return nil, credErr
		}
		wsCredID = &parsedCred
	}
	out, err := h.svc.IssueNativeTicket(ctx, public.IssueNativeTicketInput{
		UserID:                    userID,
		SessionID:                 sessionID,
		Audience:                  audience,
		ExpectedContextGeneration: req.GetExpectedContextGeneration(),
		TenantID:                  tenantID,
		WorkspaceCredentialID:     wsCredID,
	})
	if err != nil {
		return nil, err
	}
	resp := &iamv1.IssueNativeTicketResponse{
		AccessToken:       out.AccessToken,
		TicketId:          out.TicketID.String(),
		ContextGeneration: out.ContextGeneration,
		ExpiresAt:         timestamppb.New(out.ExpiresAt),
	}
	if !out.TenantID.IsZero() {
		resp.TenantId = out.TenantID.String()
	}
	return noStore(ctx, resp), nil
}

// SwitchNativeTeam switches the native session's active team and increments context_generation.
func (h *NativeSessionHandler) SwitchNativeTeam(
	ctx context.Context,
	req *iamv1.SwitchNativeTeamRequest,
) (*iamv1.SwitchNativeTeamResponse, error) {
	userID, sessionID, err := nativeRootActor(ctx)
	if err != nil {
		return nil, err
	}
	targetTenantUUID, err := public.ParseTenantUUID(req.GetTargetTenantId())
	if err != nil {
		return nil, wrapFieldErrorFrom(err, "target_tenant_id", "valid target_tenant_id is required")
	}
	out, err := h.svc.SwitchNativeTeam(ctx, public.SwitchNativeTeamInput{
		UserID:                    userID,
		SessionID:                 sessionID,
		TargetTenantID:            public.TenantIDFromUUID(targetTenantUUID),
		ExpectedContextGeneration: req.GetExpectedContextGeneration(),
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.SwitchNativeTeamResponse{
		TenantId:          out.TenantID.String(),
		ContextGeneration: out.ContextGeneration,
	}), nil
}

// RevokeNativeSession revokes the caller's single native session and cascades bound workspace links.
func (h *NativeSessionHandler) RevokeNativeSession(
	ctx context.Context,
	req *iamv1.RevokeNativeSessionRequest,
) (*iamv1.RevokeNativeSessionResponse, error) {
	userID, callerSessionID, err := nativeRootActor(ctx)
	if err != nil {
		return nil, err
	}
	requestedUUID, err := public.ParseSessionUUID(req.GetSessionId())
	if err != nil {
		return nil, err
	}
	revoked, err := h.svc.RevokeNativeSession(ctx, userID, callerSessionID, public.SessionIDFromUUID(requestedUUID))
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.RevokeNativeSessionResponse{Revoked: revoked}), nil
}

func nativeRootActor(ctx context.Context) (public.UserID, public.SessionID, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok || ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine ||
		!slices.Contains(ac.Permissions, public.PermNativeSessionManage) || ac.ActorID == uuid.Nil() {
		return public.UserID{}, public.SessionID{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "native root grant required")
	}
	sessionID, err := public.ParseSessionID(ac.SessionID)
	if err != nil || sessionID.IsZero() {
		return public.UserID{}, public.SessionID{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid native root grant")
	}
	return public.UserIDFromUUID(ac.ActorID), sessionID, nil
}

func optionalNativeTenant(raw string) (public.TenantID, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return public.TenantID{}, false, nil
	}
	id, err := public.ParseTenantUUID(trimmed)
	if err != nil {
		return public.TenantID{}, false, err
	}
	return public.TenantIDFromUUID(id), true, nil
}

func fromProtoNativeTicketAudience(a iamv1.NativeTicketAudience) (public.NativeTicketAudience, error) {
	switch a {
	case iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API:
		return public.NativeTicketAudienceAPI, nil
	case iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_CONNECTOR:
		return public.NativeTicketAudienceConnector, nil
	case iamv1.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_LINK:
		return public.NativeTicketAudienceLink, nil
	default:
		return "", domain.FieldError("audience", apperr.ViolationInvalidEnum, "valid audience (API, CONNECTOR, or LINK) is required")
	}
}

func toProtoNativeLoginPollStatus(status public.NativeLoginPollStatus) iamv1.NativeLoginPollStatus {
	switch status {
	case public.NativeLoginPollPending:
		return iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_PENDING
	case public.NativeLoginPollSlowDown:
		return iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_SLOW_DOWN
	case public.NativeLoginPollDenied:
		return iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_DENIED
	case public.NativeLoginPollExpired:
		return iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_EXPIRED
	case public.NativeLoginPollApproved:
		return iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_APPROVED
	default:
		return iamv1.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_UNSPECIFIED
	}
}
