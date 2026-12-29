package bootstrap_test

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestAgentWorkerDefaultScheduleAuthorizerChecksIAMMembership(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	ctx := t.Context()
	cache := redistest.Connect(t).NewClient(t)
	testDB := ossBootstrapCluster.NewDatabase(t)
	mig := db.DefaultMigrateConfig()
	mig.DSN = config.NewSecret(testDB.Migrator)
	if err := db.MigrateUp(ctx, mig, migrations.FS); err != nil {
		t.Fatal(err)
	}
	cfg := bootstrap.DefaultAgentWorkerConfig()
	cfg.Env = "test"
	cfg.AgentWorker.FetchPollInterval = 50 * time.Millisecond
	cfg.AgentWorker.FetchCooldown = 5 * time.Millisecond
	if err := jobs.MigrateWithConfig(ctx, mig, cfg.AgentWorker.WakeupConfig().RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatal(err)
	}
	pools := testDB.OpenRolePools(t)

	workerAsm, err := bootstrap.AssembleAgentWorker(cfg, bootstrap.AgentWorkerDeps{
		Pool:  pools.Worker,
		Redis: cache,
	})
	if err != nil {
		t.Fatalf("AssembleAgentWorker: %v", err)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })

	// Verify the schedule queue and isolated tickers are registered automatically.
	reg := workerAsm.AgentSession.BuildWakeupRegistry()
	if _, ok := reg.QueueConfigs()["agentcore_schedule"]; !ok {
		t.Fatalf("expected agentcore_schedule queue in wakeup registry, got %+v", reg.QueueConfigs())
	}

	drain, err := workerAsm.Start(ctx)
	if err != nil {
		t.Fatalf("workerAsm.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = drain.Wait(stopCtx)
	})

	admin, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.WithoutCancel(ctx)) })

	tenantID, activeUser, removedUser, convActive, convRemoved := uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO public.iam_users (id, email, email_normalized, display_name, handle, status) VALUES ($1, 'a@example.com', 'a@example.com', 'Active', 'sched_active', 'ACTIVE')`, []any{activeUser}},
		{`INSERT INTO public.iam_users (id, email, email_normalized, display_name, handle, status) VALUES ($1, 'b@example.com', 'b@example.com', 'Removed', 'sched_removed', 'ACTIVE')`, []any{removedUser}},
		{`INSERT INTO public.iam_tenants (id, slug, display_name, created_by, status) VALUES ($1, 'sched-auth-test', 'Sched Auth Test', $2, 'ACTIVE')`, []any{tenantID, activeUser}},
		{`INSERT INTO public.iam_tenant_members (tenant_id, user_id, role) VALUES ($1, $2, 'OWNER')`, []any{tenantID, activeUser}},
	} {
		if _, execErr := admin.Exec(ctx, q.sql, q.args...); execErr != nil {
			t.Fatalf("seed IAM (%s): %v", q.sql, execErr)
		}
	}

	queue, err := jobs.NewEnqueuer(pools.App, jobs.WithSchema(cfg.AgentWorker.WakeupRiverSchema))
	if err != nil {
		t.Fatal(err)
	}
	apiMod := agentsession.New(cfg.LLMRequests, agentsession.Dependencies{
		Pool:           pools.App,
		Redis:          cache,
		WakeupEnqueuer: queue,
	})
	t.Cleanup(func() { _ = apiMod.Close() })

	// Seed two sessions owned by activeUser and removedUser, and create one due schedule for each.
	seedSchedule := func(owner, conv uuid.UUID) string {
		t.Helper()
		ac := authctxtest.Customer(owner, tenantID, public.PermChatUse)
		srv := rpckittest.NewEdgeServer(t, apiMod.RegisterPublic, rpckittest.WithStaticAuth(ac))
		client := agentsessionv1connect.NewAgentScheduleServiceClient(srv.ConnectClient())
		// Create minimal session row via API-compatible deterministic session ID.
		sessionUUID := deterministicSessionUUID(t, tenantID, owner, conv)
		if _, execErr := admin.Exec(ctx, `INSERT INTO public.agent_sessions (id, tenant_id, actor_id, conversation_id) VALUES ($1, $2, $3, $4)`,
			sessionUUID, tenantID, owner, conv); execErr != nil {
			t.Fatalf("seed session: %v", execErr)
		}
		resp, createErr := client.ChangeSchedule(ctx, &v1.ChangeScheduleRequest{
			RequestId:      uuid.NewV7().String(),
			ConversationId: conv.String(),
			Action: &v1.ChangeScheduleRequest_Create{Create: &v1.ScheduleCreate{
				Description: "membership check",
				Message:     "hello scheduled",
				Trigger:     &v1.ScheduleTrigger{Rule: &v1.ScheduleTrigger_DelaySeconds{DelaySeconds: 1}},
			}},
		})
		if createErr != nil {
			t.Fatalf("ChangeSchedule: %v", createErr)
		}
		return resp.GetSchedule().GetScheduleId()
	}

	activeSchedID := seedSchedule(activeUser, convActive)
	removedSchedID := seedSchedule(removedUser, convRemoved)

	// Wait until the active member's one-shot schedule has been fired (retired from sys_dynamic_schedules).
	deadline := time.Now().Add(15 * time.Second)
	for {
		var activeCount, removedCount int
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM public.sys_dynamic_schedules WHERE id = $1`, activeSchedID).Scan(&activeCount); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM public.sys_dynamic_schedules WHERE id = $1`, removedSchedID).Scan(&removedCount); err != nil {
			t.Fatal(err)
		}
		if activeCount == 0 {
			if removedCount != 1 {
				t.Fatalf("non-member schedule was unexpectedly fired (count=%d)", removedCount)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for active member schedule %s to fire (active=%d removed=%d)", activeSchedID, activeCount, removedCount)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func deterministicSessionUUID(t *testing.T, tenantID, actorID, conversationID uuid.UUID) uuid.UUID {
	t.Helper()
	// Mirror turncontrol.SessionID derivation for test session seeding.
	var data [48]byte
	copy(data[0:16], tenantID[:])
	copy(data[16:32], actorID[:])
	copy(data[32:48], conversationID[:])
	digest := sha256.Sum256(data[:])
	id := uuid.UUID(digest[:16])
	id[6] = id[6]&0x0f | 0x80
	id[8] = id[8]&0x3f | 0x80
	return id
}
