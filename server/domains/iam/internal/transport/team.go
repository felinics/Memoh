package transport

import (
	"context"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

var _ iamv1connect.TeamServiceHandler = (*TeamHandler)(nil)

// TeamHandler serves customer-plane TeamService RPCs.
type TeamHandler struct {
	svc TeamService
}

// GetCurrentTeam returns the authenticated principal's active team, role, and resolved permissions.
func (h *TeamHandler) GetCurrentTeam(
	ctx context.Context,
	_ *iamv1.GetCurrentTeamRequest,
) (*iamv1.GetCurrentTeamResponse, error) {
	ac, err := authctx.RequireTeam(ctx)
	if err != nil {
		return nil, err
	}
	team, role, err := h.svc.GetCurrentTeam(ctx, public.TeamIDFromUUID(ac.TeamID))
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.GetCurrentTeamResponse{
		Team:        toProtoTeam(team),
		MyRole:      string(role),
		Permissions: permissionStrings(ac.Permissions),
	}), nil
}

// ListMyTeams returns filtered, keyset-paginated memberships from the account-level self-read scope.
func (h *TeamHandler) ListMyTeams(ctx context.Context, req *iamv1.ListMyTeamsRequest) (*iamv1.ListMyTeamsResponse, error) {
	statuses := make([]public.TeamStatus, 0, len(req.GetStatuses()))
	for _, s := range req.GetStatuses() {
		statuses = append(statuses, public.TeamStatus(strings.ToUpper(strings.TrimSpace(s))))
	}
	out, err := h.svc.ListMyTeams(ctx, public.ListMyTeamsInput{
		ActorID:   userActor(ctx),
		Statuses:  statuses,
		PageSize:  req.GetPageSize(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListMyTeamsResponse{
		Items:         mapItems(out.Items, toProtoMembership),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// CreateTeam creates a team owned by the authenticated customer.
func (h *TeamHandler) CreateTeam(ctx context.Context, req *iamv1.CreateTeamRequest) (*iamv1.CreateTeamResponse, error) {
	out, err := h.svc.CreateTeam(ctx, public.CreateTeamInput{
		OwnerID:     userActor(ctx),
		Slug:        req.GetSlug(),
		DisplayName: req.GetDisplayName(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.CreateTeamResponse{Membership: toProtoMembership(out)}, nil
}

// UpdateTeam updates mutable profile fields (display_name and/or slug) on the selected team.
func (h *TeamHandler) UpdateTeam(ctx context.Context, req *iamv1.UpdateTeamRequest) (*iamv1.UpdateTeamResponse, error) {
	actor, err := userTeamActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.UpdateTeam(ctx, public.UpdateTeamInput{
		TeamActor:   actor,
		DisplayName: req.DisplayName,
		Slug:        req.Slug,
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.UpdateTeamResponse{Team: toProtoTeam(out)}, nil
}

// ScheduleTeamDeletion begins the selected team's restoration window.
func (h *TeamHandler) ScheduleTeamDeletion(ctx context.Context, _ *iamv1.ScheduleTeamDeletionRequest) (*iamv1.ScheduleTeamDeletionResponse, error) {
	actor, err := browserTeamActor(ctx)
	if err != nil {
		return nil, err
	}
	team, err := h.svc.ScheduleTeamDeletion(ctx, actor)
	if err != nil {
		return nil, err
	}
	return &iamv1.ScheduleTeamDeletionResponse{Team: toProtoTeam(team)}, nil
}

// RestoreTeam reactivates the selected team during the grace period.
func (h *TeamHandler) RestoreTeam(ctx context.Context, _ *iamv1.RestoreTeamRequest) (*iamv1.RestoreTeamResponse, error) {
	actor, err := browserTeamActor(ctx)
	if err != nil {
		return nil, err
	}
	team, err := h.svc.RestoreTeam(ctx, actor)
	if err != nil {
		return nil, err
	}
	return &iamv1.RestoreTeamResponse{Team: toProtoTeam(team)}, nil
}

// LeaveTeam leaves the selected team as the authenticated user.
func (h *TeamHandler) LeaveTeam(ctx context.Context, _ *iamv1.LeaveTeamRequest) (*iamv1.LeaveTeamResponse, error) {
	actor, err := userTeamActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.svc.LeaveTeam(ctx, actor); err != nil {
		return nil, err
	}
	return &iamv1.LeaveTeamResponse{}, nil
}

// TransferTeamOwnership transfers ownership of the selected team to another member.
func (h *TeamHandler) TransferTeamOwnership(ctx context.Context, req *iamv1.TransferTeamOwnershipRequest) (*iamv1.TransferTeamOwnershipResponse, error) {
	member, err := browserTeamMemberInput(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.TransferOwnership(ctx, member)
	if err != nil {
		return nil, err
	}
	return &iamv1.TransferTeamOwnershipResponse{Member: toProtoTeamMember(out)}, nil
}

// ListTeamMembers returns filtered, keyset-paginated memberships in the selected team.
func (h *TeamHandler) ListTeamMembers(ctx context.Context, req *iamv1.ListTeamMembersRequest) (*iamv1.ListTeamMembersResponse, error) {
	actor, err := teamActor(ctx)
	if err != nil {
		return nil, err
	}
	roles := make([]public.Role, 0, len(req.GetRoles()))
	for _, r := range req.GetRoles() {
		roles = append(roles, parseRole(r))
	}
	out, err := h.svc.ListTeamMembers(ctx, public.ListTeamMembersInput{
		TeamActor: actor,
		Roles:     roles,
		Query:     req.GetQuery(),
		PageSize:  req.GetPageSize(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListTeamMembersResponse{
		Items:         mapItems(out.Items, toProtoTeamMember),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// UpdateTeamMemberRole changes the role of a member in the selected team.
func (h *TeamHandler) UpdateTeamMemberRole(ctx context.Context, req *iamv1.UpdateTeamMemberRoleRequest) (*iamv1.UpdateTeamMemberRoleResponse, error) {
	member, err := teamMemberInput(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.UpdateMemberRole(ctx, public.UpdateMemberRoleInput{
		TeamMemberInput: member,
		Role:            parseRole(req.GetRole()),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.UpdateTeamMemberRoleResponse{Member: toProtoTeamMember(out)}, nil
}

// RemoveTeamMember removes a member from the selected team.
func (h *TeamHandler) RemoveTeamMember(ctx context.Context, req *iamv1.RemoveTeamMemberRequest) (*iamv1.RemoveTeamMemberResponse, error) {
	member, err := teamMemberInput(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	if err := h.svc.RemoveMember(ctx, member); err != nil {
		return nil, err
	}
	return &iamv1.RemoveTeamMemberResponse{}, nil
}

// CreateTeamInvitation creates an invitation and delivers it by email or returns a one-time manual invite path.
func (h *TeamHandler) CreateTeamInvitation(ctx context.Context, req *iamv1.CreateTeamInvitationRequest) (*iamv1.CreateTeamInvitationResponse, error) {
	actor, err := userTeamActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.CreateInvitation(ctx, public.CreateTeamInvitationInput{
		TeamActor: actor,
		Email:     req.GetEmail(),
		Role:      parseRole(req.GetRole()),
		Locale:    req.GetLocale(),
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.CreateTeamInvitationResponse{
		Invitation:       toProtoInvitation(out.Invitation),
		DeliveryMode:     toProtoInvitationDeliveryMode(out.DeliveryMode),
		ManualInvitePath: out.ManualInvitePath,
	}), nil
}

// ListTeamInvitations lists filtered, keyset-paginated invitation metadata in the selected team.
func (h *TeamHandler) ListTeamInvitations(ctx context.Context, req *iamv1.ListTeamInvitationsRequest) (*iamv1.ListTeamInvitationsResponse, error) {
	actor, err := teamActor(ctx)
	if err != nil {
		return nil, err
	}
	statuses := make([]public.TeamInvitationStatus, 0, len(req.GetStatuses()))
	for _, s := range req.GetStatuses() {
		statuses = append(statuses, public.TeamInvitationStatus(strings.ToUpper(strings.TrimSpace(s))))
	}
	out, err := h.svc.ListInvitations(ctx, public.ListTeamInvitationsInput{
		TeamActor: actor,
		Statuses:  statuses,
		Query:     req.GetQuery(),
		PageSize:  req.GetPageSize(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListTeamInvitationsResponse{
		Items:         mapItems(out.Items, toProtoInvitation),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// ResendTeamInvitation rotates the token, extends expiry, and re-dispatches by email or returns a new manual invite path.
func (h *TeamHandler) ResendTeamInvitation(ctx context.Context, req *iamv1.ResendTeamInvitationRequest) (*iamv1.ResendTeamInvitationResponse, error) {
	actor, err := userTeamActor(ctx)
	if err != nil {
		return nil, err
	}
	invitationUUID, err := public.ParseTeamInvitationUUID(req.GetInvitationId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ResendInvitation(ctx, public.ResendTeamInvitationInput{
		TeamActor:    actor,
		InvitationID: public.TeamInvitationIDFromUUID(invitationUUID),
		Locale:       req.GetLocale(),
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ResendTeamInvitationResponse{
		Invitation:       toProtoInvitation(out.Invitation),
		DeliveryMode:     toProtoInvitationDeliveryMode(out.DeliveryMode),
		ManualInvitePath: out.ManualInvitePath,
	}), nil
}

// RevokeTeamInvitation revokes an invitation in the selected team.
func (h *TeamHandler) RevokeTeamInvitation(ctx context.Context, req *iamv1.RevokeTeamInvitationRequest) (*iamv1.RevokeTeamInvitationResponse, error) {
	actor, err := userTeamActor(ctx)
	if err != nil {
		return nil, err
	}
	invitationUUID, err := public.ParseTeamInvitationUUID(req.GetInvitationId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.RevokeInvitation(ctx, public.RevokeTeamInvitationInput{
		TeamActor:    actor,
		InvitationID: public.TeamInvitationIDFromUUID(invitationUUID),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.RevokeTeamInvitationResponse{Invitation: toProtoInvitation(out)}, nil
}

// InspectTeamInvitation returns public, PII-masked metadata for a raw invitation token.
func (h *TeamHandler) InspectTeamInvitation(ctx context.Context, req *iamv1.InspectTeamInvitationRequest) (*iamv1.InspectTeamInvitationResponse, error) {
	out, err := h.svc.InspectTeamInvitation(ctx, public.InspectTeamInvitationInput{
		Token:    req.GetToken(),
		ClientIP: httpkit.RequestMetaFromContext(ctx).ClientIP,
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.InspectTeamInvitationResponse{
		TeamName:    out.TeamName,
		TeamSlug:    out.TeamSlug,
		Role:        string(out.Role),
		MaskedEmail: out.MaskedEmail,
		Status:      string(out.Status),
		ExpiresAt:   timestamppb.New(out.ExpiresAt),
	}), nil
}

// AcceptTeamInvitation accepts an invitation bound to the current verified email.
func (h *TeamHandler) AcceptTeamInvitation(ctx context.Context, req *iamv1.AcceptTeamInvitationRequest) (*iamv1.AcceptTeamInvitationResponse, error) {
	out, err := h.svc.AcceptTeamInvitation(ctx, public.RespondTeamInvitationInput{
		UserID: userActor(ctx),
		Token:  req.GetToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.AcceptTeamInvitationResponse{Membership: toProtoMembership(out)}, nil
}

// DeclineTeamInvitation declines an invitation bound to the current verified email without joining the team.
func (h *TeamHandler) DeclineTeamInvitation(ctx context.Context, req *iamv1.DeclineTeamInvitationRequest) (*iamv1.DeclineTeamInvitationResponse, error) {
	userID, err := customerUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.svc.DeclineTeamInvitation(ctx, public.RespondTeamInvitationInput{
		UserID: userID,
		Token:  req.GetToken(),
	}); err != nil {
		return nil, err
	}
	return &iamv1.DeclineTeamInvitationResponse{}, nil
}

func toProtoInvitationDeliveryMode(mode public.InvitationDeliveryMode) iamv1.InvitationDeliveryMode {
	switch mode {
	case public.InvitationDeliveryModeEmail:
		return iamv1.InvitationDeliveryMode_INVITATION_DELIVERY_MODE_EMAIL
	case public.InvitationDeliveryModeManualLink:
		return iamv1.InvitationDeliveryMode_INVITATION_DELIVERY_MODE_MANUAL_LINK
	default:
		return iamv1.InvitationDeliveryMode_INVITATION_DELIVERY_MODE_UNSPECIFIED
	}
}
