package transport

import (
	"context"

	templatev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// GetStatus verifies complete-mediation authorization and RLS tenant scope for the template domain.
func (h *Handler) GetStatus(
	ctx context.Context,
	_ *templatev1.GetStatusRequest,
) (*templatev1.GetStatusResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	items, err := h.svc.ListItems(ctx, ac.TenantID, pagination.DefaultPageSize)
	if err != nil {
		return nil, err
	}
	return &templatev1.GetStatusResponse{
		Status:   "ok",
		TenantId: iampub.FormatTenantID(ac.TenantID),
		Items:    toProtoItems(items),
	}, nil
}
