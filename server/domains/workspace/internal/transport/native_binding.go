package transport

import (
	"context"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var _ workspacev1connect.WorkspaceNativeBindingServiceHandler = (*NativeBindingHandler)(nil)

// NativeBindingService handles explicit workspace-to-native-session binding mutations.
type NativeBindingService interface {
	BindNativeSession(ctx context.Context, in credential.BindNativeSessionInput) (domain.WorkspaceCredential, error)
}

// NativeBindingHandler serves WorkspaceNativeBindingService over ConnectRPC.
type NativeBindingHandler struct {
	svc NativeBindingService
}

// NewNativeBindingHandler constructs a ConnectRPC handler for WorkspaceNativeBindingService.
func NewNativeBindingHandler(svc NativeBindingService) *NativeBindingHandler {
	return &NativeBindingHandler{svc: svc}
}

// RegisterPublic mounts WorkspaceNativeBindingService onto the customer-plane router.
func (h *NativeBindingHandler) RegisterPublic(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	h.RegisterBusiness(publicReg, router)
}

// RegisterBusiness mounts WorkspaceNativeBindingService onto the customer-plane business API.
func (h *NativeBindingHandler) RegisterBusiness(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if publicReg == nil {
		return
	}
	services := workspacev1.File_memoh_workspace_v1_pairing_proto.Services()
	publicReg.MountRouter(router, services.ByName("WorkspaceNativeBindingService"), func(srv *connect.Server) {
		workspacev1connect.RegisterWorkspaceNativeBindingServiceHandler(srv, h)
	})
}

// BindWorkspaceNativeSession explicitly binds workspace_id to native_session_id with optional CAS fencing.
func (h *NativeBindingHandler) BindWorkspaceNativeSession(
	ctx context.Context,
	req *workspacev1.BindWorkspaceNativeSessionRequest,
) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if h == nil || h.svc == nil {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace native binding service is not configured")
	}
	workspaceID, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	var expectedCredID domain.CredentialID
	if rawExpected := req.GetExpectedCredentialId(); rawExpected != "" {
		expectedCredID, err = domain.ParseCredentialID(rawExpected)
		if err != nil {
			return nil, invalidID("expected_credential_id")
		}
	}
	nativeSessionID, err := iampub.ParseSessionID(req.GetNativeSessionId())
	if err != nil {
		return nil, invalidID("native_session_id")
	}
	bound, err := h.svc.BindNativeSession(ctx, credential.BindNativeSessionInput{
		TenantID:             ac.TenantID,
		WorkspaceID:          workspaceID,
		ExpectedCredentialID: expectedCredID,
		NativeSessionID:      nativeSessionID,
	})
	if err != nil {
		return nil, err
	}
	return &workspacev1.BindWorkspaceNativeSessionResponse{
		CredentialId: bound.ID.String(),
		WorkspaceId:  bound.WorkspaceID.String(),
		Bound:        true,
	}, nil
}
