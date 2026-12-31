package transport

import (
	"context"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	GetNativeBinding(context.Context, uuid.UUID, public.WorkspaceID) (credential.NativeBindingInfo, error)
	RevokeNativeBinding(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID) (bool, error)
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
	scope, err := fromProtoOwnerScope(req.GetExpectedOwnerScope(), false, "expected_owner_scope")
	if err != nil {
		return nil, err
	}
	if req.ExpectedAccessRevision == nil {
		return nil, apperr.FieldError(public.CodeInvalidInput, "missing access revision", "expected_access_revision", apperr.ViolationRequired, "access revision is required")
	}
	oldWorkspace, oldBinding, err := parsePriorBinding(req)
	if err != nil {
		return nil, err
	}
	bound, err := h.svc.BindNativeSession(ctx, credential.BindNativeSessionInput{
		TenantID:                   ac.TenantID,
		WorkspaceID:                workspaceID,
		ExpectedCredentialID:       expectedCredID,
		NativeSessionID:            nativeSessionID,
		ExpectedOwnerScope:         scope,
		ExpectedContextGeneration:  req.GetExpectedContextGeneration(),
		ExpectedAccessRevision:     req.ExpectedAccessRevision,
		ReplaceSessionWorkspaceID:  oldWorkspace,
		ReplaceSessionCredentialID: oldBinding,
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

func (h *NativeBindingHandler) GetWorkspaceNativeBinding(ctx context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	info, err := h.svc.GetNativeBinding(ctx, ac.TenantID, id)
	if err != nil {
		return nil, err
	}
	resp := &workspacev1.GetWorkspaceNativeBindingResponse{
		WorkspaceId: info.WorkspaceID.String(), OwnerScope: toProtoOwnerScope(info.OwnerScope), AccessRevision: info.AccessRevision,
	}
	if !info.CredentialID.IsZero() {
		resp.Bound = true
		resp.CredentialId = info.CredentialID.String()
		resp.CreatedAt = timestamppb.New(info.CreatedAt)
		resp.BoundToCallerSession = info.BoundToCallerSession
	}
	return resp, nil
}

func (h *NativeBindingHandler) RevokeWorkspaceNativeBinding(ctx context.Context, req *workspacev1.RevokeWorkspaceNativeBindingRequest) (*workspacev1.RevokeWorkspaceNativeBindingResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	expected, err := domain.ParseCredentialID(req.GetExpectedCredentialId())
	if err != nil {
		return nil, invalidID("expected_credential_id")
	}
	revoked, err := h.svc.RevokeNativeBinding(ctx, ac.TenantID, id, expected)
	if err != nil {
		return nil, err
	}
	return &workspacev1.RevokeWorkspaceNativeBindingResponse{Revoked: revoked}, nil
}

func parsePriorBinding(req *workspacev1.BindWorkspaceNativeSessionRequest) (public.WorkspaceID, domain.CredentialID, error) {
	if req.GetReplaceSessionWorkspaceId() == "" && req.GetReplaceSessionCredentialId() == "" {
		return public.WorkspaceID{}, domain.CredentialID{}, nil
	}
	id, err := public.ParseWorkspaceID(req.GetReplaceSessionWorkspaceId())
	if err != nil {
		return public.WorkspaceID{}, domain.CredentialID{}, invalidID("replace_session_workspace_id")
	}
	binding, err := domain.ParseCredentialID(req.GetReplaceSessionCredentialId())
	if err != nil {
		return public.WorkspaceID{}, domain.CredentialID{}, invalidID("replace_session_credential_id")
	}
	return id, binding, nil
}
