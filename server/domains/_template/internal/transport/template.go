package transport

import (
	"context"

	templatev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// GetStatus verifies complete-mediation authorization and RLS team scope for the template domain.
func (h *Handler) GetStatus(
	ctx context.Context,
	_ *templatev1.GetStatusRequest,
) (*templatev1.GetStatusResponse, error) {
	ac, err := authctx.RequireTeam(ctx)
	if err != nil {
		return nil, err
	}
	items, err := h.svc.ListItems(ctx, ac.TeamID, pagination.DefaultPageSize)
	if err != nil {
		return nil, err
	}
	return &templatev1.GetStatusResponse{
		Status: "ok",
		TeamId: iampub.FormatTeamID(ac.TeamID),
		Items:  toProtoItems(items),
	}, nil
}
