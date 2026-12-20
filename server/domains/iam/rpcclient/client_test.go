package rpcclient_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/iam/rpcclient"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type stubAuthzServer struct {
	tenantResp *iamauthzv1.GetTenantLifecycleStateResponse
	userResp   *iamauthzv1.GetUserLifecycleStateResponse
}

func (s *stubAuthzServer) ResolveAccess(context.Context, *iamauthzv1.ResolveAccessRequest) (*iamauthzv1.ResolveAccessResponse, error) {
	return &iamauthzv1.ResolveAccessResponse{}, nil
}

func (s *stubAuthzServer) GetTenantLifecycleState(context.Context, *iamauthzv1.GetTenantLifecycleStateRequest) (*iamauthzv1.GetTenantLifecycleStateResponse, error) {
	return s.tenantResp, nil
}

func (s *stubAuthzServer) GetUserLifecycleState(context.Context, *iamauthzv1.GetUserLifecycleStateRequest) (*iamauthzv1.GetUserLifecycleStateResponse, error) {
	return s.userResp, nil
}

func TestClientLifecycleReadRoundTrip(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	suspAt := now.Add(-time.Hour)
	delAfter := now.Add(7 * 24 * time.Hour)
	tenantID := public.NewTenantID()
	userID := public.NewUserID()

	stub := &stubAuthzServer{
		tenantResp: &iamauthzv1.GetTenantLifecycleStateResponse{
			Found:       true,
			TenantId:    tenantID.String(),
			Status:      string(public.TenantPendingDeletion),
			Suspended:   true,
			SuspendedAt: timestamppb.New(suspAt),
			DeleteAfter: timestamppb.New(delAfter),
			ResolvedAt:  timestamppb.New(now),
		},
		userResp: &iamauthzv1.GetUserLifecycleStateResponse{
			Found:       true,
			UserId:      userID.String(),
			Status:      string(public.UserSuspended),
			Suspended:   true,
			SuspendedAt: timestamppb.New(suspAt),
			ResolvedAt:  timestamppb.New(now),
		},
	}

	secret := config.NewSecret("iam-rpcclient-test-secret")
	srv := rpckittest.NewEdgeServer(
		t,
		func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
			reg.MountRouter(router, iamauthzv1.File_memoh_iam_authz_v1_authz_proto.Services().ByName("AuthzService"), func(c *connect.Server) {
				iamauthzv1connect.RegisterAuthzServiceHandler(c, stub)
			})
		},
		rpckittest.WithPlane(commonv1.Plane_PLANE_INTERNAL),
		rpckittest.WithInterceptors(rpckit.NewInternalServerInterceptor(secret)),
	)

	cfg := rpckit.DefaultClientConfig(srv.URL())
	cfg.SharedSecret = secret
	cli, err := rpcclient.New(cfg)
	if err != nil {
		t.Fatalf("rpcclient.New failed: %v", err)
	}

	// Verify zero ID validation fails fast locally.
	_, err = cli.GetTenantLifecycleState(t.Context(), public.TenantID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = cli.GetUserLifecycleState(t.Context(), public.UserID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	gotTenant, err := cli.GetTenantLifecycleState(t.Context(), tenantID)
	if err != nil || !gotTenant.Found || gotTenant.TenantID != tenantID ||
		gotTenant.Status != public.TenantPendingDeletion || !gotTenant.Suspended ||
		gotTenant.SuspendedAt == nil || !gotTenant.SuspendedAt.Equal(suspAt) ||
		gotTenant.DeleteAfter == nil || !gotTenant.DeleteAfter.Equal(delAfter) ||
		!gotTenant.ResolvedAt.Equal(now) {
		t.Fatalf("GetTenantLifecycleState unexpected result: (%+v, %v)", gotTenant, err)
	}

	gotUser, err := cli.GetUserLifecycleState(t.Context(), userID)
	if err != nil || !gotUser.Found || gotUser.UserID != userID ||
		gotUser.Status != public.UserSuspended || !gotUser.Suspended ||
		gotUser.SuspendedAt == nil || !gotUser.SuspendedAt.Equal(suspAt) ||
		!gotUser.ResolvedAt.Equal(now) {
		t.Fatalf("GetUserLifecycleState unexpected result: (%+v, %v)", gotUser, err)
	}

	// Bare UUID returned on the wire is strictly rejected.
	stub.tenantResp.TenantId = tenantID.UUID().String()
	if _, bareErr := cli.GetTenantLifecycleState(t.Context(), tenantID); bareErr == nil {
		t.Fatal("expected GetTenantLifecycleState to reject bare UUID in response tenant_id")
	}
	stub.userResp.UserId = userID.UUID().String()
	if _, bareErr := cli.GetUserLifecycleState(t.Context(), userID); bareErr == nil {
		t.Fatal("expected GetUserLifecycleState to reject bare UUID in response user_id")
	}

	// Invalid client config fails closed.
	if _, cfgErr := rpcclient.New(rpckit.ClientConfig{}); cfgErr == nil {
		t.Fatal("expected rpcclient.New to reject empty ClientConfig")
	}
}
