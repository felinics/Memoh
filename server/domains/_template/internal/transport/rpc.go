// Package transport implements ConnectRPC handlers for the template domain without importing store or kernel/db.
package transport

import (
	"context"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	templatev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1/templatev1connect"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var _ templatev1connect.TemplateServiceHandler = (*Handler)(nil)

// Service defines the narrow domain capability surface consumed by the template RPC transport.
type Service interface {
	ListItems(ctx context.Context, tenantID uuid.UUID, limit int32) ([]public.Item, error)
}

// Handler binds template ConnectRPC procedures to Service without importing store or kernel/db.
type Handler struct {
	svc Service
}

// NewHandler constructs a transport Handler.
func NewHandler(svc Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterPublic mounts customer-plane ConnectRPC procedures onto publicReg and router.
func (h *Handler) RegisterPublic(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if publicReg == nil {
		return
	}
	sd := templatev1.File_memoh_template_v1_template_proto.Services().ByName("TemplateService")
	publicReg.MountRouter(router, sd, func(srv *connect.Server) {
		templatev1connect.RegisterTemplateServiceHandler(srv, h)
	})
}

func toProtoItems(items []public.Item) []*templatev1.Item {
	out := make([]*templatev1.Item, 0, len(items))
	for _, it := range items {
		out = append(out, &templatev1.Item{
			Id:        it.ID.String(),
			TenantId:  iampub.FormatTenantID(it.TenantID),
			Name:      it.Name,
			CreatedBy: iampub.FormatUserID(it.CreatedBy),
			CreatedAt: timestamppb.New(it.CreatedAt),
		})
	}
	return out
}
