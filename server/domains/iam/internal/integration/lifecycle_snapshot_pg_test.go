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
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestHeadlessLifecycleSnapshotsOnTenantRolePostgres(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	pools := ossIAMCluster.NewDatabase(t).OpenRolePools(t)
	tenantPool, adminWriter := pools.App, pools.AdminRW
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
	_, unauthTenantErr := rawClient.GetTenantLifecycleState(callCtx, &iamauthzv1.GetTenantLifecycleStateRequest{
		TenantId: public.NewTenantID().String(),
	})
	rpckittest.RequireCode(t, unauthTenantErr, connect.CodeUnauthenticated, "")
	_, unauthUserErr := rawClient.GetUserLifecycleState(callCtx, &iamauthzv1.GetUserLifecycleStateRequest{
		UserId: public.NewUserID().String(),
	})
	rpckittest.RequireCode(t, unauthUserErr, connect.CodeUnauthenticated, "")

	// Build authenticated internal ConnectRPC client over :19090.
	cliCfg := rpckit.DefaultClientConfig(internalSrv.URL())
	cliCfg.SharedSecret = secret
	conn := rpckit.NewClientWithInterceptors(
		rpckit.NewHTTPClient(cliCfg),
		cliCfg.BaseURL,
		[]connect.ClientInterceptor{rpckit.NewClientInterceptor(cliCfg)},
	)
	cli := iamauthzv1connect.NewAuthzServiceClient(conn)

	// Seed user and tenant through the store under role_app_tenant RLS.
	st := store.New()
	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	okResult(t, tenantPool.WithinTenantTx(ctx, tenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		email := "headless-" + uuid.NewV7().String() + "@example.test"
		if _, uErr := st.InsertUser(txCtx, tx, public.User{
			ID:          userID,
			Email:       email,
			DisplayName: "Headless Snapshot User",
			Handle:      "headless-snap",
			Status:      public.UserActive,
			Locale:      "en-US",
			CreatedAt:   fixedNow.Add(-time.Hour),
		}); uErr != nil {
			return uErr
		}
		if _, tErr := st.InsertTenant(txCtx, tx, public.Tenant{
			ID:          tenantID,
			Slug:        "headless-" + uuid.NewV4().String()[:8],
			DisplayName: "Headless Tenant",
			CreatedBy:   userID,
			Status:      public.TenantActive,
			CreatedAt:   fixedNow.Add(-time.Hour),
		}); tErr != nil {
			return tErr
		}
		return nil
	}))

	// 1. Active user & active tenant snapshots (verified across both :19090 RPC and in-process Module LifecycleReader).
	gotUser, err := cli.GetUserLifecycleState(ctx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: userID.String()})
	okResult(t, err)
	if !gotUser.GetFound() || gotUser.GetUserId() != userID.String() || gotUser.GetStatus() != string(public.UserActive) ||
		gotUser.GetSuspendedAt() != nil || !gotUser.GetResolvedAt().AsTime().Equal(fixedNow) {
		t.Fatalf("unexpected active user snapshot: %+v", gotUser)
	}
	inProcUser, err := mod.GetUserLifecycleState(ctx, userID)
	okResult(t, err)
	if !inProcUser.Found || inProcUser.UserID != userID || string(inProcUser.Status) != gotUser.GetStatus() ||
		inProcUser.IsSuspended() || !inProcUser.ResolvedAt.Equal(gotUser.GetResolvedAt().AsTime()) {
		t.Fatalf("in-process Module.GetUserLifecycleState mismatch: inProc=%+v rpc=%+v", inProcUser, gotUser)
	}
	gotTenant, err := cli.GetTenantLifecycleState(ctx, &iamauthzv1.GetTenantLifecycleStateRequest{TenantId: tenantID.String()})
	okResult(t, err)
	if !gotTenant.GetFound() || gotTenant.GetTenantId() != tenantID.String() || gotTenant.GetStatus() != string(public.TenantActive) ||
		gotTenant.GetSuspended() || gotTenant.GetSuspendedAt() != nil || gotTenant.GetDeleteAfter() != nil || !gotTenant.GetResolvedAt().AsTime().Equal(fixedNow) {
		t.Fatalf("unexpected active tenant snapshot: %+v", gotTenant)
	}
	inProcTenant, err := mod.GetTenantLifecycleState(ctx, tenantID)
	okResult(t, err)
	if !inProcTenant.Found || inProcTenant.TenantID != tenantID || string(inProcTenant.Status) != gotTenant.GetStatus() ||
		inProcTenant.Suspended != gotTenant.GetSuspended() || !inProcTenant.ResolvedAt.Equal(gotTenant.GetResolvedAt().AsTime()) {
		t.Fatalf("in-process Module.GetTenantLifecycleState mismatch: inProc=%+v rpc=%+v", inProcTenant, gotTenant)
	}

	// 2. Suspend user & suspend tenant via HostAdminAdapter on role_admin_rw, and schedule tenant deletion.
	suspAt := fixedNow.Add(-10 * time.Minute)
	delAfter := fixedNow.Add(7 * 24 * time.Hour)
	okResult(t, adminWriter.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if _, _, sErr := mod.HostAdminAdapter().SuspendUserTx(txCtx, tx, userID, suspAt); sErr != nil {
			return sErr
		}
		if _, _, sErr := mod.HostAdminAdapter().SuspendTenantTx(txCtx, tx, tenantID, suspAt); sErr != nil {
			return sErr
		}
		return nil
	}))
	okResult(t, tenantPool.WithinTenantTx(ctx, tenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		_, dErr := st.UpdateTenantStatus(txCtx, tx, tenantID, public.TenantPendingDeletion, &delAfter, fixedNow)
		return dErr
	}))

	gotSuspUser, err := cli.GetUserLifecycleState(ctx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: userID.String()})
	okResult(t, err)
	if !gotSuspUser.GetFound() || gotSuspUser.GetStatus() != string(public.UserSuspended) ||
		gotSuspUser.GetSuspendedAt() == nil || !gotSuspUser.GetSuspendedAt().AsTime().Equal(suspAt) {
		t.Fatalf("unexpected suspended user snapshot: %+v", gotSuspUser)
	}
	gotSuspTenant, err := cli.GetTenantLifecycleState(ctx, &iamauthzv1.GetTenantLifecycleStateRequest{TenantId: tenantID.String()})
	okResult(t, err)
	if !gotSuspTenant.GetFound() || gotSuspTenant.GetStatus() != string(public.TenantPendingDeletion) || !gotSuspTenant.GetSuspended() ||
		gotSuspTenant.GetSuspendedAt() == nil || !gotSuspTenant.GetSuspendedAt().AsTime().Equal(suspAt) ||
		gotSuspTenant.GetDeleteAfter() == nil || !gotSuspTenant.GetDeleteAfter().AsTime().Equal(delAfter) {
		t.Fatalf("unexpected pending-deletion suspended tenant snapshot: %+v", gotSuspTenant)
	}

	// 3. Purged DELETED tenant tombstone remains readable by role_app_tenant via forced-RLS SingleTenantRead.
	okResult(t, tenantPool.WithinTenantTx(ctx, tenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		_, dErr := st.UpdateTenantStatus(txCtx, tx, tenantID, public.TenantDeleted, nil, fixedNow)
		return dErr
	}))
	gotDeletedTenant, err := cli.GetTenantLifecycleState(ctx, &iamauthzv1.GetTenantLifecycleStateRequest{TenantId: tenantID.String()})
	okResult(t, err)
	if !gotDeletedTenant.GetFound() || gotDeletedTenant.GetStatus() != string(public.TenantDeleted) || gotDeletedTenant.GetDeleteAfter() != nil {
		t.Fatalf("unexpected deleted tenant snapshot: %+v", gotDeletedTenant)
	}

	// 4. Unknown user & tenant return Found=false without error.
	missingUser := public.NewUserID()
	gotMissingUser, err := cli.GetUserLifecycleState(ctx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: missingUser.String()})
	okResult(t, err)
	if gotMissingUser.GetFound() || gotMissingUser.GetUserId() != missingUser.String() || gotMissingUser.GetStatus() != "" {
		t.Fatalf("unexpected missing user snapshot: %+v", gotMissingUser)
	}
	missingTenant := public.NewTenantID()
	gotMissingTenant, err := cli.GetTenantLifecycleState(ctx, &iamauthzv1.GetTenantLifecycleStateRequest{TenantId: missingTenant.String()})
	okResult(t, err)
	if gotMissingTenant.GetFound() || gotMissingTenant.GetTenantId() != missingTenant.String() || gotMissingTenant.GetStatus() != "" {
		t.Fatalf("unexpected missing tenant snapshot: %+v", gotMissingTenant)
	}
}
