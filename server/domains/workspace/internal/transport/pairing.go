package transport

import (
	"context"
	"net/http"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var _ workspacev1connect.WorkspacePairingServiceHandler = (*PairingHandler)(nil)

// PairingHandler serves WorkspacePairingService over ConnectRPC.
type PairingHandler struct {
	svc *pairing.Service
}

// NewPairingHandler constructs a handler backed directly by pairing.Service.
func NewPairingHandler(svc *pairing.Service) *PairingHandler {
	return &PairingHandler{svc: svc}
}

// RegisterBusiness mounts WorkspacePairingService onto the customer-plane business API.
func (h *PairingHandler) RegisterBusiness(publicReg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if publicReg == nil {
		return
	}
	pairings := workspacev1.File_memoh_workspace_v1_pairing_proto.Services()
	publicReg.MountRouter(router, pairings.ByName("WorkspacePairingService"), func(srv *connect.Server) {
		workspacev1connect.RegisterWorkspacePairingServiceHandler(srv, h)
	})
	if router == nil {
		return
	}
	// Retired clients must fail before the token is read or redemption is attempted.
	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID:    "workspace-reject-legacy-redemption",
		Method:         http.MethodPost,
		Path:           "/" + workspacev1connect.WorkspacePairingServiceName + "/RedeemConnectToken",
		SkipCookieAuth: true,
	}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
		httpkit.WriteConnectError(r.Context(), w, r, apperr.New(apperr.KindPrecondition, public.CodeClientUpgradeRequired,
			"client upgrade required: static machine credentials have been retired; upgrade memoh CLI and re-run setup"), 0)
	})
}

func (h *PairingHandler) CreateConnectToken(ctx context.Context, req *workspacev1.CreateConnectTokenRequest) (*workspacev1.CreateConnectTokenResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if err = h.requireConfigured(); err != nil {
		return nil, err
	}
	ownerScope, err := fromProtoOwnerScope(req.GetOwnerScope(), true, "owner_scope")
	if err != nil {
		return nil, err
	}
	issued, err := h.svc.CreateConnectToken(ctx, ac.TenantID, req.GetName(), req.GetWorkdir(), req.GetServerOrigin(), ownerScope)
	if err != nil {
		return nil, err
	}
	if issued.ID == uuid.Nil() {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "connect token missing identifier")
	}
	out := &workspacev1.CreateConnectTokenResponse{
		EnrollmentId:      domain.EnrollmentIDFromUUID(issued.ID).String(),
		Token:             issued.Token,
		ServerOrigin:      issued.ServerOrigin,
		Command:           issued.Command,
		PowershellCommand: issued.PowerShellCommand,
		Name:              issued.Name,
		OwnerScope:        toProtoOwnerScope(issued.OwnerScope),
	}
	if !issued.ExpiresAt.IsZero() {
		out.ExpiresAt = timestamppb.New(issued.ExpiresAt)
	}
	return out, nil
}

func (h *PairingHandler) GetConnectStatus(ctx context.Context, req *workspacev1.GetConnectStatusRequest) (*workspacev1.GetConnectStatusResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if err = h.requireConfigured(); err != nil {
		return nil, err
	}
	enrollmentID, err := domain.ParseEnrollmentID(req.GetEnrollmentId())
	if err != nil {
		return nil, invalidID("enrollment_id")
	}
	status, err := h.svc.GetConnectStatus(ctx, ac.TenantID, enrollmentID.UUID())
	if err != nil {
		return nil, err
	}
	protoStatus, ok := toProtoConnectStatus(status.Status)
	if !ok {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid connect token status")
	}
	out := &workspacev1.GetConnectStatusResponse{
		EnrollmentId: domain.EnrollmentIDFromUUID(status.ID).String(),
		Status:       protoStatus,
		OwnerScope:   toProtoOwnerScope(status.OwnerScope),
	}
	if !status.ExpiresAt.IsZero() {
		out.ExpiresAt = timestamppb.New(status.ExpiresAt)
	}
	if protoStatus == workspacev1.ConnectTokenStatus_CONNECT_TOKEN_STATUS_REDEEMED && status.WorkspaceID != uuid.Nil() {
		out.WorkspaceId = public.WorkspaceIDFromUUID(status.WorkspaceID).String()
		out.WorkspaceName = status.WorkspaceName
	}
	return out, nil
}

func (h *PairingHandler) RedeemWorkspaceEnrollment(ctx context.Context, req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
	setNoStoreHeader(ctx)
	if err := requireAnonymousPairing(ctx); err != nil {
		return nil, err
	}
	if err := h.requireConfigured(); err != nil {
		return nil, err
	}
	scope, err := fromProtoOwnerScope(req.GetOwnerScope(), false, "owner_scope")
	if err != nil {
		return nil, err
	}
	attemptID, err := parseEnrollmentAttempt(req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	var expected uuid.UUID
	if req.GetExpectedTenantId() != "" {
		expected, err = iampub.ParseTenantUUID(req.GetExpectedTenantId())
		if err != nil {
			return nil, invalidID("expected_tenant_id")
		}
	}
	receipt, err := h.svc.RedeemWorkspaceEnrollmentForTenant(ctx, req.GetToken(), req.GetName(), scope, attemptID, expected)
	if err != nil {
		return nil, err
	}
	return &workspacev1.RedeemWorkspaceEnrollmentResponse{
		WorkspaceId:   receipt.WorkspaceID.String(),
		WorkspaceName: receipt.WorkspaceName,
		TenantId:      iampub.TenantIDFromUUID(receipt.TenantID).String(),
		OwnerScope:    toProtoOwnerScope(receipt.OwnerScope),
		AttemptId:     receipt.AttemptID.String(),
	}, nil
}

func (h *PairingHandler) GetWorkspaceEnrollmentReceipt(ctx context.Context, req *workspacev1.GetWorkspaceEnrollmentReceiptRequest) (*workspacev1.GetWorkspaceEnrollmentReceiptResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if err = h.requireConfigured(); err != nil {
		return nil, err
	}
	attemptID, err := parseEnrollmentAttempt(req.GetAttemptId())
	if err != nil {
		return nil, err
	}
	receipt, err := h.svc.GetWorkspaceEnrollmentReceipt(ctx, ac.TenantID, attemptID)
	if err != nil {
		return nil, err
	}
	return &workspacev1.GetWorkspaceEnrollmentReceiptResponse{
		WorkspaceId:    receipt.WorkspaceID.String(),
		WorkspaceName:  receipt.WorkspaceName,
		TenantId:       iampub.TenantIDFromUUID(receipt.TenantID).String(),
		OwnerScope:     toProtoOwnerScope(receipt.OwnerScope),
		AttemptId:      receipt.AttemptID.String(),
		AccessRevision: receipt.AccessRevision,
	}, nil
}

func parseEnrollmentAttempt(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil() {
		return uuid.Nil(), apperr.FieldError(public.CodeInvalidInput, "invalid attempt_id", "attempt_id",
			apperr.ViolationInvalidFormat, "attempt_id must be a nonzero UUID")
	}
	return id, nil
}

func (h *PairingHandler) requireConfigured() error {
	if h == nil || h.svc == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing service is not configured")
	}
	return nil
}

func setNoStoreHeader(ctx context.Context) {
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	}
}

func requireAnonymousPairing(ctx context.Context) error {
	if info, ok := connect.CallInfoForServerContext(ctx); ok && (len(info.RequestHeader().Values(httpkit.HeaderAuthorization)) > 0 || len(info.RequestHeader().Values("Cookie")) > 0) {
		return apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "credentials are not allowed on anonymous pairing endpoints")
	}
	if _, authenticated := authctx.FromContext(ctx); authenticated {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "anonymous access required")
	}
	return nil
}

func toProtoConnectStatus(raw string) (workspacev1.ConnectTokenStatus, bool) {
	switch raw {
	case pairing.ConnectStatusPending:
		return workspacev1.ConnectTokenStatus_CONNECT_TOKEN_STATUS_PENDING, true
	case pairing.ConnectStatusRedeemed:
		return workspacev1.ConnectTokenStatus_CONNECT_TOKEN_STATUS_REDEEMED, true
	case pairing.ConnectStatusExpired:
		return workspacev1.ConnectTokenStatus_CONNECT_TOKEN_STATUS_EXPIRED, true
	default:
		return workspacev1.ConnectTokenStatus_CONNECT_TOKEN_STATUS_UNSPECIFIED, false
	}
}
