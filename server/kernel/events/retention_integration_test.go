package events_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

func TestRetentionPurgePostgres18RoleIsolation(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			return db.MigrateUp(migCtx, cfg, migrations.FS)
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-90 * 24 * time.Hour)
	expiredAtA := cutoff.Add(-2 * time.Hour)
	expiredAtB := cutoff.Add(-time.Hour)
	freshAt := cutoff.Add(time.Hour)

	evtOldA := uuid.NewV7()
	evtOldB := uuid.NewV7()
	evtFresh := uuid.NewV7()

	err := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, eErr := raw.UnwrapGlobalTx(tx).Exec(
			txCtx,
			`INSERT INTO public.sys_event_inbox (consumer_name, event_id, processed_at)
			 VALUES ('consumer.alpha', $1, $2), ('consumer.beta', $3, $4), ('consumer.alpha', $5, $6)`,
			evtOldA, expiredAtA, evtOldB, expiredAtB, evtFresh, freshAt,
		)
		return eErr
	})
	if err != nil {
		t.Fatalf("seed sys_event_inbox: %v", err)
	}

	// 1. Non-worker roles (role_app_tenant, role_admin_ro, role_admin_rw, role_system_ro) must be denied DELETE on sys_event_inbox.
	for _, tc := range []struct {
		name string
		dsn  string
	}{
		{name: dbtest.RoleAppTenant, dsn: td.App},
		{name: dbtest.RoleAdminRO, dsn: td.AdminRO},
		{name: dbtest.RoleAdminRW, dsn: td.AdminRW},
	} {
		conn, connErr := pgx.Connect(ctx, tc.dsn)
		if connErr != nil {
			t.Fatalf("connect %s: %v", tc.name, connErr)
		}
		_, delErr := conn.Exec(ctx, `DELETE FROM public.sys_event_inbox WHERE event_id = $1`, evtOldA)
		_ = conn.Close(ctx)
		dbtest.AssertSQLState(t, delErr, pgerrcode.InsufficientPrivilege)
	}

	bareWorkerConn, err := pgx.Connect(ctx, td.Worker)
	if err != nil {
		t.Fatalf("connect bare role_worker: %v", err)
	}
	t.Cleanup(func() { _ = bareWorkerConn.Close(context.WithoutCancel(ctx)) })

	sysTx, err := bareWorkerConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin role_system_ro probe tx: %v", err)
	}
	if _, roleErr := sysTx.Exec(ctx, `SET LOCAL ROLE role_system_ro`); roleErr != nil {
		_ = sysTx.Rollback(ctx)
		t.Fatalf("SET LOCAL ROLE role_system_ro: %v", roleErr)
	}
	_, sysDelErr := sysTx.Exec(ctx, `DELETE FROM public.sys_event_inbox WHERE event_id = $1`, evtOldA)
	_ = sysTx.Rollback(ctx)
	dbtest.AssertSQLState(t, sysDelErr, pgerrcode.InsufficientPrivilege)

	// 2. PurgeEventInboxBatch as role_worker in WithinGlobalTx deletes expired rows in bounded batches
	//    while preserving rows at or after cutoff.
	deletedBatch1, err := events.PurgeEventInboxBatch(ctx, pools.Worker, cutoff, 1)
	if err != nil || deletedBatch1 != 1 {
		t.Fatalf("PurgeEventInboxBatch(limit=1) = (%d, %v), want (1, nil)", deletedBatch1, err)
	}
	deletedBatch2, err := events.PurgeEventInboxBatch(ctx, pools.Worker, cutoff, 10)
	if err != nil || deletedBatch2 != 1 {
		t.Fatalf("PurgeEventInboxBatch(limit=10) = (%d, %v), want (1, nil)", deletedBatch2, err)
	}
	deletedAgain, err := events.PurgeEventInboxBatch(ctx, pools.Worker, cutoff, 10)
	if err != nil || deletedAgain != 0 {
		t.Fatalf("third PurgeEventInboxBatch = (%d, %v), want (0, nil)", deletedAgain, err)
	}

	var remainingInbox int
	if cntErr := bareWorkerConn.QueryRow(ctx, `SELECT count(*) FROM public.sys_event_inbox`).Scan(&remainingInbox); cntErr != nil {
		t.Fatalf("count remaining sys_event_inbox: %v", cntErr)
	}
	if remainingInbox != 1 {
		t.Fatalf("remaining sys_event_inbox = %d, want 1 (fresh row preserved)", remainingInbox)
	}
}

func startEventsTemplateCluster(t *testing.T) *dbtest.TemplateCluster {
	t.Helper()
	return dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			if err := db.MigrateUp(migCtx, cfg, migrations.FS); err != nil {
				return err
			}
			return jobs.MigrateWithConfig(migCtx, cfg, jobs.MigrateOptions{
				WorkerRoles:   []string{dbtest.RoleWorker},
				EnqueuerRoles: []string{dbtest.RoleAppTenant, dbtest.RoleAdminRW},
				ReadOnlyRoles: []string{dbtest.RoleAdminRO},
			})
		},
	})
}

func TestRelayWorkerRollingUpgradeSkewPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := startEventsTemplateCluster(t)
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	enq, err := jobs.NewEnqueuer(pools.Worker)
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}

	// Build vN+1 subscriber registry with BOTH txSub and effSub.
	var (
		txHits  atomic.Int32
		effHits atomic.Int32
	)
	regV2 := events.NewSubscriberRegistry()
	regV2.Register(events.Subscriber{
		Name:       "sub.tx",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler: events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error {
			txHits.Add(1)
			return nil
		}),
	})
	regV2.Register(events.Subscriber{
		Name:       "sub.eff",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler: events.EffectHandler(func(context.Context, events.StoredEvent) error {
			effHits.Add(1)
			return nil
		}),
	})

	// Build older vN subscriber registry knowing ONLY sub.tx (missing sub.eff).
	regV1 := events.NewSubscriberRegistry()
	var v1TxHits atomic.Int32
	regV1.Register(events.Subscriber{
		Name:       "sub.tx",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler: events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error {
			v1TxHits.Add(1)
			return nil
		}),
	})

	// Publish from vN+1 API topology.
	pubV2 := events.NewTxPublisher(enq, events.WithPublisherTopology(regV2, nil))
	tenantID := uuid.NewV7()
	eventID := uuid.NewV7()
	if pubErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return pubV2.PublishTx(txCtx, tx, events.Envelope{
			ID:       eventID,
			Source:   "memoh.iam",
			Type:     "iam.tenant.created.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"tenant": tenantID.String()},
		})
	}); pubErr != nil {
		t.Fatalf("PublishTx(vN+1): %v", pubErr)
	}

	// Run vN worker first: it claims the outbox job, detects missing sub.eff, and snoozes into scheduled state.
	var (
		snoozedOnce sync.Once
		snoozedCh   = make(chan struct{})
	)
	v1JobReg := jobs.NewRegistry()
	v1Relay := events.NewRelayWorker(pools.Worker, enq, regV1, events.WithRelaySkewSnooze(10*time.Minute, 10))
	v1JobReg.DefineQueueWithConfig(events.QueueEventRelay, jobs.QueueConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
		FetchCooldown:     5 * time.Millisecond,
	})
	jobs.RegisterTask(v1JobReg, jobs.TaskSpec[events.OutboxEventJobArgs]{
		Timeout:  v1Relay.Timeout(),
		Recovery: jobs.Recovery{Kind: jobs.RecoveryOnDiscard},
		Handle: func(jobCtx context.Context, job jobs.Job[events.OutboxEventJobArgs]) error {
			hErr := v1Relay.Handle(jobCtx, job)
			if jobs.IsSnooze(hErr) {
				snoozedOnce.Do(func() { close(snoozedCh) })
			}
			return hErr
		},
		OnDiscard: v1Relay.OnDiscard,
	})
	workerCfg := jobs.DefaultWorkerConfig()
	workerCfg.FetchPollInterval = 20 * time.Millisecond
	workerCfg.FetchCooldown = 5 * time.Millisecond
	workerCfg.DrainTimeout = 5 * time.Second
	workerCfg.LeaderElectionDisabled = true

	v1Client, err := jobs.NewWorkerClient(pools.Worker, v1JobReg, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(vN): %v", err)
	}
	if startErr := v1Client.Start(ctx); startErr != nil {
		t.Fatalf("v1Client.Start: %v", startErr)
	}
	select {
	case <-snoozedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for vN RelayWorker to snooze skewed outbox job")
	}
	if idleErr := v1Client.WaitUntilIdle(ctx, 10*time.Second); idleErr != nil {
		t.Fatalf("v1Client.WaitUntilIdle: %v", idleErr)
	}
	stopV1, cancelV1 := context.WithTimeout(ctx, 10*time.Second)
	defer cancelV1()
	if stopErr := v1Client.Stop(stopV1); stopErr != nil {
		t.Fatalf("v1Client.Stop: %v", stopErr)
	}

	if v1TxHits.Load() != 0 {
		t.Fatalf("vN worker must not inline sub.tx while sub.eff is missing, got %d hits", v1TxHits.Load())
	}
	var outboxState string
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT state::text FROM public.river_job WHERE kind = $1`,
		events.OutboxEventJobKind,
	).Scan(&outboxState); err != nil {
		t.Fatalf("query snoozed outbox job state: %v", err)
	}
	if outboxState != string(jobs.JobStateScheduled) {
		t.Fatalf("outbox state after vN snooze = %q, want scheduled (never completed/dropped)", outboxState)
	}

	// Make the snoozed job immediately eligible (simulating snooze timer elapsed) and start vN+1 worker.
	if _, err = pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job SET state = 'available', scheduled_at = now() WHERE kind = $1`,
		events.OutboxEventJobKind,
	); err != nil {
		t.Fatalf("make snoozed job available: %v", err)
	}

	v2JobReg := jobs.NewRegistry()
	events.RegisterRelayTask(v2JobReg, jobs.Queue{}, pools.Worker, enq, regV2)
	events.RegisterDeliverTask(v2JobReg, jobs.Queue{}, pools.Worker, regV2)
	v2Client, err := jobs.NewWorkerClient(pools.Worker, v2JobReg, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(vN+1): %v", err)
	}
	if err = v2Client.Start(ctx); err != nil {
		t.Fatalf("v2Client.Start: %v", err)
	}
	defer func() {
		stopV2, cancelV2 := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelV2()
		_ = v2Client.Stop(stopV2)
	}()
	if err = v2Client.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("v2Client.WaitUntilIdle: %v", err)
	}

	if txHits.Load() != 1 || effHits.Load() != 1 {
		t.Fatalf("vN+1 deliveries = (tx=%d, eff=%d), want (1, 1)", txHits.Load(), effHits.Load())
	}
	var inboxCount int
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT count(*) FROM public.sys_event_inbox WHERE event_id = $1`,
		eventID,
	).Scan(&inboxCount); err != nil || inboxCount != 2 {
		t.Fatalf("sys_event_inbox rows for event_id = (%d, %v), want (2, nil)", inboxCount, err)
	}
}

func TestRelayWorkerRemovalAndRollbackDeliverLiveSubscriberPG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := startEventsTemplateCluster(t)
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	enq, err := jobs.NewEnqueuer(pools.Worker)
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}

	// Older/rolled-back publishing topology expected both sub.live and sub.removed.
	regPub := events.NewSubscriberRegistry()
	regPub.Register(events.Subscriber{
		Name:       "sub.live",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler:    events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error { return nil }),
	})
	regPub.Register(events.Subscriber{
		Name:       "sub.removed",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
	})

	// Active cluster only runs sub.live (sub.removed was intentionally deleted or rolled back).
	var liveHits atomic.Int32
	regActive := events.NewSubscriberRegistry()
	regActive.Register(events.Subscriber{
		Name:       "sub.live",
		EventTypes: []string{"iam.tenant.created.v1"},
		Handler: events.TxHandler(func(context.Context, db.Tx, events.StoredEvent) error {
			liveHits.Add(1)
			return nil
		}),
	})

	pub := events.NewTxPublisher(enq, events.WithPublisherTopology(regPub, nil))
	tenantID := uuid.NewV7()
	eventID := uuid.NewV7()
	if pubErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return pub.PublishTx(txCtx, tx, events.Envelope{
			ID:       eventID,
			Source:   "memoh.iam",
			Type:     "iam.tenant.created.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"tenant": tenantID.String()},
		})
	}); pubErr != nil {
		t.Fatalf("PublishTx: %v", pubErr)
	}

	// Pre-advance snoozes to maxSkewSnoozes and cap MaxAttempts=2 so the worker exercises both
	// exhausted-skew partial fanout and idempotent deduplication across outbox retries deterministically.
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job
		 SET max_attempts = 2,
		     metadata = metadata || jsonb_build_object('snoozes', 2)
		 WHERE kind = $1`,
		events.OutboxEventJobKind,
	); execErr != nil {
		t.Fatalf("seed exhausted skew snoozes: %v", execErr)
	}

	var outboxDiscards atomic.Int32
	jobReg := jobs.NewRegistry()
	relay := events.NewRelayWorker(pools.Worker, enq, regActive, events.WithRelaySkewSnooze(10*time.Millisecond, 2))
	jobReg.DefineQueueWithConfig(events.QueueEventRelay, jobs.QueueConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
		FetchCooldown:     5 * time.Millisecond,
	})
	jobs.RegisterTask(jobReg, jobs.TaskSpec[events.OutboxEventJobArgs]{
		Timeout:  relay.Timeout(),
		Recovery: jobs.Recovery{Kind: jobs.RecoveryOnDiscard},
		Handle:   relay.Handle,
		NextRetry: func(jobs.Job[events.OutboxEventJobArgs]) time.Time {
			return time.Now().UTC().Add(10 * time.Millisecond)
		},
		OnDiscard: func(dCtx context.Context, j jobs.Job[events.OutboxEventJobArgs], lastErr error) error {
			outboxDiscards.Add(1)
			return relay.OnDiscard(dCtx, j, lastErr)
		},
	})
	events.RegisterDeliverTask(jobReg, jobs.Queue{}, pools.Worker, regActive)

	workerCfg := jobs.DefaultWorkerConfig()
	workerCfg.FetchPollInterval = 20 * time.Millisecond
	workerCfg.FetchCooldown = 5 * time.Millisecond
	workerCfg.DrainTimeout = 5 * time.Second
	workerCfg.LeaderElectionDisabled = true

	client, err := jobs.NewWorkerClient(pools.Worker, jobReg, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}
	if err = client.Start(ctx); err != nil {
		t.Fatalf("client.Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	}()

	// Attempt 1 fans out sub.live and moves outbox to retryable; deliver job executes sub.live once.
	if err = client.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("WaitUntilIdle #1: %v", err)
	}
	// Make outbox attempt 2 immediately available so outbox finishes its retry budget and discards cleanly.
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job SET state = 'available', scheduled_at = now() WHERE kind = $1 AND state = 'retryable'`,
		events.OutboxEventJobKind,
	); execErr != nil {
		t.Fatalf("wake outbox retry attempt: %v", execErr)
	}
	if err = client.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("WaitUntilIdle #2: %v", err)
	}

	if liveHits.Load() != 1 {
		t.Fatalf("live subscriber executions = %d, want exact 1 (never starved, never duplicated)", liveHits.Load())
	}
	if outboxDiscards.Load() != 1 {
		t.Fatalf("outbox OnDiscard count = %d, want 1", outboxDiscards.Load())
	}
	var deliverRows int
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT count(*) FROM public.river_job WHERE kind = $1`,
		events.DeliverEventJobKind,
	).Scan(&deliverRows); err != nil || deliverRows != 1 {
		t.Fatalf("DeliverEventJobArgs rows = (%d, %v), want (1, nil)", deliverRows, err)
	}
	var inboxRows int
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT count(*) FROM public.sys_event_inbox WHERE event_id = $1 AND consumer_name = 'sub.live'`,
		eventID,
	).Scan(&inboxRows); err != nil || inboxRows != 1 {
		t.Fatalf("sys_event_inbox rows for sub.live = (%d, %v), want (1, nil)", inboxRows, err)
	}
}
