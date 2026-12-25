package transport

import (
	"context"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

var _ iamauthzv1connect.AuthzServiceHandler = (*AuthzHandler)(nil)

// AuthzHandler serves :19090 H2C memoh.iam.authz.v1.AuthzService RPCs.
type AuthzHandler struct {
	svc       AuthzService
	lifecycle public.LifecycleReader
}

// ResolveAccess verifies a bearer credential and optional tenant scope on the internal plane.
func (h *AuthzHandler) ResolveAccess(
	ctx context.Context,
	req *iamauthzv1.ResolveAccessRequest,
) (*iamauthzv1.ResolveAccessResponse, error) {
	if h.svc == nil {
		return nil, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "authz service is not configured")
	}
	var (
		tenantID       public.TenantID
		tenantSupplied bool
	)
	if rawTenantID := strings.TrimSpace(req.GetTenantId()); rawTenantID != "" {
		parsed, err := parseTenantIDParam(rawTenantID)
		if err != nil {
			return nil, err
		}
		tenantID = parsed
		tenantSupplied = true
	}
	res, err := h.svc.ResolveAccess(ctx, credential.ResolveAccessInput{
		BearerToken:         req.GetBearerToken(),
		CredentialKind:      req.GetCredentialKind(),
		TenantID:            tenantID,
		TenantSupplied:      tenantSupplied,
		RequiredPermissions: req.GetRequiredPermissions(),
	})
	if err != nil {
		return nil, err
	}
	return &iamauthzv1.ResolveAccessResponse{
		Valid:              res.Valid,
		Allowed:            res.Allowed,
		Plane:              string(res.Plane),
		CredentialKind:     string(res.CredentialKind),
		CredentialId:       res.CredentialID,
		CredentialIssuerId: res.CredentialIssuerID,
		ActorId:            res.ActorID,
		TenantId:           res.TenantID,
		UserStatus:         res.UserStatus,
		TenantStatus:       res.TenantStatus,
		Permissions:        res.Permissions,
		CacheTtlSeconds:    res.CacheTTLSeconds,
	}, nil
}

// GetTenantLifecycleState reads authoritative tenant lifecycle status for headless internal reconciliation.
func (h *AuthzHandler) GetTenantLifecycleState(
	ctx context.Context,
	req *iamauthzv1.GetTenantLifecycleStateRequest,
) (*iamauthzv1.GetTenantLifecycleStateResponse, error) {
	if h.lifecycle == nil {
		return nil, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "iam lifecycle reader is not configured")
	}
	tenantID, err := parseTenantIDParam(req.GetTenantId())
	if err != nil {
		return nil, err
	}
	res, err := h.lifecycle.GetTenantLifecycleState(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return &iamauthzv1.GetTenantLifecycleStateResponse{
		Found:       res.Found,
		TenantId:    res.TenantID.String(),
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
		SuspendedAt: timestamp(res.SuspendedAt),
		ResolvedAt:  timestamppb.New(res.ResolvedAt.UTC()),
	}, nil
}
