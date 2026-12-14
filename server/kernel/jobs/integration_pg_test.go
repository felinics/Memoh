package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type (
	pgScopedJobArgs struct {
		Key    string `json:"key"`
		TeamID string `json:"team_id"`
		UserID string `json:"user_id"`
	}

	pgUniqueJobArgs struct {
		Key string `json:"key"`
	}

	pgPoisonPillArgs struct {
		Key string `json:"key"`
	}

	pgBackoffJobArgs struct {
		Key string `json:"key"`
	}

	pgSnoozeJobArgs struct {
		Key string `json:"key"`
	}

	pgCancelDiscardArgs struct {
		Tag string `json:"tag"`
	}

	pgErrorDiscardArgs struct {
		Tag string `json:"tag"`
	}

	pgPanicJobArgs struct {
		Tag string `json:"tag"`
	}

	syncLogBuffer struct {
		mu  sync.Mutex
		buf bytes.Buffer
	}
)

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (pgScopedJobArgs) Kind() string     { return "test.pg_scoped" }
func (pgUniqueJobArgs) Kind() string     { return "test.pg_unique" }
func (pgPoisonPillArgs) Kind() string    { return "test.pg_poison_pill" }
func (pgBackoffJobArgs) Kind() string    { return "test.pg_backoff" }
func (pgSnoozeJobArgs) Kind() string     { return "test.pg_snooze" }
func (pgCancelDiscardArgs) Kind() string { return "test.pg_cancel_discard" }
func (pgErrorDiscardArgs) Kind() string  { return "test.pg_error_discard" }
func (pgPanicJobArgs) Kind() string      { return "test.pg_panic" }

func (pgScopedJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 2}
}

func (a pgScopedJobArgs) LogScope() (string, string) {
	return a.TeamID, a.UserID
}

func (pgUniqueJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       QueueDefault,
		MaxAttempts: 3,
		Unique:      &UniqueOpts{ByArgs: true},
	}
}

func (pgPoisonPillArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       QueueDefault,
		MaxAttempts: 1,
		Unique: &UniqueOpts{
			ByArgs:   true,
			ByPeriod: time.Hour,
			ByState: []JobState{
				JobStateAvailable,
				JobStatePending,
				JobStateRunning,
				JobStateRetryable,
				JobStateScheduled,
				JobStateDiscarded,
			},
		},
	}
}

func (pgBackoffJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 3}
}

func (pgSnoozeJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 2}
}

func (pgCancelDiscardArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 3}
}

func (pgErrorDiscardArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 2}
}

func (pgPanicJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 2}
}

//go:noinline
func triggerPG18BusinessPanic() {
	panic("pg18 final attempt panic boom")
}

func TestMultiSchemaIsolationAndLeastPrivilegeRolesPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	const agentSchema = "agent_core"
	const noGrantsSchema = "no_grants_jobs"

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			if err := MigrateWithConfig(migCtx, cfg, MigrateOptions{
				Schema:        defaultSchemaName,
				LockNamespace: "test.migrate.river",
				WorkerRoles:   []string{"role_worker"},
				EnqueuerRoles: []string{"role_app_tenant"},
				ReadOnlyRoles: []string{"role_admin_ro"},
			}); err != nil {
				return err
			}
			if err := MigrateWithConfig(migCtx, cfg, MigrateOptions{
				Schema:        agentSchema,
				LockNamespace: "test.migrate.river",
				WorkerRoles:   []string{"role_worker"},
				EnqueuerRoles: []string{"role_app_tenant"},
				ReadOnlyRoles: []string{"role_admin_ro"},
			}); err != nil {
				return err
			}
			return MigrateWithConfig(migCtx, cfg, MigrateOptions{
				Schema:        noGrantsSchema,
				LockNamespace: "test.migrate.river",
			})
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	// 1. Concurrent/repeated MigrateWithConfig is idempotent and deadlock-free under PostgreSQL
	// advisory locking on both an already-migrated schema and a fresh unmigrated schema.
	const freshConcurrentSchema = "fresh_concurrent_jobs"
	migCfg := db.DefaultMigrateConfig()
	migCfg.DSN = config.NewSecret(td.Migrator)
	for _, targetSchema := range []string{agentSchema, freshConcurrentSchema} {
		migCtx, migCancel := context.WithTimeout(ctx, 15*time.Second)
		var migWG sync.WaitGroup
		migErrs := make([]error, 4)
		for i := range 4 {
			migWG.Go(func() {
				migErrs[i] = MigrateWithConfig(migCtx, migCfg, MigrateOptions{
					Schema:        targetSchema,
					LockNamespace: "test.migrate.river",
					WorkerRoles:   []string{"role_worker"},
					EnqueuerRoles: []string{"role_app_tenant"},
					ReadOnlyRoles: []string{"role_admin_ro"},
				})
			})
		}
		migWG.Wait()
		migCancel()
		for i, mErr := range migErrs {
			if mErr != nil {
				t.Fatalf("concurrent MigrateWithConfig(%s)[%d] failed: %v", targetSchema, i, mErr)
			}
		}
	}

	// 2. Verify river_migration is SELECT-only for all 3 role tiers.
	for _, tc := range []struct {
		name string
		dsn  string
	}{
		{"role_worker", td.Worker},
		{"role_app_tenant", td.App},
		{"role_admin_ro", td.AdminRO},
	} {
		conn, cErr := pgx.Connect(ctx, tc.dsn)
		if cErr != nil {
			t.Fatalf("connect %s: %v", tc.name, cErr)
		}
		var count int
		if qErr := conn.QueryRow(ctx, `SELECT count(*) FROM agent_core.river_migration`).Scan(&count); qErr != nil || count == 0 {
			_ = conn.Close(context.WithoutCancel(ctx))
			t.Fatalf("%s SELECT agent_core.river_migration = (%d, %v), want >0", tc.name, count, qErr)
		}
		_, insErr := conn.Exec(ctx, `INSERT INTO agent_core.river_migration (line, version) VALUES ('evil', 999999)`)
		dbtest.AssertSQLState(t, insErr, pgerrcode.InsufficientPrivilege)
		_, delErr := conn.Exec(ctx, `DELETE FROM agent_core.river_migration`)
		dbtest.AssertSQLState(t, delErr, pgerrcode.InsufficientPrivilege)
		_ = conn.Close(context.WithoutCancel(ctx))
	}

	// 3. Verify EnqueuerRoles least privilege on agent_core and zero cross-talk with public.
	agentEnq, err := NewEnqueuer(pools.App, WithSchema(agentSchema))
	if err != nil {
		t.Fatalf("NewEnqueuer(agent_core): %v", err)
	}
	publicEnq, err := NewEnqueuer(pools.App)
	if err != nil {
		t.Fatalf("NewEnqueuer(public): %v", err)
	}
	agentRes, err := agentEnq.Insert(ctx, pgUniqueJobArgs{Key: "shared-key"}, nil)
	if err != nil || agentRes.JobID <= 0 || agentRes.Deduplicated {
		t.Fatalf("agent Insert = (%+v, %v)", agentRes, err)
	}
	publicRes, err := publicEnq.Insert(ctx, pgUniqueJobArgs{Key: "shared-key"}, nil)
	if err != nil || publicRes.JobID <= 0 || publicRes.Deduplicated {
		t.Fatalf("public Insert with same key must be isolated from agent_core: (%+v, %v)", publicRes, err)
	}

	appConn, err := pgx.Connect(ctx, td.App)
	if err != nil {
		t.Fatalf("connect role_app_tenant: %v", err)
	}
	t.Cleanup(func() { _ = appConn.Close(context.WithoutCancel(ctx)) })
	_, appDelErr := appConn.Exec(ctx, `DELETE FROM agent_core.river_job WHERE id = $1`, agentRes.JobID)
	dbtest.AssertSQLState(t, appDelErr, pgerrcode.InsufficientPrivilege)
	_, appLeaderErr := appConn.Exec(ctx, `SELECT count(*) FROM agent_core.river_leader`)
	dbtest.AssertSQLState(t, appLeaderErr, pgerrcode.InsufficientPrivilege)
	_, appQueueErr := appConn.Exec(ctx, `SELECT count(*) FROM agent_core.river_queue`)
	dbtest.AssertSQLState(t, appQueueErr, pgerrcode.InsufficientPrivilege)

	// 4. Verify ReadOnlyRoles and noGrantsSchema isolation.
	roConn, err := pgx.Connect(ctx, td.AdminRO)
	if err != nil {
		t.Fatalf("connect role_admin_ro: %v", err)
	}
	t.Cleanup(func() { _ = roConn.Close(context.WithoutCancel(ctx)) })
	var roCount int
	if qErr := roConn.QueryRow(ctx, `SELECT count(*) FROM agent_core.river_job`).Scan(&roCount); qErr != nil || roCount != 1 {
		t.Fatalf("role_admin_ro SELECT agent_core.river_job = (%d, %v), want 1", roCount, qErr)
	}
	_, roUpdErr := roConn.Exec(ctx, `UPDATE agent_core.river_job SET priority = 4 WHERE id = $1`, agentRes.JobID)
	dbtest.AssertSQLState(t, roUpdErr, pgerrcode.InsufficientPrivilege)
	_, noGrantErr := roConn.Exec(ctx, `SELECT count(*) FROM no_grants_jobs.river_job`)
	dbtest.AssertSQLState(t, noGrantErr, pgerrcode.InsufficientPrivilege)

	// 5. Workers on agent_core and public run side-by-side without cross-talk (and 0 periodic jobs never touch sys_periodic_schedules).
	var agentHandled, publicHandled atomic.Int32
	agentReg := NewRegistry()
	agentReg.DefineQueueWithConfig(QueueDefault, QueueConfig{MaxWorkers: 2, FetchPollInterval: 20 * time.Millisecond, FetchCooldown: 10 * time.Millisecond})
	RegisterTask(agentReg, TaskSpec[pgUniqueJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "agent schema isolation"},
		Handle:   func(context.Context, Job[pgUniqueJobArgs]) error { agentHandled.Add(1); return nil },
	})
	publicReg := NewRegistry()
	publicReg.DefineQueue(QueueDefault, 2)
	RegisterTask(publicReg, TaskSpec[pgUniqueJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "public schema isolation"},
		Handle:   func(context.Context, Job[pgUniqueJobArgs]) error { publicHandled.Add(1); return nil },
	})

	agentCfg := DefaultWorkerConfig()
	agentCfg.Schema = agentSchema
	agentCfg.FetchPollInterval = 25 * time.Millisecond
	agentCfg.FetchCooldown = 10 * time.Millisecond
	agentCfg.FetchOnlyKnownKinds = true
	agentCfg.DrainTimeout = 5 * time.Second
	agentWorker, err := NewWorkerClient(pools.Worker, agentReg, agentCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(agent_core): %v", err)
	}
	if agentWorker.scheduler != nil {
		t.Fatal("expected nil periodicScheduler when 0 periodic entries are registered")
	}

	publicCfg := DefaultWorkerConfig()
	publicCfg.FetchPollInterval = 25 * time.Millisecond
	publicCfg.FetchCooldown = 10 * time.Millisecond
	publicCfg.DrainTimeout = 5 * time.Second
	publicWorker, err := NewWorkerClient(pools.Worker, publicReg, publicCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(public): %v", err)
	}

	if startErr := agentWorker.Start(ctx); startErr != nil {
		t.Fatalf("agentWorker.Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = agentWorker.Stop(stopCtx)
	})
	if startErr := publicWorker.Start(ctx); startErr != nil {
		t.Fatalf("publicWorker.Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = publicWorker.Stop(stopCtx)
	})

	if waitErr := agentWorker.WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("agentWorker.WaitUntilIdle: %v", waitErr)
	}
	if waitErr := publicWorker.WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("publicWorker.WaitUntilIdle: %v", waitErr)
	}
	if agentHandled.Load() != 1 || publicHandled.Load() != 1 {
		t.Fatalf("cross-schema counts: agent=%d public=%d, want 1 and 1", agentHandled.Load(), publicHandled.Load())
	}
}

func TestIdempotencyUniquePoisonPillAndTxRollbackPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			return MigrateWithConfig(migCtx, cfg, MigrateOptions{
				LockNamespace: "test.idemp.river",
				WorkerRoles:   []string{"role_worker"},
				EnqueuerRoles: []string{"role_app_tenant"},
				ReadOnlyRoles: []string{"role_admin_ro"},
			})
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var uniqueRuns, poisonRuns atomic.Int32
	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 4)
	reg.DefineQueue("secondary", 2)
	RegisterTask(reg, TaskSpec[pgUniqueJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "idempotency test"},
		Handle:   func(context.Context, Job[pgUniqueJobArgs]) error { uniqueRuns.Add(1); return nil },
	})
	RegisterTask(reg, TaskSpec[pgPoisonPillArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "poison pill cooldown test"},
		Handle: func(context.Context, Job[pgPoisonPillArgs]) error {
			poisonRuns.Add(1)
			return errors.New("permanent poison pill failure")
		},
	})

	wCfg := DefaultWorkerConfig()
	wCfg.FetchPollInterval = 25 * time.Millisecond
	wCfg.FetchCooldown = 10 * time.Millisecond
	wCfg.DrainTimeout = 5 * time.Second
	client, err := NewWorkerClient(pools.Worker, reg, wCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}

	// 1. Atomic rollback: rolled-back InsertTx and InsertManyTx must leave ZERO ghost jobs.
	rollbackSentinel := errors.New("rollback business tx")
	rbErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if _, iErr := client.InsertTx(txCtx, tx, pgUniqueJobArgs{Key: "ghost-1"}, nil); iErr != nil {
			return iErr
		}
		if _, bErr := client.InsertManyTx(txCtx, tx, []BatchItem{
			{Args: pgUniqueJobArgs{Key: "ghost-2"}},
			{Args: pgUniqueJobArgs{Key: "ghost-3"}},
		}); bErr != nil {
			return bErr
		}
		return rollbackSentinel
	})
	if !errors.Is(rbErr, rollbackSentinel) {
		t.Fatalf("expected rollbackSentinel, got %v", rbErr)
	}
	ghostIDs, err := client.JobIDsByKind(ctx, pgUniqueJobArgs{}.Kind())
	if err != nil || len(ghostIDs) != 0 {
		t.Fatalf("rolled-back tx left ghost jobs: ids=%v err=%v", ghostIDs, err)
	}

	// 2. Concurrent Insert / InsertTx / InsertMany with UniqueOpts{ByArgs: true}:
	//    exactly 1 fresh insert, all others deduplicated with the SAME JobID, executed once.
	const contenders = 8
	results := make([]InsertResult, contenders)
	errs := make([]error, contenders)
	var wg sync.WaitGroup
	for i := range contenders {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				results[i], errs[i] = client.Insert(ctx, pgUniqueJobArgs{Key: "race-dedup"}, nil)
			case 1:
				errs[i] = pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
					var txErr error
					results[i], txErr = client.InsertTx(txCtx, tx, pgUniqueJobArgs{Key: "race-dedup"}, nil)
					return txErr
				})
			default:
				br, bErr := client.InsertMany(ctx, []BatchItem{{Args: pgUniqueJobArgs{Key: "race-dedup"}}})
				errs[i] = bErr
				if len(br.Results) == 1 {
					results[i] = br.Results[0]
				}
			}
		})
	}
	wg.Wait()

	var freshCount, dedupCount int
	var canonicalID int64
	for i := range contenders {
		if errs[i] != nil {
			t.Fatalf("contender[%d] failed: %v", i, errs[i])
		}
		if results[i].JobID <= 0 {
			t.Fatalf("contender[%d] returned zero JobID: %+v", i, results[i])
		}
		if canonicalID == 0 {
			canonicalID = results[i].JobID
		} else if results[i].JobID != canonicalID {
			t.Fatalf("contender[%d] JobID=%d != canonicalID=%d", i, results[i].JobID, canonicalID)
		}
		if results[i].Deduplicated {
			dedupCount++
		} else {
			freshCount++
		}
	}
	if freshCount != 1 || dedupCount != contenders-1 {
		t.Fatalf("concurrent unique race: fresh=%d dedup=%d, want 1 and %d", freshCount, dedupCount, contenders-1)
	}

	// ByQueue allows the same args on a different queue, while duplicating on the same queue.
	q1, err := client.Insert(ctx, pgUniqueJobArgs{Key: "queue-scoped"}, &InsertOpts{
		Queue:  QueueDefault,
		Unique: &UniqueOpts{ByArgs: true, ByQueue: true},
	})
	if err != nil || q1.Deduplicated {
		t.Fatalf("ByQueue default insert = (%+v, %v)", q1, err)
	}
	q2, err := client.Insert(ctx, pgUniqueJobArgs{Key: "queue-scoped"}, &InsertOpts{
		Queue:  "secondary",
		Unique: &UniqueOpts{ByArgs: true, ByQueue: true},
	})
	if err != nil || q2.Deduplicated || q2.JobID == q1.JobID {
		t.Fatalf("ByQueue secondary insert must not collide with default: (%+v, %v)", q2, err)
	}

	// 3. Start worker, run jobs + verify JobStateDiscarded poison-pill cooldown deduplication.
	poisonFirst, err := client.Insert(ctx, pgPoisonPillArgs{Key: "poison-1"}, nil)
	if err != nil || poisonFirst.Deduplicated {
		t.Fatalf("poison First Insert = (%+v, %v)", poisonFirst, err)
	}
	if startErr := client.Start(ctx); startErr != nil {
		t.Fatalf("client.Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})
	if waitErr := client.WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle: %v", waitErr)
	}
	if uniqueRuns.Load() != 3 { // race-dedup (once) + queue-scoped default + queue-scoped secondary
		t.Fatalf("uniqueRuns = %d, want 3", uniqueRuns.Load())
	}
	if poisonRuns.Load() != 1 {
		t.Fatalf("poisonRuns = %d, want 1", poisonRuns.Load())
	}
	poisonInfo, err := client.GetJob(ctx, poisonFirst.JobID)
	if err != nil || poisonInfo.State != JobStateDiscarded {
		t.Fatalf("poisonInfo = (%+v, %v), want discarded", poisonInfo, err)
	}
	// Re-inserting while discarded within ByPeriod must deduplicate with the discarded job ID and never re-run.
	poisonDup, err := client.Insert(ctx, pgPoisonPillArgs{Key: "poison-1"}, nil)
	if err != nil || !poisonDup.Deduplicated || poisonDup.JobID != poisonFirst.JobID {
		t.Fatalf("poison pill cooldown re-insert = (%+v, %v), want Deduplicated=true JobID=%d", poisonDup, err, poisonFirst.JobID)
	}
	if waitErr := client.WaitUntilIdle(ctx, 2*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle after poison dedup: %v", waitErr)
	}
	if poisonRuns.Load() != 1 {
		t.Fatalf("poison pill re-executed despite JobStateDiscarded cooldown: runs=%d", poisonRuns.Load())
	}
}

func TestClientRuntimeControlsSnoozeBackoffDiscardAndPanicStackPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			return MigrateWithConfig(migCtx, cfg, MigrateOptions{
				LockNamespace: "test.controls.river",
				WorkerRoles:   []string{"role_worker"},
				EnqueuerRoles: []string{"role_app_tenant"},
				ReadOnlyRoles: []string{"role_admin_ro"},
			})
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	prov := telemetrytest.NewProviders(t)
	var logBuf syncLogBuffer

	var (
		mu             sync.Mutex
		discardEvents  []string
		discardLastErr string
		snoozeCalls    atomic.Int32
		snoozeFinalAtt atomic.Int32
		customRetryAt  = time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	)

	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 4)
	RegisterTask(reg, TaskSpec[pgScopedJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "scoped log test"},
		Handle:   func(context.Context, Job[pgScopedJobArgs]) error { return nil },
	})
	RegisterTask(reg, TaskSpec[pgUniqueJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "runtime controls test"},
		Handle:   func(context.Context, Job[pgUniqueJobArgs]) error { return nil },
	})
	RegisterTask(reg, TaskSpec[pgSnoozeJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "snooze no attempt burn test"},
		Handle: func(_ context.Context, job Job[pgSnoozeJobArgs]) error {
			n := snoozeCalls.Add(1)
			if n <= 2 {
				return Snooze(20 * time.Millisecond)
			}
			snoozeFinalAtt.Store(int32(job.Attempt))
			return nil
		},
	})
	RegisterTask(reg, TaskSpec[pgBackoffJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryDisposable, Reason: "custom backoff test"},
		Handle: func(_ context.Context, job Job[pgBackoffJobArgs]) error {
			if job.Attempt == 1 {
				return errors.New("trigger custom backoff")
			}
			return nil
		},
		NextRetry: func(Job[pgBackoffJobArgs]) time.Time { return customRetryAt },
	})
	RegisterTask(reg, TaskSpec[pgCancelDiscardArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle:   func(context.Context, Job[pgCancelDiscardArgs]) error { return Cancel(errors.New("permanent 422")) },
		OnDiscard: func(_ context.Context, job Job[pgCancelDiscardArgs], _ error) error {
			mu.Lock()
			discardEvents = append(discardEvents, "cancel:"+job.Args.Tag)
			mu.Unlock()
			return nil
		},
	})
	RegisterTask(reg, TaskSpec[pgErrorDiscardArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle:   func(context.Context, Job[pgErrorDiscardArgs]) error { return errors.New("exhausted err") },
		OnDiscard: func(_ context.Context, job Job[pgErrorDiscardArgs], _ error) error {
			mu.Lock()
			discardEvents = append(discardEvents, "exhaust:"+job.Args.Tag)
			mu.Unlock()
			return nil
		},
		NextRetry: func(Job[pgErrorDiscardArgs]) time.Time { return time.Now().UTC().Add(20 * time.Millisecond) },
	})
	RegisterTask(reg, TaskSpec[pgPanicJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(context.Context, Job[pgPanicJobArgs]) error {
			triggerPG18BusinessPanic()
			return nil
		},
		OnDiscard: func(_ context.Context, job Job[pgPanicJobArgs], lastErr error) error {
			mu.Lock()
			discardEvents = append(discardEvents, "panic:"+job.Args.Tag)
			discardLastErr = lastErr.Error()
			mu.Unlock()
			return nil
		},
		NextRetry: func(Job[pgPanicJobArgs]) time.Time { return time.Now().UTC().Add(20 * time.Millisecond) },
	})

	wCfg := DefaultWorkerConfig()
	wCfg.FetchPollInterval = 25 * time.Millisecond
	wCfg.FetchCooldown = 10 * time.Millisecond
	wCfg.DrainTimeout = 5 * time.Second
	wCfg.MeterProvider = prov.MeterProvider
	wCfg.TracerProvider = prov.TracerProvider
	wCfg.Logger = telemetry.NewLogger(&logBuf, slog.LevelInfo)

	client, err := NewWorkerClient(pools.Worker, reg, wCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}

	// 1. Job controls: InsertTx, InsertManyTx, GetJob/Tx, CancelJob/Tx, RetryJob/Tx, ErrJobNotFound.
	var txJobID, cancelJobID int64
	if txErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		ir, iErr := client.InsertTx(txCtx, tx, pgUniqueJobArgs{Key: "tx-single"}, &InsertOpts{
			ScheduledAt: time.Now().UTC().Add(time.Hour),
		})
		if iErr != nil {
			return iErr
		}
		txJobID = ir.JobID

		// Pre-insert tx-batch-1 so the subsequent InsertManyTx exercises real River dedup (1 dup + 1 fresh).
		if _, pErr := client.InsertTx(txCtx, tx, pgUniqueJobArgs{Key: "tx-batch-1"}, &InsertOpts{
			ScheduledAt: time.Now().UTC().Add(time.Hour),
		}); pErr != nil {
			return pErr
		}
		br, bErr := client.InsertManyTx(txCtx, tx, []BatchItem{
			{Args: pgUniqueJobArgs{Key: "tx-batch-1"}, Opts: &InsertOpts{ScheduledAt: time.Now().UTC().Add(time.Hour)}},
			{Args: pgUniqueJobArgs{Key: "tx-batch-2"}, Opts: &InsertOpts{ScheduledAt: time.Now().UTC().Add(time.Hour)}},
		})
		if bErr != nil {
			return bErr
		}
		if br.Inserted != 1 || br.Deduplicated != 1 || len(br.Results) != 2 || !br.Results[0].Deduplicated || br.Results[1].Deduplicated {
			t.Fatalf("unexpected InsertManyTx BatchResult: %+v", br)
		}
		cancelJobID = br.Results[1].JobID

		gotTx, gErr := client.GetJobTx(txCtx, tx, txJobID)
		if gErr != nil || gotTx.ID != txJobID || gotTx.State != JobStateScheduled {
			t.Fatalf("GetJobTx = (%+v, %v)", gotTx, gErr)
		}
		cancelledTx, cErr := client.CancelJobTx(txCtx, tx, cancelJobID)
		if cErr != nil || cancelledTx.State != JobStateCancelled {
			t.Fatalf("CancelJobTx = (%+v, %v)", cancelledTx, cErr)
		}
		retriedTx, rErr := client.RetryJobTx(txCtx, tx, cancelJobID)
		if rErr != nil || retriedTx.State != JobStateAvailable {
			t.Fatalf("RetryJobTx = (%+v, %v)", retriedTx, rErr)
		}
		return nil
	}); txErr != nil {
		t.Fatalf("WithinGlobalTx job controls: %v", txErr)
	}

	if _, gErr := client.GetJob(ctx, 999_999_999); !errors.Is(gErr, ErrJobNotFound) {
		t.Fatalf("GetJob missing err = %v, want ErrJobNotFound", gErr)
	}
	if _, cErr := client.CancelJob(ctx, 999_999_999); !errors.Is(cErr, ErrJobNotFound) {
		t.Fatalf("CancelJob missing err = %v, want ErrJobNotFound", cErr)
	}
	if _, rErr := client.RetryJob(ctx, 999_999_999); !errors.Is(rErr, ErrJobNotFound) {
		t.Fatalf("RetryJob missing err = %v, want ErrJobNotFound", rErr)
	}
	cancelled, err := client.CancelJob(ctx, txJobID)
	if err != nil || cancelled.State != JobStateCancelled {
		t.Fatalf("CancelJob = (%+v, %v)", cancelled, err)
	}
	retried, err := client.RetryJob(ctx, txJobID)
	if err != nil || retried.State != JobStateAvailable {
		t.Fatalf("RetryJob = (%+v, %v)", retried, err)
	}

	// 2. Enqueue scoped, snooze, custom backoff, cancel-discard, error-discard, and panic-discard jobs.
	teamID := uuid.NewV7().String()
	userID := uuid.NewV7().String()
	scopedRes, err := client.Insert(ctx, pgScopedJobArgs{Key: "s1", TeamID: teamID, UserID: userID}, nil)
	if err != nil {
		t.Fatalf("Insert scoped: %v", err)
	}
	snoozeRes, err := client.Insert(ctx, pgSnoozeJobArgs{Key: "sn1"}, nil)
	if err != nil {
		t.Fatalf("Insert snooze: %v", err)
	}
	backoffRes, err := client.Insert(ctx, pgBackoffJobArgs{Key: "b1"}, nil)
	if err != nil {
		t.Fatalf("Insert backoff: %v", err)
	}
	cancelRes, err := client.Insert(ctx, pgCancelDiscardArgs{Tag: "c1"}, nil)
	if err != nil {
		t.Fatalf("Insert cancel-discard: %v", err)
	}
	errDiscardRes, err := client.Insert(ctx, pgErrorDiscardArgs{Tag: "e1"}, nil)
	if err != nil {
		t.Fatalf("Insert error-discard: %v", err)
	}
	panicRes, err := client.Insert(ctx, pgPanicJobArgs{Tag: "boom-tag"}, nil)
	if err != nil {
		t.Fatalf("Insert panic: %v", err)
	}

	if startErr := client.Start(ctx); startErr != nil {
		t.Fatalf("client.Start: %v", startErr)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = client.StopAndCancel(stopCtx)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		scInfo, scErr := client.GetJob(ctx, scopedRes.JobID)
		pInfo, pErr := client.GetJob(ctx, panicRes.JobID)
		bInfo, bErr := client.GetJob(ctx, backoffRes.JobID)
		snInfo, snErr := client.GetJob(ctx, snoozeRes.JobID)
		cInfo, cErr := client.GetJob(ctx, cancelRes.JobID)
		eInfo, eErr := client.GetJob(ctx, errDiscardRes.JobID)
		if scErr == nil && pErr == nil && bErr == nil && snErr == nil && cErr == nil && eErr == nil &&
			scInfo.State == JobStateCompleted &&
			pInfo.State == JobStateDiscarded &&
			bInfo.State == JobStateRetryable &&
			snInfo.State == JobStateCompleted &&
			cInfo.State == JobStateCancelled &&
			eInfo.State == JobStateDiscarded {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	if snoozeCalls.Load() != 3 || snoozeFinalAtt.Load() != 1 {
		t.Fatalf("snooze must not burn attempts: calls=%d finalAttempt=%d, want 3 and 1", snoozeCalls.Load(), snoozeFinalAtt.Load())
	}
	bInfo, err := client.GetJob(ctx, backoffRes.JobID)
	if err != nil || bInfo.State != JobStateRetryable || !bInfo.ScheduledAt.Equal(customRetryAt) {
		t.Fatalf("custom NextRetry = (%+v, %v), want retryable at %v", bInfo, err, customRetryAt)
	}
	pInfo, err := client.GetJob(ctx, panicRes.JobID)
	if err != nil || pInfo.State != JobStateDiscarded || pInfo.Attempt != 2 || len(pInfo.Errors) != 2 {
		t.Fatalf("panic job = (%+v, %v), want discarded attempt=2 errors=2", pInfo, err)
	}

	mu.Lock()
	gotDiscards := slices.Clone(discardEvents)
	gotDiscardErr := discardLastErr
	mu.Unlock()
	slices.Sort(gotDiscards)
	wantDiscards := []string{"cancel:c1", "exhaust:e1", "panic:boom-tag"}
	if !slices.Equal(gotDiscards, wantDiscards) || !strings.Contains(gotDiscardErr, "pg18 final attempt panic boom") {
		t.Fatalf("OnDiscard events = (%v, err=%q), want %v", gotDiscards, gotDiscardErr, wantDiscards)
	}

	// Verify OTel outcome="panicked" metric, original business panic stack frame, and ScopedJobArgs tenant.id.
	if panickedCount := prov.CounterInt64(
		t,
		metricRiverJobOutcomes,
		attribute.String(attrRiverJobKind, pgPanicJobArgs{}.Kind()),
		attribute.String(attrOutcome, outcomePanicked),
	); panickedCount != 2 {
		t.Fatalf("messaging.river.job.outcomes{kind=test.pg_panic,outcome=panicked} = %d, want 2", panickedCount)
	}
	var sawPanicBusinessFrame, sawScopedTenant bool
	for _, sp := range prov.Spans() {
		if sp.Name == "river.work/test.pg_panic" {
			for _, ev := range sp.Events {
				for _, kv := range ev.Attributes {
					if kv.Key == semconv.ExceptionStacktraceKey && strings.Contains(kv.Value.AsString(), "triggerPG18BusinessPanic") {
						sawPanicBusinessFrame = true
					}
				}
			}
		}
		if sp.Name == "river.work/test.pg_scoped" {
			for _, kv := range sp.Attributes {
				if kv.Key == telemetry.AttrTenantID && kv.Value.AsString() == teamID {
					sawScopedTenant = true
				}
			}
		}
	}
	if !sawPanicBusinessFrame {
		t.Fatal("expected original triggerPG18BusinessPanic frame in OTel exception stacktrace on PG18 worker")
	}
	if !sawScopedTenant {
		t.Fatalf("expected tenant.id=%s on river.work/test.pg_scoped span", teamID)
	}
	if !strings.Contains(logBuf.String(), `"team_id":"`+teamID+`"`) || !strings.Contains(logBuf.String(), `"user_id":"`+userID+`"`) {
		t.Fatalf("expected team_id and user_id in river_job_executed log via ScopedJobArgs, got: %s", logBuf.String())
	}

	// 3. Queue controls: GetQueue, ListQueues, PauseQueue, ResumeQueue, ErrQueueNotFound.
	if _, qErr := client.GetQueue(ctx, "no_such_queue"); !errors.Is(qErr, ErrQueueNotFound) {
		t.Fatalf("GetQueue missing err = %v, want ErrQueueNotFound", qErr)
	}
	if qErr := client.PauseQueue(ctx, "no_such_queue"); !errors.Is(qErr, ErrQueueNotFound) {
		t.Fatalf("PauseQueue missing err = %v, want ErrQueueNotFound", qErr)
	}
	if qErr := client.PauseQueue(ctx, QueueDefault); qErr != nil {
		t.Fatalf("PauseQueue(default): %v", qErr)
	}
	qInfo, err := client.GetQueue(ctx, QueueDefault)
	if err != nil || qInfo.Name != QueueDefault || qInfo.PausedAt == nil {
		t.Fatalf("GetQueue(paused default) = (%+v, %v), want PausedAt != nil", qInfo, err)
	}
	queues, err := client.ListQueues(ctx, 10)
	if err != nil || len(queues) == 0 {
		t.Fatalf("ListQueues = (%+v, %v), want >= 1 queue", queues, err)
	}
	if qErr := client.ResumeQueue(ctx, QueueDefault); qErr != nil {
		t.Fatalf("ResumeQueue(default): %v", qErr)
	}
	qResumed, err := client.GetQueue(ctx, QueueDefault)
	if err != nil || qResumed.PausedAt != nil {
		t.Fatalf("GetQueue(resumed default) = (%+v, %v), want PausedAt == nil", qResumed, err)
	}

	// 4. StopAndCancel closes Stopped().
	if stopErr := client.StopAndCancel(ctx); stopErr != nil {
		t.Fatalf("StopAndCancel: %v", stopErr)
	}
	select {
	case <-client.Stopped():
	case <-time.After(2 * time.Second):
		t.Fatal("expected client.Stopped() to be closed after StopAndCancel")
	}
}

func TestMultiWorkerPeriodicContentionFanoutRescanAndRunLoopPanicSurvivalPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	const isolatedRiver = "periodic_isolated_river"
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(migCtx context.Context, cfg db.MigrateConfig) error {
			if err := db.MigrateUp(migCtx, cfg, migrations.FS, "."); err != nil {
				return err
			}
			return MigrateWithConfig(migCtx, cfg, MigrateOptions{
				Schema:        isolatedRiver,
				LockNamespace: "test.periodic.isolated",
				WorkerRoles:   []string{"role_worker"},
				EnqueuerRoles: []string{"role_app_tenant", "role_admin_rw"},
				ReadOnlyRoles: []string{"role_admin_ro", "role_admin_rw"},
			})
		},
	})
	td := cluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	// 1. 4 concurrent worker replicas racing SKIP LOCKED on CatchUp (5 overdue hours) + repeated pause/trigger idempotency + fanout rescan dedup.
	var (
		clockMu      sync.Mutex
		currentNow   = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		runsMu       sync.Mutex
		catchUpTicks []time.Time
		fanoutTarget atomic.Int32
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		currentNow = ts
		clockMu.Unlock()
	}

	enq, err := NewEnqueuer(pools.App, WithSchema(isolatedRiver))
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}
	fanoutDataset := []string{"f-1", "f-2", "f-3", "f-4"}

	buildWorker := func(leaderDisabled bool) *Client {
		reg := NewRegistry()
		reg.DefineQueue(QueueDefault, 4)
		RegisterTask(reg, TaskSpec[pgUniqueJobArgs]{
			Timeout:  15 * time.Second,
			Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.pg_fanout"},
			Handle:   func(context.Context, Job[pgUniqueJobArgs]) error { fanoutTarget.Add(1); return nil },
		})
		RegisterFanoutScanner(reg, FanoutSpec[int, string, pgUniqueJobArgs]{
			ID:         "test.pg_fanout",
			Interval:   time.Hour,
			Timeout:    15 * time.Second,
			PageSize:   2,
			MaxEmit:    10,
			Enqueuer:   enq,
			Now:        nowFn,
			RunOnStart: new(false),
			ScanPage: func(_ context.Context, _ time.Time, cursor, limit int) ([]string, int, bool, error) {
				if cursor >= len(fanoutDataset) {
					return nil, cursor, false, nil
				}
				end := min(cursor+limit, len(fanoutDataset))
				return fanoutDataset[cursor:end], end, end < len(fanoutDataset), nil
			},
			BuildJob: func(item string) (pgUniqueJobArgs, *InsertOpts) {
				return pgUniqueJobArgs{Key: item}, &InsertOpts{Unique: &UniqueOpts{ByArgs: true, ByPeriod: time.Hour}}
			},
		})
		RegisterPeriodicTicker(reg, TickerSpec{
			ID:                "test.pg_catchup_4workers",
			Interval:          time.Hour,
			Timeout:           15 * time.Second,
			RunOnStart:        false,
			MissedRunPolicy:   MissedRunCatchUp,
			MaxCatchUpPerTick: 2,
			Now:               nowFn,
			Run: func(_ context.Context, logical time.Time) error {
				runsMu.Lock()
				catchUpTicks = append(catchUpTicks, logical)
				runsMu.Unlock()
				return nil
			},
		})
		wCfg := DefaultWorkerConfig()
		wCfg.Schema = isolatedRiver
		wCfg.PeriodicSchema = defaultSchemaName
		wCfg.LeaderElectionDisabled = leaderDisabled
		wCfg.FetchPollInterval = 25 * time.Millisecond
		wCfg.FetchCooldown = 10 * time.Millisecond
		wCfg.DrainTimeout = 5 * time.Second
		c, cErr := NewWorkerClient(pools.Worker, reg, wCfg)
		if cErr != nil {
			t.Fatalf("NewWorkerClient: %v", cErr)
		}
		c.scheduler.nowFn = nowFn
		return c
	}

	replicas := make([]*Client, 4)
	for i := range replicas {
		replicas[i] = buildWorker(i > 0)
		if syncErr := replicas[i].scheduler.Sync(ctx); syncErr != nil {
			t.Fatalf("replica[%d].scheduler.Sync: %v", i, syncErr)
		}
	}
	// Advance 5h30m -> 5 missed hourly ticks (01:00..05:00). Have all 4 replicas race TickOnce concurrently!
	setNow(time.Date(2026, 12, 10, 5, 30, 0, 0, time.UTC))
	for round := range 4 {
		var wg sync.WaitGroup
		for i := range replicas {
			wg.Go(func() {
				if _, tickErr := replicas[i].scheduler.TickOnce(ctx); tickErr != nil {
					t.Errorf("round %d replica[%d] TickOnce error: %v", round, i, tickErr)
				}
			})
		}
		wg.Wait()
	}
	// Verify repeated pause/resume and trigger idempotency via role_admin_rw.
	if txErr := pools.AdminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		p1, pErr := SetPeriodicSchedulePausedTx(txCtx, tx, "test.pg_fanout", true, nowFn(), WithPeriodicSchema(defaultSchemaName), WithRiverSchema(isolatedRiver))
		if pErr != nil {
			return fmt.Errorf("first pause: %w", pErr)
		}
		if p1.PausedAt == nil {
			return errors.New("first pause did not set PausedAt")
		}
		p2, pErr := SetPeriodicSchedulePausedTx(txCtx, tx, "test.pg_fanout", true, nowFn().Add(time.Minute), WithPeriodicSchema(defaultSchemaName), WithRiverSchema(isolatedRiver))
		if pErr != nil {
			return fmt.Errorf("second pause: %w", pErr)
		}
		if p2.PausedAt == nil || !p2.PausedAt.Equal(*p1.PausedAt) {
			return fmt.Errorf("second pause altered original PausedAt: p1=%v p2=%v", p1.PausedAt, p2.PausedAt)
		}
		// Trigger twice before worker ticks -> single manual trigger dispatch!
		if _, tErr := RequestPeriodicScheduleTriggerTx(txCtx, tx, "test.pg_fanout", nowFn(), WithPeriodicSchema(defaultSchemaName), WithRiverSchema(isolatedRiver)); tErr != nil {
			return tErr
		}
		_, tErr := RequestPeriodicScheduleTriggerTx(txCtx, tx, "test.pg_fanout", nowFn().Add(time.Second), WithPeriodicSchema(defaultSchemaName), WithRiverSchema(isolatedRiver))
		return tErr
	}); txErr != nil {
		t.Fatalf("pause/trigger idempotency: %v", txErr)
	}
	// Fanout manual trigger run #1 + re-trigger run #2: target jobs deduplicate to exact 4 executions.
	if _, tickErr := replicas[0].scheduler.TickOnce(ctx); tickErr != nil {
		t.Fatalf("fanout manual TickOnce #1: %v", tickErr)
	}
	if startErr := replicas[0].river.Start(ctx); startErr != nil {
		t.Fatalf("replica[0].river.Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = replicas[0].Stop(stopCtx)
	})
	if waitErr := replicas[0].WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle #1: %v", waitErr)
	}
	// Trigger fanout rescan #2 -> all 4 target items must deduplicate cleanly (still 4 total runs!).
	if txErr := pools.AdminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, tErr := RequestPeriodicScheduleTriggerTx(txCtx, tx, "test.pg_fanout", nowFn().Add(2*time.Second), WithPeriodicSchema(defaultSchemaName), WithRiverSchema(isolatedRiver))
		return tErr
	}); txErr != nil {
		t.Fatalf("fanout manual trigger #2: %v", txErr)
	}
	if _, tickErr := replicas[0].scheduler.TickOnce(ctx); tickErr != nil {
		t.Fatalf("fanout manual TickOnce #2: %v", tickErr)
	}
	if waitErr := replicas[0].WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle #2: %v", waitErr)
	}

	runsMu.Lock()
	gotTicks := slices.Clone(catchUpTicks)
	runsMu.Unlock()
	slices.SortFunc(gotTicks, func(a, b time.Time) int { return a.Compare(b) })
	wantTicks := []time.Time{
		time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 2, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC),
	}
	if !slices.EqualFunc(gotTicks, wantTicks, time.Time.Equal) {
		t.Fatalf("4-worker concurrent SKIP LOCKED CatchUp ticks = %v, want exact deduplicated %v", gotTicks, wantTicks)
	}
	if fanoutTarget.Load() != 4 {
		t.Fatalf("fanout rescan target executions = %d, want exact 4 (zero duplicates)", fanoutTarget.Load())
	}

	// Stop replica[0] before starting panicClient on the same schema so replica[0]
	// does not consume panicClient's ticker job from QueueDefault.
	if stopErr := replicas[0].Stop(ctx); stopErr != nil {
		t.Fatalf("replicas[0].Stop: %v", stopErr)
	}

	// 2. Verify runLoop survives a panicking custom TickerSpec.Next and decoupled GetPeriodicSchedule enrichment works.
	var (
		logBuf     syncLogBuffer
		panicArmed atomic.Bool
		panicOnce  atomic.Int32
		runCount   atomic.Int32
	)
	panicReg := NewRegistry()
	panicReg.DefineQueue("panic_sched", 2)
	RegisterPeriodicTicker(panicReg, TickerSpec{
		ID:         "test.decoupled_panicking_next",
		Queue:      "panic_sched",
		Interval:   time.Hour,
		Timeout:    15 * time.Second,
		RunOnStart: true,
		Next: func(cur time.Time) time.Time {
			if panicArmed.Load() && panicOnce.Add(1) == 1 {
				panic("custom Next panic inside runLoop")
			}
			return cur.Add(time.Hour)
		},
		Run: func(context.Context, time.Time) error {
			runCount.Add(1)
			return nil
		},
	})
	panicArmed.Store(true)
	panicCfg := DefaultWorkerConfig()
	panicCfg.Schema = isolatedRiver
	panicCfg.PeriodicSchema = defaultSchemaName
	panicCfg.FetchPollInterval = 25 * time.Millisecond
	panicCfg.FetchCooldown = 10 * time.Millisecond
	panicCfg.DrainTimeout = 5 * time.Second
	panicCfg.Logger = telemetry.NewLogger(&logBuf, slog.LevelInfo)
	panicClient, err := NewWorkerClient(pools.Worker, panicReg, panicCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(panic runLoop): %v", err)
	}
	panicClient.scheduler.pollInterval = 50 * time.Millisecond
	if startErr := panicClient.Start(ctx); startErr != nil {
		t.Fatalf("panicClient.Start: %v", startErr)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = panicClient.Stop(stopCtx)
	}()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if runCount.Load() >= 1 && strings.Contains(logBuf.String(), `"msg":"jobs_periodic_scheduler_tick_panicked"`) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if runCount.Load() < 1 {
		t.Fatalf("expected runLoop to survive Next panic and execute ticker on subsequent pass; logs=%s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), `"msg":"jobs_periodic_scheduler_tick_panicked"`) ||
		!strings.Contains(logBuf.String(), `"panic":"custom Next panic inside runLoop"`) {
		t.Fatalf("expected structured tick panic log, got: %s", logBuf.String())
	}
	if waitErr := panicClient.WaitUntilIdle(ctx, 5*time.Second); waitErr != nil {
		t.Fatalf("panicClient.WaitUntilIdle: %v", waitErr)
	}

	rec, err := GetPeriodicSchedule(
		ctx,
		pools.AdminRO,
		"test.decoupled_panicking_next",
		WithPeriodicSchema(defaultSchemaName),
		WithRiverSchema(isolatedRiver),
	)
	if err != nil {
		t.Fatalf("GetPeriodicSchedule(decoupled): %v", err)
	}
	if rec.LastEnqueuedJobID == nil || rec.LastJobState != JobStateCompleted {
		t.Fatalf("expected completed River job enrichment from %s.river_job, got: %+v", isolatedRiver, rec)
	}
}
