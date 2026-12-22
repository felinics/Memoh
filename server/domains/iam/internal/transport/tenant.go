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

var _ iamv1connect.TenantServiceHandler = (*TenantHandler)(nil)

// TenantHandler serves customer-plane TenantService RPCs.
type TenantHandler struct {
	svc     TenantService
	options Options
}

// GetCurrentTenant returns the authenticated principal's active tenant, role, and resolved permissions.
func (h *TenantHandler) GetCurrentTenant(
	ctx context.Context,
	_ *iamv1.GetCurrentTenantRequest,
) (*iamv1.GetCurrentTenantResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	tenant, role, err := h.svc.GetCurrentTenant(ctx, public.TenantIDFromUUID(ac.TenantID))
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.GetCurrentTenantResponse{
		Tenant:      h.options.toProtoTenant(tenant),
		MyRole:      string(role),
		Permissions: permissionStrings(ac.Permissions),
	}), nil
}

// ListMyTenants returns filtered, keyset-paginated memberships from the account-level self-read scope.
func (h *TenantHandler) ListMyTenants(ctx context.Context, req *iamv1.ListMyTenantsRequest) (*iamv1.ListMyTenantsResponse, error) {
	statuses := make([]public.TenantStatus, 0, len(req.GetStatuses()))
	for _, s := range req.GetStatuses() {
		statuses = append(statuses, public.TenantStatus(strings.ToUpper(strings.TrimSpace(s))))
	}
	out, err := h.svc.ListMyTenants(ctx, public.ListMyTenantsInput{
		ActorID:   userActor(ctx),
		Statuses:  statuses,
		PageSize:  req.GetPageSize(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListMyTenantsResponse{
		Items:         mapItems(out.Items, h.options.toProtoMembership),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// CreateTenant creates a tenant owned by the authenticated customer.
func (h *TenantHandler) CreateTenant(ctx context.Context, req *iamv1.CreateTenantRequest) (*iamv1.CreateTenantResponse, error) {
	out, err := h.svc.CreateTenant(ctx, public.CreateTenantInput{
		OwnerID:     userActor(ctx),
		Slug:        req.GetSlug(),
		DisplayName: req.GetDisplayName(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.CreateTenantResponse{Membership: h.options.toProtoMembership(out)}, nil
}

// UpdateTenant updates mutable profile fields (display_name and/or slug) on the selected tenant.
func (h *TenantHandler) UpdateTenant(ctx context.Context, req *iamv1.UpdateTenantRequest) (*iamv1.UpdateTenantResponse, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.UpdateTenant(ctx, public.UpdateTenantInput{
		TenantActor: actor,
		DisplayName: req.DisplayName,
		Slug:        req.Slug,
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.UpdateTenantResponse{Tenant: h.options.toProtoTenant(out)}, nil
}

// UploadTenantAvatar uploads and sanitizes a new avatar image for the selected tenant.
func (h *TenantHandler) UploadTenantAvatar(ctx context.Context, req *iamv1.UploadTenantAvatarRequest) (*iamv1.UploadTenantAvatarResponse, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.UploadTenantAvatar(ctx, public.UploadTenantAvatarInput{
		TenantActor: actor,
		ImageData:   req.GetImageData(),
		ContentType: req.GetContentType(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.UploadTenantAvatarResponse{Tenant: h.options.toProtoTenant(out)}, nil
}

// DeleteTenantAvatar removes the selected tenant's current avatar.
func (h *TenantHandler) DeleteTenantAvatar(ctx context.Context, _ *iamv1.DeleteTenantAvatarRequest) (*iamv1.DeleteTenantAvatarResponse, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.DeleteTenantAvatar(ctx, actor)
	if err != nil {
		return nil, err
	}
	return &iamv1.DeleteTenantAvatarResponse{Tenant: h.options.toProtoTenant(out)}, nil
}

// ScheduleTenantDeletion begins the selected tenant's restoration window.
func (h *TenantHandler) ScheduleTenantDeletion(ctx context.Context, _ *iamv1.ScheduleTenantDeletionRequest) (*iamv1.ScheduleTenantDeletionResponse, error) {
	actor, err := browserTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := h.svc.ScheduleTenantDeletion(ctx, actor)
	if err != nil {
		return nil, err
	}
	return &iamv1.ScheduleTenantDeletionResponse{Tenant: h.options.toProtoTenant(tenant)}, nil
}

// RestoreTenant reactivates the selected tenant during the grace period.
func (h *TenantHandler) RestoreTenant(ctx context.Context, _ *iamv1.RestoreTenantRequest) (*iamv1.RestoreTenantResponse, error) {
	actor, err := browserTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := h.svc.RestoreTenant(ctx, actor)
	if err != nil {
		return nil, err
	}
	return &iamv1.RestoreTenantResponse{Tenant: h.options.toProtoTenant(tenant)}, nil
}

// LeaveTenant leaves the selected tenant as the authenticated user.
func (h *TenantHandler) LeaveTenant(ctx context.Context, _ *iamv1.LeaveTenantRequest) (*iamv1.LeaveTenantResponse, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.svc.LeaveTenant(ctx, actor); err != nil {
		return nil, err
	}
	return &iamv1.LeaveTenantResponse{}, nil
}

// TransferTenantOwnership transfers ownership of the selected tenant to another member.
func (h *TenantHandler) TransferTenantOwnership(ctx context.Context, req *iamv1.TransferTenantOwnershipRequest) (*iamv1.TransferTenantOwnershipResponse, error) {
	member, err := browserTenantMemberInput(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.TransferOwnership(ctx, member)
	if err != nil {
		return nil, err
	}
	return &iamv1.TransferTenantOwnershipResponse{Member: h.options.toProtoTenantMember(out)}, nil
}

// ListTenantMembers returns filtered, keyset-paginated memberships in the selected tenant.
func (h *TenantHandler) ListTenantMembers(ctx context.Context, req *iamv1.ListTenantMembersRequest) (*iamv1.ListTenantMembersResponse, error) {
	actor, err := tenantActor(ctx)
	if err != nil {
		return nil, err
	}
	roles := make([]public.Role, 0, len(req.GetRoles()))
	for _, r := range req.GetRoles() {
		roles = append(roles, parseRole(r))
	}
	out, err := h.svc.ListTenantMembers(ctx, public.ListTenantMembersInput{
		TenantActor: actor,
		Roles:       roles,
		Query:       req.GetQuery(),
		PageSize:    req.GetPageSize(),
		PageToken:   req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListTenantMembersResponse{
		Items:         mapItems(out.Items, h.options.toProtoTenantMember),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// UpdateTenantMemberRole changes the role of a member in the selected tenant.
func (h *TenantHandler) UpdateTenantMemberRole(ctx context.Context, req *iamv1.UpdateTenantMemberRoleRequest) (*iamv1.UpdateTenantMemberRoleResponse, error) {
	member, err := tenantMemberInput(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.UpdateMemberRole(ctx, public.UpdateMemberRoleInput{
		TenantMemberInput: member,
		Role:              parseRole(req.GetRole()),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.UpdateTenantMemberRoleResponse{Member: h.options.toProtoTenantMember(out)}, nil
}

// RemoveTenantMember removes a member from the selected tenant.
func (h *TenantHandler) RemoveTenantMember(ctx context.Context, req *iamv1.RemoveTenantMemberRequest) (*iamv1.RemoveTenantMemberResponse, error) {
	member, err := tenantMemberInput(ctx, req.GetUserId())
	if err != nil {
		return nil, err
	}
	if err := h.svc.RemoveMember(ctx, member); err != nil {
		return nil, err
	}
	return &iamv1.RemoveTenantMemberResponse{}, nil
}

// CreateTenantInvitation creates an invitation and delivers it by email or returns a one-time manual invite path.
func (h *TenantHandler) CreateTenantInvitation(ctx context.Context, req *iamv1.CreateTenantInvitationRequest) (*iamv1.CreateTenantInvitationResponse, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.CreateInvitation(ctx, public.CreateTenantInvitationInput{
		TenantActor: actor,
		Email:       req.GetEmail(),
		Role:        parseRole(req.GetRole()),
		Locale:      req.GetLocale(),
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.CreateTenantInvitationResponse{
		Invitation:       toProtoInvitation(out.Invitation),
		DeliveryMode:     toProtoInvitationDeliveryMode(out.DeliveryMode),
		ManualInvitePath: out.ManualInvitePath,
	}), nil
}

// ListTenantInvitations lists filtered, keyset-paginated invitation metadata in the selected tenant.
func (h *TenantHandler) ListTenantInvitations(ctx context.Context, req *iamv1.ListTenantInvitationsRequest) (*iamv1.ListTenantInvitationsResponse, error) {
	actor, err := tenantActor(ctx)
	if err != nil {
		return nil, err
	}
	statuses := make([]public.TenantInvitationStatus, 0, len(req.GetStatuses()))
	for _, s := range req.GetStatuses() {
		statuses = append(statuses, public.TenantInvitationStatus(strings.ToUpper(strings.TrimSpace(s))))
	}
	out, err := h.svc.ListInvitations(ctx, public.ListTenantInvitationsInput{
		TenantActor: actor,
		Statuses:    statuses,
		Query:       req.GetQuery(),
		PageSize:    req.GetPageSize(),
		PageToken:   req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListTenantInvitationsResponse{
		Items:         mapItems(out.Items, toProtoInvitation),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// ResendTenantInvitation rotates the token, extends expiry, and re-dispatches by email or returns a new manual invite path.
func (h *TenantHandler) ResendTenantInvitation(ctx context.Context, req *iamv1.ResendTenantInvitationRequest) (*iamv1.ResendTenantInvitationResponse, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	invitationUUID, err := public.ParseTenantInvitationUUID(req.GetInvitationId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ResendInvitation(ctx, public.ResendTenantInvitationInput{
		TenantActor:  actor,
		InvitationID: public.TenantInvitationIDFromUUID(invitationUUID),
		Locale:       req.GetLocale(),
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ResendTenantInvitationResponse{
		Invitation:       toProtoInvitation(out.Invitation),
		DeliveryMode:     toProtoInvitationDeliveryMode(out.DeliveryMode),
		ManualInvitePath: out.ManualInvitePath,
	}), nil
}

// RevokeTenantInvitation revokes an invitation in the selected tenant.
func (h *TenantHandler) RevokeTenantInvitation(ctx context.Context, req *iamv1.RevokeTenantInvitationRequest) (*iamv1.RevokeTenantInvitationResponse, error) {
	actor, err := userTenantActor(ctx)
	if err != nil {
		return nil, err
	}
	invitationUUID, err := public.ParseTenantInvitationUUID(req.GetInvitationId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.RevokeInvitation(ctx, public.RevokeTenantInvitationInput{
		TenantActor:  actor,
		InvitationID: public.TenantInvitationIDFromUUID(invitationUUID),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.RevokeTenantInvitationResponse{Invitation: toProtoInvitation(out)}, nil
}

// InspectTenantInvitation returns public, PII-masked metadata for a raw invitation token.
func (h *TenantHandler) InspectTenantInvitation(ctx context.Context, req *iamv1.InspectTenantInvitationRequest) (*iamv1.InspectTenantInvitationResponse, error) {
	out, err := h.svc.InspectTenantInvitation(ctx, public.InspectTenantInvitationInput{
		Token:    req.GetToken(),
		ClientIP: httpkit.RequestMetaFromContext(ctx).ClientIP,
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.InspectTenantInvitationResponse{
		TenantName:  out.TenantName,
		TenantSlug:  out.TenantSlug,
		Role:        string(out.Role),
		MaskedEmail: out.MaskedEmail,
		Status:      string(out.Status),
		ExpiresAt:   timestamppb.New(out.ExpiresAt),
	}), nil
}

// AcceptTenantInvitation accepts an invitation bound to the current verified email.
func (h *TenantHandler) AcceptTenantInvitation(ctx context.Context, req *iamv1.AcceptTenantInvitationRequest) (*iamv1.AcceptTenantInvitationResponse, error) {
	out, err := h.svc.AcceptTenantInvitation(ctx, public.RespondTenantInvitationInput{
		UserID: userActor(ctx),
		Token:  req.GetToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.AcceptTenantInvitationResponse{Membership: h.options.toProtoMembership(out)}, nil
}

// DeclineTenantInvitation declines an invitation bound to the current verified email without joining the tenant.
func (h *TenantHandler) DeclineTenantInvitation(ctx context.Context, req *iamv1.DeclineTenantInvitationRequest) (*iamv1.DeclineTenantInvitationResponse, error) {
	userID, err := customerUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.svc.DeclineTenantInvitation(ctx, public.RespondTenantInvitationInput{
		UserID: userID,
		Token:  req.GetToken(),
	}); err != nil {
		return nil, err
	}
	return &iamv1.DeclineTenantInvitationResponse{}, nil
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
