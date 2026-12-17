package transport

import (
	"context"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

var _ iamauthzv1connect.AuthzServiceHandler = (*AuthzHandler)(nil)

// AuthzHandler serves :19090 H2C memoh.iam.authz.v1.AuthzService RPCs.
type AuthzHandler struct {
	svc       AuthzService
	lifecycle public.LifecycleReader
}

// ResolveAccess verifies a bearer credential and optional team scope on the internal plane.
func (h *AuthzHandler) ResolveAccess(
	ctx context.Context,
	req *iamauthzv1.ResolveAccessRequest,
) (*iamauthzv1.ResolveAccessResponse, error) {
	if h.svc == nil {
		return nil, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "authz service is not configured")
	}
	var (
		teamID       public.TeamID
		teamSupplied bool
	)
	if rawTeamID := strings.TrimSpace(req.GetTeamId()); rawTeamID != "" {
		parsed, err := parseTeamIDParam(rawTeamID)
		if err != nil {
			return nil, err
		}
		teamID = parsed
		teamSupplied = true
	}
	res, err := h.svc.ResolveAccess(ctx, ports.ResolveAccessInput{
		BearerToken:         req.GetBearerToken(),
		CredentialKind:      req.GetCredentialKind(),
		TeamID:              teamID,
		TeamSupplied:        teamSupplied,
		RequiredPermissions: req.GetRequiredPermissions(),
	})
	if err != nil {
		return nil, err
	}
	return &iamauthzv1.ResolveAccessResponse{
		Valid:           res.Valid,
		Allowed:         res.Allowed,
		Plane:           string(res.Plane),
		CredentialKind:  string(res.CredentialKind),
		CredentialId:    res.CredentialID,
		ActorId:         res.ActorID,
		TeamId:          res.TeamID,
		UserStatus:      res.UserStatus,
		TeamStatus:      res.TeamStatus,
		Permissions:     res.Permissions,
		CacheTtlSeconds: res.CacheTTLSeconds,
	}, nil
}

// GetTeamLifecycleState reads authoritative team lifecycle status for headless internal reconciliation.
func (h *AuthzHandler) GetTeamLifecycleState(
	ctx context.Context,
	req *iamauthzv1.GetTeamLifecycleStateRequest,
) (*iamauthzv1.GetTeamLifecycleStateResponse, error) {
	if h.lifecycle == nil {
		return nil, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "iam lifecycle reader is not configured")
	}
	teamID, err := parseTeamIDParam(req.GetTeamId())
	if err != nil {
		return nil, err
	}
	res, err := h.lifecycle.GetTeamLifecycleState(ctx, teamID)
	if err != nil {
		return nil, err
	}
	return &iamauthzv1.GetTeamLifecycleStateResponse{
		Found:       res.Found,
		TeamId:      res.TeamID.String(),
		Status:      string(res.Status),
		Suspended:   res.Suspended,
		SuspendedAt: timestamp(res.SuspendedAt),
		DeleteAfter: timestamp(res.DeleteAfter),
		ResolvedAt:  timestamppb.New(res.ResolvedAt.UTC()),
	}, nil
}

// GetUserLifecycleState reads authoritative user lifecycle status for headless internal reconciliation.
func (h *AuthzHandler) GetUserLifecycleState(
	ctx context.Context,
	req *iamauthzv1.GetUserLifecycleStateRequest,
) (*iamauthzv1.GetUserLifecycleStateResponse, error) {
	if h.lifecycle == nil {
		return nil, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "iam lifecycle reader is not configured")
	}
	userID, err := parseUserIDParam(req.GetUserId())
	if err != nil {
		return nil, err
	}
	res, err := h.lifecycle.GetUserLifecycleState(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &iamauthzv1.GetUserLifecycleStateResponse{
		Found:       res.Found,
		UserId:      res.UserID.String(),
		Status:      string(res.Status),
		Suspended:   res.Suspended,
		SuspendedAt: timestamp(res.SuspendedAt),
		ResolvedAt:  timestamppb.New(res.ResolvedAt.UTC()),
	}, nil
}
