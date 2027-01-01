package transport

import (
	"context"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type enrollmentPrefix struct{}

type claimRequest interface {
	GetEnrollmentId() string
	GetTenantId() string
	GetAttemptId() string
	GetCodeVerifier() string
}

func (enrollmentPrefix) Prefix() string { return "wen" }

func parseEnrollmentID(raw string) (uuid.UUID, error) {
	id, err := typeid.ParseStrict[enrollmentPrefix](raw)
	if err != nil {
		return uuid.Nil(), domain.FieldError("enrollment_id", apperr.ViolationInvalidFormat, "invalid enrollment ID")
	}
	return id.UUID(), nil
}

func parseClaim(ctx context.Context, req claimRequest) (public.EnrollmentClaim, error) {
	tenant, err := public.ParseTenantUUID(req.GetTenantId())
	if err != nil {
		return public.EnrollmentClaim{}, err
	}
	id, err := parseEnrollmentID(req.GetEnrollmentId())
	if err != nil {
		return public.EnrollmentClaim{}, err
	}
	attempt, err := uuid.Parse(req.GetAttemptId())
	if err != nil || attempt == uuid.Nil() || attempt.String() != req.GetAttemptId() {
		return public.EnrollmentClaim{}, domain.FieldError("attempt_id", apperr.ViolationInvalidFormat, "invalid attempt ID")
	}
	return public.EnrollmentClaim{TenantID: public.TenantIDFromUUID(tenant), EnrollmentID: id, AttemptID: attempt, CodeVerifier: req.GetCodeVerifier(), ClientIP: loginClient(ctx).ClientIP}, nil
}

func enrollmentScope(scope string) workspacev1.WorkspaceOwnerScope {
	switch scope {
	case "user":
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	case "tenant":
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	default:
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED
	}
}

func (h *NativeSessionHandler) ClaimWorkspaceEnrollment(ctx context.Context, req *iamv1.ClaimWorkspaceEnrollmentRequest) (*iamv1.ClaimWorkspaceEnrollmentResponse, error) {
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		header := info.RequestHeader()
		if len(header.Values(httpkit.HeaderAuthorization)) > 0 || len(header.Values(httpkit.HeaderCookie)) > 0 {
			return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "anonymous access required")
		}
	}
	in, err := parseClaim(ctx, req)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ClaimWorkspaceEnrollment(ctx, in)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ClaimWorkspaceEnrollmentResponse{
		RootGrant: out.RootGrant, ExpiresAt: timestamppb.New(out.ExpiresAt),
		SessionId: out.SessionID.String(), UserId: out.UserID.String(), TenantId: out.TenantID.String(), ContextGeneration: out.ContextGeneration,
		WorkspaceId: workspacepub.WorkspaceIDFromUUID(out.WorkspaceID).String(), CredentialId: domain.FormatWorkspaceCredentialID(out.CredentialID),
		WorkspaceName: out.WorkspaceName, OwnerScope: enrollmentScope(out.OwnerScope), AccessRevision: out.AccessRevision, ConfirmExpiresAt: timestamppb.New(out.ConfirmExpiresAt),
	}), nil
}

func (h *NativeSessionHandler) ClaimWorkspaceEnrollmentReuse(ctx context.Context, req *iamv1.ClaimWorkspaceEnrollmentReuseRequest) (*iamv1.ClaimWorkspaceEnrollmentReuseResponse, error) {
	user, id, err := nativeRootActor(ctx)
	if err != nil {
		return nil, err
	}
	in, err := parseClaim(ctx, req)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ClaimWorkspaceEnrollmentReuse(ctx, in, user, id)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ClaimWorkspaceEnrollmentReuseResponse{
		SessionId: out.SessionID.String(), UserId: out.UserID.String(), TenantId: out.TenantID.String(), ContextGeneration: out.ContextGeneration,
		WorkspaceId: workspacepub.WorkspaceIDFromUUID(out.WorkspaceID).String(), CredentialId: domain.FormatWorkspaceCredentialID(out.CredentialID),
		WorkspaceName: out.WorkspaceName, OwnerScope: enrollmentScope(out.OwnerScope), AccessRevision: out.AccessRevision, ConfirmExpiresAt: timestamppb.New(out.ConfirmExpiresAt),
	}), nil
}

func (h *NativeSessionHandler) CompleteWorkspaceEnrollment(ctx context.Context, req *iamv1.CompleteWorkspaceEnrollmentRequest) (*iamv1.CompleteWorkspaceEnrollmentResponse, error) {
	user, id, err := nativeRootActor(ctx)
	if err != nil {
		return nil, err
	}
	enrollment, err := parseEnrollmentID(req.GetEnrollmentId())
	if err != nil {
		return nil, err
	}
	workspace, err := workspacepub.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, domain.FieldError("workspace_id", apperr.ViolationInvalidFormat, "invalid workspace ID")
	}
	credential, err := domain.ParseWorkspaceCredentialUUID(req.GetCredentialId())
	if err != nil {
		return nil, err
	}
	at, err := h.svc.CompleteWorkspaceEnrollment(ctx, iamspi.PortalCompletion{
		UserID: user, SessionID: id, EnrollmentID: enrollment, WorkspaceID: workspace.UUID(), CredentialID: credential,
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.CompleteWorkspaceEnrollmentResponse{Completed: true, CompletedAt: timestamppb.New(at)}), nil
}
