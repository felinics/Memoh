package integration_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/iam/rpcclient"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestHeadlessLifecycleSnapshotsOnTenantRolePostgres(t *testing.T) {
	// openLifecycleRolePools skips under -short.
	tenantPool, adminWriter, _, _ := openLifecycleRolePools(t)
	ctx := t.Context()

	// Wire IAM with ONLY the role_app_tenant pool (matching cmd/api :19090 runtime) —
	// nil GlobalReader and nil SystemReader prove FORCE RLS & role_app_tenant grants suffice.
	fixedNow := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	cfg := iam.DefaultConfig()
	mod := iam.New(cfg, iam.Dependencies{
		Pool: tenantPool,
		Now:  func() time.Time { return fixedNow },
	})

	secret := config.NewSecret("pg-headless-lifecycle-secret")
	internalSrv := rpckittest.NewEdgeServer(
		t,
		mod.RegisterInternal,
		rpckittest.WithPlane(commonv1.Plane_PLANE_INTERNAL),
		rpckittest.WithInterceptors(rpckit.NewInternalServerInterceptor(secret)),
	)

	// Unauthenticated internal RPC calls with an explicit deadline must be rejected.
	rawClient := iamauthzv1connect.NewAuthzServiceClient(internalSrv.ConnectClient())
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, unauthTeamErr := rawClient.GetTeamLifecycleState(callCtx, &iamauthzv1.GetTeamLifecycleStateRequest{
		TeamId: public.NewTeamID().String(),
	})
	rpckittest.RequireCode(t, unauthTeamErr, connect.CodeUnauthenticated, "")
	_, unauthUserErr := rawClient.GetUserLifecycleState(callCtx, &iamauthzv1.GetUserLifecycleStateRequest{
		UserId: public.NewUserID().String(),
	})
	rpckittest.RequireCode(t, unauthUserErr, connect.CodeUnauthenticated, "")

	// Build canonical process-agnostic rpcclient.Client over :19090.
	cliCfg := rpckit.DefaultClientConfig(internalSrv.URL())
	cliCfg.SharedSecret = secret
	cli, err := rpcclient.New(cliCfg)
	okResult(t, err)

	// Seed user and team through the store under role_app_tenant RLS.
	st := store.New()
	userID := public.NewUserID()
	teamID := public.NewTeamID()
	okResult(t, tenantPool.WithinTeamTx(ctx, teamID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		email := "headless-" + uuid.NewV7().String() + "@example.test"
		if _, uErr := st.InsertUser(txCtx, tx, public.User{
			ID:          userID,
			Email:       email,
			DisplayName: "Headless Snapshot User",
			Status:      public.UserActive,
			Locale:      "en-US",
			CreatedAt:   fixedNow.Add(-time.Hour),
		}); uErr != nil {
			return uErr
		}
		if _, tErr := st.InsertTeam(txCtx, tx, public.Team{
			ID:          teamID,
			Slug:        "headless-" + uuid.NewV4().String()[:8],
			DisplayName: "Headless Team",
			CreatedBy:   userID,
			Status:      public.TeamActive,
			CreatedAt:   fixedNow.Add(-time.Hour),
		}); tErr != nil {
			return tErr
		}
		return nil
	}))

	// 1. Active user & active team snapshots (verified across both :19090 rpcclient and in-process Module LifecycleReader).
	gotUser, err := cli.GetUserLifecycleState(ctx, userID)
	okResult(t, err)
	if !gotUser.Found || gotUser.UserID != userID || gotUser.Status != public.UserActive ||
		gotUser.Suspended || gotUser.SuspendedAt != nil || !gotUser.ResolvedAt.Equal(fixedNow) {
		t.Fatalf("unexpected active user snapshot: %+v", gotUser)
	}
	inProcUser, err := mod.GetUserLifecycleState(ctx, userID)
	okResult(t, err)
	if inProcUser != gotUser {
		t.Fatalf("in-process Module.GetUserLifecycleState mismatch: inProc=%+v rpc=%+v", inProcUser, gotUser)
	}
	gotTeam, err := cli.GetTeamLifecycleState(ctx, teamID)
	okResult(t, err)
	if !gotTeam.Found || gotTeam.TeamID != teamID || gotTeam.Status != public.TeamActive ||
		gotTeam.Suspended || gotTeam.SuspendedAt != nil || gotTeam.DeleteAfter != nil || !gotTeam.ResolvedAt.Equal(fixedNow) {
		t.Fatalf("unexpected active team snapshot: %+v", gotTeam)
	}
	inProcTeam, err := mod.GetTeamLifecycleState(ctx, teamID)
	okResult(t, err)
	if inProcTeam != gotTeam {
		t.Fatalf("in-process Module.GetTeamLifecycleState mismatch: inProc=%+v rpc=%+v", inProcTeam, gotTeam)
	}

	// 2. Suspend user & suspend team via HostAdminAdapter on role_admin_rw, and schedule team deletion.
	suspAt := fixedNow.Add(-10 * time.Minute)
	delAfter := fixedNow.Add(7 * 24 * time.Hour)
	okResult(t, adminWriter.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if _, _, sErr := mod.HostAdminAdapter().SuspendUserTx(txCtx, tx, userID, suspAt); sErr != nil {
			return sErr
		}
		if _, _, sErr := mod.HostAdminAdapter().SuspendTeamTx(txCtx, tx, teamID, suspAt); sErr != nil {
			return sErr
		}
		return nil
	}))
	okResult(t, tenantPool.WithinTeamTx(ctx, teamID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		_, dErr := st.UpdateTeamStatus(txCtx, tx, teamID, public.TeamPendingDeletion, &delAfter, fixedNow)
		return dErr
	}))

	gotSuspUser, err := cli.GetUserLifecycleState(ctx, userID)
	okResult(t, err)
	if !gotSuspUser.Found || gotSuspUser.Status != public.UserSuspended || !gotSuspUser.Suspended ||
		gotSuspUser.SuspendedAt == nil || !gotSuspUser.SuspendedAt.Equal(suspAt) {
		t.Fatalf("unexpected suspended user snapshot: %+v", gotSuspUser)
	}
	gotSuspTeam, err := cli.GetTeamLifecycleState(ctx, teamID)
	okResult(t, err)
	if !gotSuspTeam.Found || gotSuspTeam.Status != public.TeamPendingDeletion || !gotSuspTeam.Suspended ||
		gotSuspTeam.SuspendedAt == nil || !gotSuspTeam.SuspendedAt.Equal(suspAt) ||
		gotSuspTeam.DeleteAfter == nil || !gotSuspTeam.DeleteAfter.Equal(delAfter) {
		t.Fatalf("unexpected pending-deletion suspended team snapshot: %+v", gotSuspTeam)
	}

	// 3. Purged DELETED team tombstone remains readable by role_app_tenant via forced-RLS SingleTeamRead.
	okResult(t, tenantPool.WithinTeamTx(ctx, teamID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		_, dErr := st.UpdateTeamStatus(txCtx, tx, teamID, public.TeamDeleted, nil, fixedNow)
		return dErr
	}))
	gotDeletedTeam, err := cli.GetTeamLifecycleState(ctx, teamID)
	okResult(t, err)
	if !gotDeletedTeam.Found || gotDeletedTeam.Status != public.TeamDeleted || gotDeletedTeam.DeleteAfter != nil {
		t.Fatalf("unexpected deleted team snapshot: %+v", gotDeletedTeam)
	}

	// 4. Unknown user & team return Found=false without error.
	missingUser := public.NewUserID()
	gotMissingUser, err := cli.GetUserLifecycleState(ctx, missingUser)
	okResult(t, err)
	if gotMissingUser.Found || gotMissingUser.UserID != missingUser || gotMissingUser.Status != "" {
		t.Fatalf("unexpected missing user snapshot: %+v", gotMissingUser)
	}
	missingTeam := public.NewTeamID()
	gotMissingTeam, err := cli.GetTeamLifecycleState(ctx, missingTeam)
	okResult(t, err)
	if gotMissingTeam.Found || gotMissingTeam.TeamID != missingTeam || gotMissingTeam.Status != "" {
		t.Fatalf("unexpected missing team snapshot: %+v", gotMissingTeam)
	}
}
