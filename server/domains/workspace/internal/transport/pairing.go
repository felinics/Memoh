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
}

func (h *PairingHandler) StartPairing(ctx context.Context, req *workspacev1.StartPairingRequest) (*workspacev1.StartPairingResponse, error) {
	setNoStoreHeader(ctx)
	if err := requireAnonymousPairing(ctx); err != nil {
		return nil, err
	}
	if err := h.requireConfigured(); err != nil {
		return nil, err
	}
	tenantID, err := iampub.ParseTenantID(req.GetTenantId())
	if err != nil {
		return nil, invalidID("tenant_id")
	}
	scope, err := fromProtoOwnerScope(req.GetOwnerScope(), true, "owner_scope")
	if err != nil {
		return nil, err
	}
	started, err := h.svc.StartScoped(ctx, tenantID.UUID(), req.GetProofSha256(), scope)
	if err != nil {
		return nil, err
	}
	if started.ID == uuid.Nil() {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing request missing identifier")
	}
	out := &workspacev1.StartPairingResponse{
		PairingId:   domain.PairingIDFromUUID(started.ID).String(),
		UserCode:    started.UserCode,
		Environment: started.Environment,
	}
	if !started.ExpiresAt.IsZero() {
		out.ExpiresAt = timestamppb.New(started.ExpiresAt)
	}
	return out, nil
}

func (h *PairingHandler) PollPairing(ctx context.Context, req *workspacev1.PollPairingRequest) (*workspacev1.PollPairingResponse, error) {
	setNoStoreHeader(ctx)
	if err := requireAnonymousPairing(ctx); err != nil {
		return nil, err
	}
	if err := h.requireConfigured(); err != nil {
		return nil, err
	}
	tenantID, pairingID, err := parsePublicPairingIDs(req.GetTenantId(), req.GetPairingId())
	if err != nil {
		return nil, err
	}
	result, err := h.svc.Poll(ctx, tenantID, pairingID, req.GetProof(), req.GetTokenSha256(), req.GetTokenPrefix())
	if err != nil {
		return nil, err
	}
	protoPairing, err := toProtoPairing(result)
	if err != nil {
		return nil, err
	}
	return &workspacev1.PollPairingResponse{Pairing: protoPairing}, nil
}

func (h *PairingHandler) CancelPairing(ctx context.Context, req *workspacev1.CancelPairingRequest) (*workspacev1.CancelPairingResponse, error) {
	setNoStoreHeader(ctx)
	if err := requireAnonymousPairing(ctx); err != nil {
		return nil, err
	}
	if err := h.requireConfigured(); err != nil {
		return nil, err
	}
	tenantID, pairingID, err := parsePublicPairingIDs(req.GetTenantId(), req.GetPairingId())
	if err != nil {
		return nil, err
	}
	result, err := h.svc.Cancel(ctx, tenantID, pairingID, req.GetProof())
	if err != nil {
		return nil, err
	}
	protoPairing, err := toProtoPairing(result)
	if err != nil {
		return nil, err
	}
	return &workspacev1.CancelPairingResponse{Pairing: protoPairing}, nil
}

func (h *PairingHandler) InspectPairing(ctx context.Context, req *workspacev1.InspectPairingRequest) (*workspacev1.InspectPairingResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := requirePairingSession(ctx)
	if err != nil {
		return nil, err
	}
	if err = h.requireConfigured(); err != nil {
		return nil, err
	}
	result, err := h.svc.Inspect(ctx, ac.TenantID, req.GetUserCode())
	if err != nil {
		return nil, err
	}
	protoPairing, err := toProtoPairing(result)
	if err != nil {
		return nil, err
	}
	return &workspacev1.InspectPairingResponse{Pairing: protoPairing}, nil
}

func (h *PairingHandler) ApprovePairing(ctx context.Context, req *workspacev1.ApprovePairingRequest) (*workspacev1.ApprovePairingResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := requirePairingSession(ctx)
	if err != nil {
		return nil, err
	}
	if err = h.requireConfigured(); err != nil {
		return nil, err
	}
	pairingID, err := domain.ParsePairingID(req.GetPairingId())
	if err != nil {
		return nil, invalidID("pairing_id")
	}
	ownerScope, err := fromProtoOwnerScope(req.GetOwnerScope(), true, "owner_scope")
	if err != nil {
		return nil, err
	}
	result, err := h.svc.Approve(ctx, ac.TenantID, pairingID.UUID(), req.GetUserCode(), req.GetName(), ownerScope)
	if err != nil {
		return nil, err
	}
	protoPairing, err := toProtoPairing(result)
	if err != nil {
		return nil, err
	}
	return &workspacev1.ApprovePairingResponse{Pairing: protoPairing}, nil
}

func (h *PairingHandler) DenyPairing(ctx context.Context, req *workspacev1.DenyPairingRequest) (*workspacev1.DenyPairingResponse, error) {
	setNoStoreHeader(ctx)
	ac, err := requirePairingSession(ctx)
	if err != nil {
		return nil, err
	}
	if err = h.requireConfigured(); err != nil {
		return nil, err
	}
	pairingID, err := domain.ParsePairingID(req.GetPairingId())
	if err != nil {
		return nil, invalidID("pairing_id")
	}
	result, err := h.svc.Deny(ctx, ac.TenantID, pairingID.UUID(), req.GetUserCode())
	if err != nil {
		return nil, err
	}
	protoPairing, err := toProtoPairing(result)
	if err != nil {
		return nil, err
	}
	return &workspacev1.DenyPairingResponse{Pairing: protoPairing}, nil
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
		EnrollmentId: domain.EnrollmentIDFromUUID(issued.ID).String(),
		Token:        issued.Token,
		ServerOrigin: issued.ServerOrigin,
		Command:      issued.Command,
		Name:         issued.Name,
		OwnerScope:   toProtoOwnerScope(issued.OwnerScope),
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

func (h *PairingHandler) RedeemConnectToken(ctx context.Context, req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
	setNoStoreHeader(ctx)
	if err := requireAnonymousPairing(ctx); err != nil {
		return nil, err
	}
	if err := h.requireConfigured(); err != nil {
		return nil, err
	}
	scope, err := fromProtoOwnerScope(req.GetOwnerScope(), true, "owner_scope")
	if err != nil {
		return nil, err
	}
	redeemed, err := h.svc.RedeemScoped(ctx, req.GetToken(), req.GetName(), scope)
	if err != nil {
		return nil, err
	}
	return &workspacev1.RedeemConnectTokenResponse{
		WorkspaceId:     redeemed.WorkspaceID.String(),
		WorkspaceName:   redeemed.WorkspaceName,
		TenantId:        iampub.TenantIDFromUUID(redeemed.TenantID).String(),
		CredentialToken: redeemed.CredentialToken,
		OwnerScope:      toProtoOwnerScope(redeemed.OwnerScope),
	}, nil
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
	if info, ok := connect.CallInfoForServerContext(ctx); ok && len(info.RequestHeader().Values(httpkit.HeaderAuthorization)) > 0 {
		return apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "authorization header is not allowed on anonymous pairing endpoint")
	}
	if _, authenticated := authctx.FromContext(ctx); authenticated {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "anonymous access required")
	}
	return nil
}

func requirePairingSession(ctx context.Context) (authctx.AuthContext, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return authctx.AuthContext{}, err
	}
	if ac.Plane != authctx.PlaneCustomer || (ac.CredentialKind != "" && ac.CredentialKind != authctx.CredentialSession) {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "customer session required")
	}
	return ac, nil
}

func parsePublicPairingIDs(rawTenant, rawPairing string) (uuid.UUID, uuid.UUID, error) {
	tenantID, err := iampub.ParseTenantID(rawTenant)
	if err != nil {
		return uuid.Nil(), uuid.Nil(), invalidID("tenant_id")
	}
	pairingID, err := domain.ParsePairingID(rawPairing)
	if err != nil {
		return uuid.Nil(), uuid.Nil(), invalidID("pairing_id")
	}
	return tenantID.UUID(), pairingID.UUID(), nil
}

func toProtoPairing(res pairing.Result) (*workspacev1.WorkspacePairing, error) {
	if res.ID == uuid.Nil() {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing result missing identifier")
	}
	status, ok := toProtoPairingStatus(res.Status)
	if !ok {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid pairing status")
	}
	out := &workspacev1.WorkspacePairing{
		PairingId:  domain.PairingIDFromUUID(res.ID).String(),
		Status:     status,
		OwnerScope: toProtoOwnerScope(res.OwnerScope),
	}
	if !res.ExpiresAt.IsZero() {
		out.ExpiresAt = timestamppb.New(res.ExpiresAt)
	}
	if status == workspacev1.PairingStatus_PAIRING_STATUS_APPROVED && res.WorkspaceID != uuid.Nil() {
		out.WorkspaceId = public.WorkspaceIDFromUUID(res.WorkspaceID).String()
	}
	return out, nil
}

func toProtoPairingStatus(raw string) (workspacev1.PairingStatus, bool) {
	switch raw {
	case pairing.StatusPending:
		return workspacev1.PairingStatus_PAIRING_STATUS_PENDING, true
	case pairing.StatusApproved:
		return workspacev1.PairingStatus_PAIRING_STATUS_APPROVED, true
	case pairing.StatusDenied:
		return workspacev1.PairingStatus_PAIRING_STATUS_DENIED, true
	case pairing.StatusCancelled:
		return workspacev1.PairingStatus_PAIRING_STATUS_CANCELLED, true
	case pairing.StatusExpired:
		return workspacev1.PairingStatus_PAIRING_STATUS_EXPIRED, true
	default:
		return workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED, false
	}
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
