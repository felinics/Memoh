package transport_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	templatev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1/templatev1connect"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type fakeService struct {
	items        []public.Item
	gotTeamID    uuid.UUID
	gotLimit     int32
	listItemsErr error
}

func (f *fakeService) ListItems(_ context.Context, teamID uuid.UUID, limit int32) ([]public.Item, error) {
	f.gotTeamID = teamID
	f.gotLimit = limit
	if f.listItemsErr != nil {
		return nil, f.listItemsErr
	}
	return f.items, nil
}

func TestHandlerGetStatusEnforcesTeamScope(t *testing.T) {
	t.Parallel()

	itemID := public.NewItemID()
	teamID := uuid.NewV7()
	actorID := uuid.NewV7()
	createdAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	svc := &fakeService{
		items: []public.Item{{
			ID:        itemID,
			TeamID:    teamID,
			Name:      "Team Visible Item",
			CreatedBy: actorID,
			CreatedAt: createdAt,
		}},
	}
	h := transport.NewHandler(svc)
	srv := rpckittest.NewEdgeServer(
		t,
		func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
			h.RegisterPublic(reg, router)
		},
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{
			"Bearer customer": authctxtest.Customer(actorID, teamID, public.DefaultOwnerPermissions()...),
			"Bearer staff":    authctxtest.Staff(uuid.NewV7(), string(authctx.StaffReadOnly), authctx.StaffReadOnly),
		}),
	)
	client := templatev1connect.NewTemplateServiceClient(srv.ConnectClient())

	// Unauthenticated call fails closed.
	_, err := client.GetStatus(t.Context(), &templatev1.GetStatusRequest{})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, "")

	// Staff principal fails closed on customer RPC.
	staffCtx, staffInfo := connect.NewClientContext(t.Context())
	staffInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer staff")
	_, err = client.GetStatus(staffCtx, &templatev1.GetStatusRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")

	// Customer principal succeeds and reads verified TeamID from authctx.
	custCtx, custInfo := connect.NewClientContext(t.Context())
	custInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer customer")
	rawResp, err := client.GetStatus(custCtx, &templatev1.GetStatusRequest{})
	resp := rpckittest.Must(t, rawResp, err)
	if svc.gotTeamID != teamID || svc.gotLimit != pagination.DefaultPageSize {
		t.Fatalf("got (team=%s, limit=%d), want (team=%s, limit=%d)", svc.gotTeamID, svc.gotLimit, teamID, pagination.DefaultPageSize)
	}
	if resp.GetStatus() != "ok" || resp.GetTeamId() != iampub.FormatTeamID(teamID) {
		t.Fatalf("unexpected GetStatus response: %+v", resp)
	}
	if len(resp.GetItems()) != 1 ||
		resp.GetItems()[0].GetId() != itemID.String() ||
		resp.GetItems()[0].GetTeamId() != iampub.FormatTeamID(teamID) ||
		resp.GetItems()[0].GetCreatedBy() != iampub.FormatUserID(actorID) ||
		resp.GetItems()[0].GetName() != "Team Visible Item" {
		t.Fatalf("unexpected GetStatus items: %+v", resp.GetItems())
	}
}
