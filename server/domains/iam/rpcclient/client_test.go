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
	teamResp *iamauthzv1.GetTeamLifecycleStateResponse
	userResp *iamauthzv1.GetUserLifecycleStateResponse
}

func (s *stubAuthzServer) ResolveAccess(context.Context, *iamauthzv1.ResolveAccessRequest) (*iamauthzv1.ResolveAccessResponse, error) {
	return &iamauthzv1.ResolveAccessResponse{}, nil
}

func (s *stubAuthzServer) GetTeamLifecycleState(context.Context, *iamauthzv1.GetTeamLifecycleStateRequest) (*iamauthzv1.GetTeamLifecycleStateResponse, error) {
	return s.teamResp, nil
}

func (s *stubAuthzServer) GetUserLifecycleState(context.Context, *iamauthzv1.GetUserLifecycleStateRequest) (*iamauthzv1.GetUserLifecycleStateResponse, error) {
	return s.userResp, nil
}

func TestClientLifecycleReadRoundTrip(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	suspAt := now.Add(-time.Hour)
	delAfter := now.Add(7 * 24 * time.Hour)
	teamID := public.NewTeamID()
	userID := public.NewUserID()

	stub := &stubAuthzServer{
		teamResp: &iamauthzv1.GetTeamLifecycleStateResponse{
			Found:       true,
			TeamId:      teamID.String(),
			Status:      string(public.TeamPendingDeletion),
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
	_, err = cli.GetTeamLifecycleState(t.Context(), public.TeamID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = cli.GetUserLifecycleState(t.Context(), public.UserID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	gotTeam, err := cli.GetTeamLifecycleState(t.Context(), teamID)
	if err != nil || !gotTeam.Found || gotTeam.TeamID != teamID ||
		gotTeam.Status != public.TeamPendingDeletion || !gotTeam.Suspended ||
		gotTeam.SuspendedAt == nil || !gotTeam.SuspendedAt.Equal(suspAt) ||
		gotTeam.DeleteAfter == nil || !gotTeam.DeleteAfter.Equal(delAfter) ||
		!gotTeam.ResolvedAt.Equal(now) {
		t.Fatalf("GetTeamLifecycleState unexpected result: (%+v, %v)", gotTeam, err)
	}

	gotUser, err := cli.GetUserLifecycleState(t.Context(), userID)
	if err != nil || !gotUser.Found || gotUser.UserID != userID ||
		gotUser.Status != public.UserSuspended || !gotUser.Suspended ||
		gotUser.SuspendedAt == nil || !gotUser.SuspendedAt.Equal(suspAt) ||
		!gotUser.ResolvedAt.Equal(now) {
		t.Fatalf("GetUserLifecycleState unexpected result: (%+v, %v)", gotUser, err)
	}

	// Bare UUID returned on the wire is strictly rejected.
	stub.teamResp.TeamId = teamID.UUID().String()
	if _, bareErr := cli.GetTeamLifecycleState(t.Context(), teamID); bareErr == nil {
		t.Fatal("expected GetTeamLifecycleState to reject bare UUID in response team_id")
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
