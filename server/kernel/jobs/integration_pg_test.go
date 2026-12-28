package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

var (
	jobsTestMigrateOpts = MigrateOptions{
		LockNamespace: "memoh.migrate.river",
		WorkerRoles:   []string{"role_worker"},
		EnqueuerRoles: []string{"role_app_tenant", "role_admin_rw"},
		ReadOnlyRoles: []string{"role_admin_ro", "role_admin_rw", "role_system_ro"},
	}
	jobsCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
		TemplateKey: dbtest.MigrationFingerprint("oss_jobs", MigrateOptionsFingerprint(jobsTestMigrateOpts), migrations.FS),
		Migrate:     migrateJobsOSSSchema,
	})
)

type (
	postponeArgs struct {
		Key string    `json:"key"`
		At  time.Time `json:"-"`
	}

	pgScopedJobArgs struct {
		Key      string `json:"key"`
		TenantID string `json:"tenant_id"`
		UserID   string `json:"user_id"`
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

	pgSoftStopDiscardArgs struct {
		Key string `json:"key"`
	}

	pgReconcileDiscardArgs struct {
		Key string `json:"key"`
	}

	syncLogBuffer struct {
		mu  sync.Mutex
		buf bytes.Buffer
	}
)

func TestMain(m *testing.M) {
	os.Exit(jobsCluster.RunMain(m))
}

func migrateJobsOSSSchema(ctx context.Context, cfg db.MigrateConfig) error {
	if err := db.MigrateUp(ctx, cfg, migrations.FS); err != nil {
		return err
	}
	return MigrateWithConfig(ctx, cfg, jobsTestMigrateOpts)
}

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

func (pgScopedJobArgs) Kind() string        { return "test.pg_scoped" }
func (pgUniqueJobArgs) Kind() string        { return "test.pg_unique" }
func (pgPoisonPillArgs) Kind() string       { return "test.pg_poison_pill" }
func (pgBackoffJobArgs) Kind() string       { return "test.pg_backoff" }
func (pgSnoozeJobArgs) Kind() string        { return "test.pg_snooze" }
func (pgCancelDiscardArgs) Kind() string    { return "test.pg_cancel_discard" }
func (pgErrorDiscardArgs) Kind() string     { return "test.pg_error_discard" }
func (pgPanicJobArgs) Kind() string         { return "test.pg_panic" }
func (pgSoftStopDiscardArgs) Kind() string  { return "test.pg_soft_stop_discard" }
func (pgReconcileDiscardArgs) Kind() string { return "test.pg_reconcile_discard" }

func (pgScopedJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 2}
}

func (a pgScopedJobArgs) LogScope() (string, string) {
	return a.TenantID, a.UserID
}

func (pgUniqueJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{
		Queue:       QueueDefault,
		MaxAttempts: 3,
		Unique: &UniqueOpts{
			ByArgs:   true,
			ByPeriod: time.Hour,
			ByState:  SweeperCooldownUniqueStates(),
		},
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

func (pgSoftStopDiscardArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: 1}
}

func (pgReconcileDiscardArgs) InsertPolicy() InsertOpts {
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

	td := jobsCluster.NewEmptyDatabase(t)
	migCfg := db.DefaultMigrateConfig()
	migCfg.DSN = config.NewSecret(td.Migrator)
	if err := MigrateWithConfig(ctx, migCfg, MigrateOptions{
		Schema:        defaultSchemaName,
		LockNamespace: "test.migrate.river",
		WorkerRoles:   []string{"role_worker"},
		EnqueuerRoles: []string{"role_app_tenant"},
		ReadOnlyRoles: []string{"role_admin_ro"},
	}); err != nil {
		t.Fatalf("MigrateWithConfig(public): %v", err)
	}
	if err := MigrateWithConfig(ctx, migCfg, MigrateOptions{
		Schema:        agentSchema,
		LockNamespace: "test.migrate.river",
		WorkerRoles:   []string{"role_worker"},
		EnqueuerRoles: []string{"role_app_tenant"},
		ReadOnlyRoles: []string{"role_admin_ro"},
	}); err != nil {
		t.Fatalf("MigrateWithConfig(agent_core): %v", err)
	}
	if err := MigrateWithConfig(ctx, migCfg, MigrateOptions{
		Schema:        noGrantsSchema,
		LockNamespace: "test.migrate.river",
	}); err != nil {
		t.Fatalf("MigrateWithConfig(no_grants_jobs): %v", err)
	}
	pools := td.OpenRolePools(t)

	// 1. Concurrent/repeated MigrateWithConfig is idempotent and deadlock-free under PostgreSQL
	// advisory locking on both an already-migrated schema and a fresh unmigrated schema.
	const freshConcurrentSchema = "fresh_concurrent_jobs"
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
	for _, role := range []string{dbtest.RoleWorker, dbtest.RoleAppTenant, dbtest.RoleAdminRO} {
		conn := td.OpenConn(t, role)
		var count int
		if qErr := conn.QueryRow(ctx, `SELECT count(*) FROM agent_core.river_migration`).Scan(&count); qErr != nil || count == 0 {
			t.Fatalf("%s SELECT agent_core.river_migration = (%d, %v), want >0", role, count, qErr)
		}
		_, insErr := conn.Exec(ctx, `INSERT INTO agent_core.river_migration (line, version) VALUES ('evil', 999999)`)
		dbtest.AssertSQLState(t, insErr, pgerrcode.InsufficientPrivilege)
		_, delErr := conn.Exec(ctx, `DELETE FROM agent_core.river_migration`)
		dbtest.AssertSQLState(t, delErr, pgerrcode.InsufficientPrivilege)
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

	appConn := td.OpenConn(t, dbtest.RoleAppTenant)
	_, appDelErr := appConn.Exec(ctx, `DELETE FROM agent_core.river_job WHERE id = $1`, agentRes.JobID)
	dbtest.AssertSQLState(t, appDelErr, pgerrcode.InsufficientPrivilege)
	_, appLeaderErr := appConn.Exec(ctx, `SELECT count(*) FROM agent_core.river_leader`)
	dbtest.AssertSQLState(t, appLeaderErr, pgerrcode.InsufficientPrivilege)
	_, appQueueErr := appConn.Exec(ctx, `SELECT count(*) FROM agent_core.river_queue`)
	dbtest.AssertSQLState(t, appQueueErr, pgerrcode.InsufficientPrivilege)

	// 4. Verify ReadOnlyRoles and noGrantsSchema isolation.
	roConn := td.OpenConn(t, dbtest.RoleAdminRO)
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

func (postponeArgs) Kind() string { return "test.postpone" }

func (a postponeArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, Unique: &UniqueOpts{ByArgs: true, ByQueue: true}, ScheduledAt: a.At, PostponeScheduledDuplicate: true}
}

func TestPostponeDuplicateIsTransactionalOnly(t *testing.T) {
	dbtest.RequirePostgres(t)
	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pool := td.OpenRolePool(t, dbtest.RoleWorker, 2)
	client, err := NewEnqueuer(pool)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
	args := postponeArgs{Key: "park", At: first}
	for _, item := range []BatchItem{{Args: args}, {Args: pgUniqueJobArgs{Key: args.Key}, Opts: &InsertOpts{PostponeScheduledDuplicate: true}}} {
		if _, insertErr := client.Insert(ctx, item.Args, item.Opts); !errors.Is(insertErr, errPostponeRequiresTx) {
			t.Fatalf("Insert: %v", insertErr)
		}
		for _, batch := range [][]BatchItem{{item}, {{Args: pgUniqueJobArgs{Key: "other"}}, item}} {
			if _, batchErr := client.InsertMany(ctx, batch); !errors.Is(batchErr, errPostponeRequiresTx) {
				t.Fatalf("InsertMany: %v", batchErr)
			}
			batchErr := pool.WithinGlobalTx(ctx, nil, func(c context.Context, tx db.GlobalTx) error {
				_, insertErr := client.InsertManyTx(c, tx, batch)
				return insertErr
			})
			if !errors.Is(batchErr, errPostponeRequiresTx) {
				t.Fatalf("InsertManyTx: %v", batchErr)
			}
		}
	}
	if txErr := pool.WithinGlobalTx(ctx, nil, func(c context.Context, tx db.GlobalTx) error {
		for _, at := range []time.Time{first, first.Add(time.Hour), first} {
			args.At = at
			if _, insertErr := client.InsertTx(c, tx, args, nil); insertErr != nil {
				return insertErr
			}
		}
		return nil
	}); txErr != nil {
		t.Fatal(txErr)
	}
	var n int
	var at time.Time
	if readErr := td.OpenMigrator(t).QueryRow(ctx, `SELECT count(*), min(scheduled_at) FROM public.river_job`).Scan(&n, &at); readErr != nil || n != 1 || !at.Equal(first.Add(time.Hour)) {
		t.Fatalf("policy deadline: count=%d at=%v err=%v", n, at, readErr)
	}
}

func TestIdempotencyUniquePoisonPillAndTxRollbackPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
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
	td := jobsCluster.NewDatabase(t)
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
	tenantID := uuid.NewV7().String()
	userID := uuid.NewV7().String()
	scopedRes, err := client.Insert(ctx, pgScopedJobArgs{Key: "s1", TenantID: tenantID, UserID: userID}, nil)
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
				if kv.Key == telemetry.AttrTenantID && kv.Value.AsString() == tenantID {
					sawScopedTenant = true
				}
			}
		}
	}
	if !sawPanicBusinessFrame {
		t.Fatal("expected original triggerPG18BusinessPanic frame in OTel exception stacktrace on PG18 worker")
	}
	if !sawScopedTenant {
		t.Fatalf("expected tenant.id=%s on river.work/test.pg_scoped span", tenantID)
	}
	if !strings.Contains(logBuf.String(), `"tenant_id":"`+tenantID+`"`) || !strings.Contains(logBuf.String(), `"user_id":"`+userID+`"`) {
		t.Fatalf("expected tenant_id and user_id in river_job_executed log via ScopedJobArgs, got: %s", logBuf.String())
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
	td := jobsCluster.NewEmptyDatabase(t)
	migCfg := db.DefaultMigrateConfig()
	migCfg.DSN = config.NewSecret(td.Migrator)
	if err := db.MigrateUp(ctx, migCfg, migrations.FS); err != nil {
		t.Fatalf("db.MigrateUp: %v", err)
	}
	if err := MigrateWithConfig(ctx, migCfg, MigrateOptions{
		Schema:        isolatedRiver,
		LockNamespace: "test.periodic.isolated",
		WorkerRoles:   []string{"role_worker"},
		EnqueuerRoles: []string{"role_app_tenant", "role_admin_rw"},
		ReadOnlyRoles: []string{"role_admin_ro", "role_admin_rw"},
	}); err != nil {
		t.Fatalf("MigrateWithConfig(%s): %v", isolatedRiver, err)
	}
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

func TestSoftStopDoesNotTriggerOnDiscardPrematurely(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var (
		discardCalls atomic.Int32
		startedOnce  sync.Once
		startedCh    = make(chan struct{})
	)
	reg1 := NewRegistry()
	reg1.DefineQueue(QueueDefault, 2)
	RegisterTask(reg1, TaskSpec[pgSoftStopDiscardArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(jobCtx context.Context, _ Job[pgSoftStopDiscardArgs]) error {
			startedOnce.Do(func() { close(startedCh) })
			<-jobCtx.Done()
			return jobCtx.Err()
		},
		OnDiscard: func(context.Context, Job[pgSoftStopDiscardArgs], error) error {
			discardCalls.Add(1)
			return nil
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.LeaderElectionDisabled = true

	c1, err := NewWorkerClient(pools.Worker, reg1, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(c1): %v", err)
	}
	res, err := c1.Insert(ctx, pgSoftStopDiscardArgs{Key: "soft-stop-1"}, nil)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if startErr := c1.Start(ctx); startErr != nil {
		t.Fatalf("c1.Start: %v", startErr)
	}

	select {
	case <-startedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for job attempt 1 to start")
	}

	// StopAndCancel injects River's soft-stop ErrStop cause on the final attempt (attempt 1 of 1).
	stopCtx, cancelStop := context.WithTimeout(ctx, 10*time.Second)
	defer cancelStop()
	if stopErr := c1.StopAndCancel(stopCtx); stopErr != nil {
		t.Fatalf("c1.StopAndCancel: %v", stopErr)
	}

	if got := discardCalls.Load(); got != 0 {
		t.Fatalf("OnDiscard invoked %d times during soft-stop, want 0", got)
	}
	gotJob, err := c1.GetJob(ctx, res.JobID)
	if err != nil {
		t.Fatalf("GetJob after soft-stop: %v", err)
	}
	if gotJob.State != JobStateAvailable || gotJob.Attempt != 0 {
		t.Fatalf("job after soft-stop = (state=%s, attempt=%d), want (available, 0)", gotJob.State, gotJob.Attempt)
	}

	// Second worker picks up the interrupted job and fails genuinely -> OnDiscard runs exactly once.
	reg2 := NewRegistry()
	reg2.DefineQueue(QueueDefault, 2)
	RegisterTask(reg2, TaskSpec[pgSoftStopDiscardArgs]{
		Timeout:  30 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(context.Context, Job[pgSoftStopDiscardArgs]) error {
			return errors.New("genuine final failure")
		},
		OnDiscard: func(context.Context, Job[pgSoftStopDiscardArgs], error) error {
			discardCalls.Add(1)
			return nil
		},
	})
	c2, err := NewWorkerClient(pools.Worker, reg2, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(c2): %v", err)
	}
	if startErr := c2.Start(ctx); startErr != nil {
		t.Fatalf("c2.Start: %v", startErr)
	}
	defer func() {
		stop2, cancel2 := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel2()
		_ = c2.Stop(stop2)
	}()
	if idleErr := c2.WaitUntilIdle(ctx, 10*time.Second); idleErr != nil {
		t.Fatalf("c2.WaitUntilIdle: %v", idleErr)
	}

	if got := discardCalls.Load(); got != 1 {
		t.Fatalf("OnDiscard count after genuine discard = %d, want 1", got)
	}
	finalJob, err := c2.GetJob(ctx, res.JobID)
	if err != nil {
		t.Fatalf("GetJob after genuine discard: %v", err)
	}
	if finalJob.State != JobStateDiscarded {
		t.Fatalf("final job state = %s, want discarded", finalJob.State)
	}
	var doneMarked bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT metadata ? 'memoh_on_discard_done' FROM public.river_job WHERE id = $1`,
		res.JobID,
	).Scan(&doneMarked); err != nil || !doneMarked {
		t.Fatalf("expected memoh_on_discard_done metadata flag after normal OnDiscard, got (%v, %v)", doneMarked, err)
	}
	if extraReconciled, recErr := c2.ReconcileDiscardedOnce(ctx); recErr != nil || extraReconciled != 0 {
		t.Fatalf("ReconcileDiscardedOnce after completed OnDiscard = (%d, %v), want (0, nil)", extraReconciled, recErr)
	}
}

func TestDiscardReconcilerHealsRescuerDiscardedAndExplainIndex(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var (
		mu             sync.Mutex
		discardedKeys  []string
		discardErrMsgs []string
		failFirstKey   = "transient-discard"
		transientFails atomic.Int32
		barrierArmed   atomic.Bool
		barrierEntered = make(chan struct{}, 2)
		barrierRelease = make(chan struct{})
	)

	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterTask(reg, TaskSpec[pgReconcileDiscardArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(context.Context, Job[pgReconcileDiscardArgs]) error {
			return errors.New("handler fail")
		},
		OnDiscard: func(_ context.Context, job Job[pgReconcileDiscardArgs], lastErr error) error {
			if job.Args.Key == "concurrent-rescued" && barrierArmed.Load() {
				barrierEntered <- struct{}{}
				<-barrierRelease
			}
			if job.Args.Key == failFirstKey && transientFails.Add(1) == 1 {
				return errors.New("transient on_discard db error")
			}
			mu.Lock()
			discardedKeys = append(discardedKeys, job.Args.Key)
			if lastErr != nil {
				discardErrMsgs = append(discardErrMsgs, lastErr.Error())
			}
			mu.Unlock()
			return nil
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.LeaderElectionDisabled = true

	client, err := NewWorkerClient(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}

	// 1. Simulate River JobRescuer directly SQL-discarding an OOM-killed final-attempt job without invoking OnDiscard.
	rescuedRes, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: "oom-rescued"}, nil)
	if err != nil {
		t.Fatalf("Insert(oom-rescued): %v", err)
	}
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job
		 SET state = 'discarded',
		     attempt = max_attempts,
		     finalized_at = now(),
		     errors = ARRAY[jsonb_build_object('at', now(), 'attempt', max_attempts, 'error', $2::text, 'trace', '')]
		 WHERE id = $1`,
		rescuedRes.JobID,
		riverRescuerErrorMessage,
	); execErr != nil {
		t.Fatalf("simulate JobRescuer discard: %v", execErr)
	}

	// 2. Simulate a legacy pre-upgrade normal discarded job (no JobRescuer message, no pending flag) -> MUST be skipped.
	legacyRes, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: "legacy-already-handled"}, nil)
	if err != nil {
		t.Fatalf("Insert(legacy): %v", err)
	}
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job
		 SET state = 'discarded',
		     attempt = max_attempts,
		     finalized_at = now(),
		     errors = ARRAY[jsonb_build_object('at', now(), 'attempt', max_attempts, 'error', 'old business error', 'trace', '')]
		 WHERE id = $1`,
		legacyRes.JobID,
	); execErr != nil {
		t.Fatalf("simulate legacy discard: %v", execErr)
	}

	// 3. ReconcileDiscardedOnce heals ONLY the JobRescuer-discarded row and is strictly idempotent on re-run.
	reconciled, err := client.ReconcileDiscardedOnce(ctx)
	if err != nil || reconciled != 1 {
		t.Fatalf("ReconcileDiscardedOnce #1 = (%d, %v), want (1, nil)", reconciled, err)
	}
	reconciledAgain, err := client.ReconcileDiscardedOnce(ctx)
	if err != nil || reconciledAgain != 0 {
		t.Fatalf("ReconcileDiscardedOnce #2 = (%d, %v), want (0, nil)", reconciledAgain, err)
	}
	mu.Lock()
	if !slices.Equal(discardedKeys, []string{"oom-rescued"}) {
		t.Fatalf("discardedKeys = %v, want [oom-rescued]", discardedKeys)
	}
	if len(discardErrMsgs) != 1 || discardErrMsgs[0] != riverRescuerErrorMessage {
		t.Fatalf("discardErrMsgs = %v, want [%q]", discardErrMsgs, riverRescuerErrorMessage)
	}
	mu.Unlock()

	// 4. Transient OnDiscard failure during HandleError stamps memoh_on_discard_pending and is healed by ReconcileDiscardedOnce.
	//    Start only the underlying River worker so client.reconciler's immediate startup runPass cannot
	//    race ahead and heal the pending row before the explicit pre-reconcile assertion below.
	pendingRes, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: failFirstKey}, &InsertOpts{MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Insert(transient-discard): %v", err)
	}
	if startErr := client.river.Start(ctx); startErr != nil {
		t.Fatalf("client.river.Start: %v", startErr)
	}
	if idleErr := client.WaitUntilIdle(ctx, 10*time.Second); idleErr != nil {
		t.Fatalf("client.WaitUntilIdle: %v", idleErr)
	}
	stopCtx, cancelStop := context.WithTimeout(ctx, 10*time.Second)
	defer cancelStop()
	if stopErr := client.river.Stop(stopCtx); stopErr != nil {
		t.Fatalf("client.river.Stop: %v", stopErr)
	}

	var hasPending bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT metadata ? 'memoh_on_discard_pending' FROM public.river_job WHERE id = $1`,
		pendingRes.JobID,
	).Scan(&hasPending); err != nil || !hasPending {
		t.Fatalf("expected memoh_on_discard_pending after transient OnDiscard failure, got (%v, %v)", hasPending, err)
	}
	healedPending, err := client.ReconcileDiscardedOnce(ctx)
	if err != nil || healedPending != 1 {
		t.Fatalf("ReconcileDiscardedOnce(pending) = (%d, %v), want (1, nil)", healedPending, err)
	}
	var pendingCleared, doneNow bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT NOT (metadata ? 'memoh_on_discard_pending'), metadata ? 'memoh_on_discard_done' FROM public.river_job WHERE id = $1`,
		pendingRes.JobID,
	).Scan(&pendingCleared, &doneNow); err != nil || !pendingCleared || !doneNow {
		t.Fatalf("expected pending cleared and done marked, got (%v, %v, %v)", pendingCleared, doneNow, err)
	}

	// 5. Concurrent two-worker ReconcileDiscardedOnce barrier test: FOR UPDATE SKIP LOCKED + lease prevents double-claim.
	concRes, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: "concurrent-rescued"}, nil)
	if err != nil {
		t.Fatalf("Insert(concurrent-rescued): %v", err)
	}
	if _, err = pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job
		 SET state = 'discarded',
		     attempt = max_attempts,
		     finalized_at = now(),
		     errors = ARRAY[jsonb_build_object('at', now(), 'attempt', max_attempts, 'error', $2::text, 'trace', '')]
		 WHERE id = $1`,
		concRes.JobID,
		riverRescuerErrorMessage,
	); err != nil {
		t.Fatalf("simulate concurrent JobRescuer discard: %v", err)
	}

	barrierArmed.Store(true)
	var wg sync.WaitGroup
	var c1Count, c2Count int
	var c1Err, c2Err error
	wg.Go(func() {
		c1Count, c1Err = client.ReconcileDiscardedOnce(ctx)
	})
	select {
	case <-barrierEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for worker 1 to enter OnDiscard")
	}
	// While worker 1 is mid-OnDiscard (outside the claim tx), worker 2 runs ReconcileDiscardedOnce -> must claim 0!
	c2Count, c2Err = client.ReconcileDiscardedOnce(ctx)
	close(barrierRelease)
	wg.Wait()
	if c1Err != nil || c2Err != nil || c1Count != 1 || c2Count != 0 {
		t.Fatalf("concurrent ReconcileDiscardedOnce = ((%d,%v), (%d,%v)), want ((1,nil), (0,nil))", c1Count, c1Err, c2Count, c2Err)
	}

	// 6. Real PG18 EXPLAIN as role_worker over 1,600+ mixed river_job rows verifying river_job_state_and_finalized_at_index
	//    and zero Seq Scan on river_job.
	if _, err = pools.Worker.RawPool().Exec(
		ctx,
		`INSERT INTO public.river_job (state, attempt, max_attempts, kind, queue, priority, args, metadata, created_at, scheduled_at, finalized_at)
		 SELECT
		     CASE WHEN g <= 1550 THEN 'completed'::public.river_job_state ELSE 'available'::public.river_job_state END,
		     1, 3, 'test.noise', 'default', 1, '{}'::jsonb, '{}'::jsonb,
		     now() - interval '2 hours', now() - interval '2 hours',
		     CASE WHEN g <= 1550 THEN now() - interval '1 hour' ELSE NULL END
		 FROM generate_series(1, 1600) AS g`,
	); err != nil {
		t.Fatalf("seed river_job rows for EXPLAIN: %v", err)
	}
	migConn := td.OpenMigrator(t)
	if _, err = migConn.Exec(ctx, `VACUUM ANALYZE public.river_job`); err != nil {
		t.Fatalf("VACUUM ANALYZE public.river_job: %v", err)
	}

	now := time.Now().UTC()
	var planLines []string
	planTx, err := pools.Worker.RawPool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin EXPLAIN tx: %v", err)
	}
	defer func() { _ = planTx.Rollback(context.WithoutCancel(ctx)) }()
	planRows, err := planTx.Query(
		ctx,
		"EXPLAIN (FORMAT TEXT) "+client.reconciler.claimSQL,
		now.Add(-defaultDiscardReconcileLookback),
		client.reconciler.kinds,
		riverRescuerErrorMessage,
		defaultDiscardReconcileMaxAttempts,
		now,
		defaultDiscardReconcileBatchSize,
		now.Add(defaultDiscardReconcileLease).Format(time.RFC3339Nano),
	)
	if err != nil {
		t.Fatalf("EXPLAIN discardReconciler claimSQL: %v", err)
	}
	for planRows.Next() {
		var line string
		if scanErr := planRows.Scan(&line); scanErr != nil {
			planRows.Close()
			t.Fatalf("scan EXPLAIN line: %v", scanErr)
		}
		planLines = append(planLines, line)
	}
	planRows.Close()
	plan := strings.Join(planLines, "\n")
	if strings.Contains(plan, "Seq Scan on river_job") {
		t.Fatalf("expected index scan on river_job_state_and_finalized_at_index, got Seq Scan:\n%s", plan)
	}
	if !strings.Contains(plan, "river_job_state_and_finalized_at_index") {
		t.Fatalf("expected river_job_state_and_finalized_at_index in EXPLAIN plan:\n%s", plan)
	}

	// The lease expires at equality, but the attempt budget is exclusive.
	at := now.Truncate(time.Microsecond)
	client.reconciler.nowFn = func() time.Time { return at }
	if _, err = pools.Worker.RawPool().Exec(ctx, `INSERT INTO public.river_job
		(kind, queue, state, attempt, max_attempts, finalized_at, args, metadata)
		SELECT $1, 'default', s.state::public.river_job_state, 1, 1, $2::timestamptz, jsonb_build_object('key', b.label),
		       jsonb_build_object('memoh_on_discard_pending', true, 'memoh_on_discard_attempts', b.attempts,
		                          'memoh_on_discard_lease_until', b.expiry)
		FROM (VALUES ('discarded'), ('cancelled')) AS s(state)
		CROSS JOIN (VALUES ('eligible', $3::int-1, $2::timestamptz),
		                   ('exhausted', $3, $2),
		                   ('leased', $3-1, $2+interval '1 microsecond')) AS b(label, attempts, expiry)`,
		(pgReconcileDiscardArgs{}).Kind(), at, client.reconciler.maxAttempts); err != nil {
		t.Fatal(err)
	}
	if n, reconcileErr := client.ReconcileDiscardedOnce(ctx); reconcileErr != nil || n != 2 {
		t.Fatalf("discard boundaries: reconciled=%d err=%v", n, reconcileErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(discardedKeys[max(0, len(discardedKeys)-2):], []string{"eligible", "eligible"}) {
		t.Fatalf("wrong discard claims: %v", discardedKeys)
	}
}

func TestHandleErrorMetadataDropStillReconcilesAndRemoteCancelSnoozePG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	// 1. Simulate a transient DB drop during HandleError (pool=nil so HandleError cannot write
	//    memoh_on_discard_pending directly, AND OnDiscard returns an error): executeRiver's
	//    pre-staged metadata update MUST still be persisted atomically by River JobSetStateDiscarded
	//    so ReconcileDiscardedOnce heals the job cleanly once DB recovers.
	var (
		failOnce       atomic.Int32
		healedCalls    atomic.Int32
		snoozeStarted  = make(chan struct{})
		snoozeOnce     sync.Once
		remoteDiscards atomic.Int32
		remoteErrMu    sync.Mutex
		remoteErr      error
	)
	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterTask(reg, TaskSpec[pgReconcileDiscardArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(jobCtx context.Context, job Job[pgReconcileDiscardArgs]) error {
			if job.Args.Key == "remote-cancel-snooze" {
				snoozeOnce.Do(func() { close(snoozeStarted) })
				<-jobCtx.Done()
				return Snooze(time.Minute)
			}
			return errors.New("business failure on final attempt")
		},
		OnDiscard: func(_ context.Context, job Job[pgReconcileDiscardArgs], lastErr error) error {
			if job.Args.Key == "remote-cancel-snooze" {
				remoteErrMu.Lock()
				remoteErr = lastErr
				remoteErrMu.Unlock()
				remoteDiscards.Add(1)
				return nil
			}
			if failOnce.Add(1) == 1 {
				return errors.New("transient pg drop during HandleError")
			}
			healedCalls.Add(1)
			return nil
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.LeaderElectionDisabled = true

	// Build a River worker whose riverErrorHandler has pool == nil to emulate failed direct DB metadata write during HandleError.
	noPoolRiverCfg, _, err := buildRiverConfigForWorker(nil, reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfigForWorker(nil): %v", err)
	}
	rawClient, err := river.NewClient(riverpgxv5.New(pools.Worker.RawPool()), noPoolRiverCfg)
	if err != nil {
		t.Fatalf("river.NewClient: %v", err)
	}
	blipClient := &Client{river: rawClient}
	blipRes, err := blipClient.Insert(ctx, pgReconcileDiscardArgs{Key: "handle-error-db-blip"}, &InsertOpts{MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Insert(handle-error-db-blip): %v", err)
	}
	if err = blipClient.Start(ctx); err != nil {
		t.Fatalf("blipClient.Start: %v", err)
	}
	if err = blipClient.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("blipClient.WaitUntilIdle: %v", err)
	}

	var hasPending, hasDone bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT metadata ? 'memoh_on_discard_pending', metadata ? 'memoh_on_discard_done' FROM public.river_job WHERE id = $1`,
		blipRes.JobID,
	).Scan(&hasPending, &hasDone); err != nil {
		t.Fatalf("query metadata after HandleError DB blip: %v", err)
	}
	if !hasPending || hasDone {
		t.Fatalf("metadata after HandleError DB blip = (pending=%v, done=%v), want (true, false)", hasPending, hasDone)
	}

	// 2. Remote cancellation while Handle returns Snooze MUST still invoke OnDiscard and mark memoh_on_discard_done.
	snoozeRes, err := blipClient.Insert(ctx, pgReconcileDiscardArgs{Key: "remote-cancel-snooze"}, &InsertOpts{MaxAttempts: 3})
	if err != nil {
		t.Fatalf("Insert(remote-cancel-snooze): %v", err)
	}
	select {
	case <-snoozeStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for remote-cancel-snooze job to start")
	}
	if _, err = rawClient.JobCancel(ctx, snoozeRes.JobID); err != nil {
		t.Fatalf("JobCancel(remote-cancel-snooze): %v", err)
	}
	if err = blipClient.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("blipClient.WaitUntilIdle(remote-cancel): %v", err)
	}
	stopBlip, cancelBlip := context.WithTimeout(ctx, 10*time.Second)
	defer cancelBlip()
	if err = blipClient.Stop(stopBlip); err != nil {
		t.Fatalf("blipClient.Stop: %v", err)
	}

	remoteErrMu.Lock()
	gotRemoteErr := remoteErr
	remoteErrMu.Unlock()
	if remoteDiscards.Load() != 1 || !errors.Is(gotRemoteErr, rivertype.ErrJobCancelledRemotely) {
		t.Fatalf("remote-cancel + snooze OnDiscard = (calls=%d, err=%v), want (1, ErrJobCancelledRemotely)", remoteDiscards.Load(), gotRemoteErr)
	}
	var cancelState string
	var cancelDone bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT state::text, metadata ? 'memoh_on_discard_done' FROM public.river_job WHERE id = $1`,
		snoozeRes.JobID,
	).Scan(&cancelState, &cancelDone); err != nil {
		t.Fatalf("query remote-cancelled job: %v", err)
	}
	if cancelState != string(JobStateCancelled) || !cancelDone {
		t.Fatalf("remote-cancelled job = (state=%q, done=%v), want (cancelled, true)", cancelState, cancelDone)
	}

	// 3. Reconciler backed by live pool heals ONLY the DB-blip job and leaves remote-cancelled job untouched.
	liveClient, err := NewWorkerClient(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(live): %v", err)
	}
	healed, err := liveClient.ReconcileDiscardedOnce(ctx)
	if err != nil || healed != 1 {
		t.Fatalf("ReconcileDiscardedOnce = (%d, %v), want (1, nil)", healed, err)
	}
	if healedCalls.Load() != 1 {
		t.Fatalf("healedCalls = %d, want 1", healedCalls.Load())
	}
	if remoteDiscards.Load() != 1 {
		t.Fatalf("remoteDiscards re-ran unexpectedly: %d", remoteDiscards.Load())
	}
}

func TestRecoverySweeperPoisonPillCooldownPG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	enq, err := NewEnqueuer(pools.Worker)
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}
	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterTask(reg, TaskSpec[pgUniqueJobArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoverySweeper, ScannerID: "test.poison_sweeper"},
		Handle: func(_ context.Context, job Job[pgUniqueJobArgs]) error {
			if job.Args.Key == "cancel-pill" {
				return Cancel(errors.New("permanent poison pill"))
			}
			return errors.New("always fails")
		},
	})
	RegisterFanoutScanner(reg, FanoutSpec[int, string, pgUniqueJobArgs]{
		ID:       "test.poison_sweeper",
		Interval: time.Minute,
		Timeout:  15 * time.Second,
		PageSize: 10,
		MaxEmit:  10,
		Enqueuer: enq,
		ScanPage: func(_ context.Context, _ time.Time, cursor, _ int) ([]string, int, bool, error) {
			if cursor > 0 {
				return nil, cursor, false, nil
			}
			return []string{"discard-pill", "cancel-pill"}, 2, false, nil
		},
		BuildJob: func(item string) (pgUniqueJobArgs, *InsertOpts) {
			return pgUniqueJobArgs{Key: item}, &InsertOpts{MaxAttempts: 1}
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.LeaderElectionDisabled = true

	client, err := NewWorkerClient(pools.Worker, reg, cfg)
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

	// Pass 1 emits both poison pills -> one exhausts into discarded, one cancels into cancelled.
	if err = reg.RunPeriodic(ctx, "test.poison_sweeper"); err != nil {
		t.Fatalf("RunPeriodic #1: %v", err)
	}
	if err = client.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("WaitUntilIdle #1: %v", err)
	}

	// Pass 2 & 3 within the same ByPeriod bucket MUST deduplicate both discarded and cancelled pills!
	if err = reg.RunPeriodic(ctx, "test.poison_sweeper"); err != nil {
		t.Fatalf("RunPeriodic #2: %v", err)
	}
	if err = reg.RunPeriodic(ctx, "test.poison_sweeper"); err != nil {
		t.Fatalf("RunPeriodic #3: %v", err)
	}

	var totalRows int
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT count(*) FROM public.river_job WHERE kind = $1`,
		pgUniqueJobArgs{}.Kind(),
	).Scan(&totalRows); err != nil {
		t.Fatalf("count river_job rows: %v", err)
	}
	if totalRows != 2 {
		t.Fatalf("poison-pill sweeper inserted %d total rows across 3 scans, want exact 2 (deduplicated)", totalRows)
	}
}

func TestFinalAttemptPanicDBOutageStillReconcilesPG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var (
		panicFailOnce atomic.Int32
		healedCalls   atomic.Int32
		nonFinalRuns  atomic.Int32
		nonFinalDisc  atomic.Int32
	)
	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterTask(reg, TaskSpec[pgReconcileDiscardArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(_ context.Context, job Job[pgReconcileDiscardArgs]) error {
			if job.Args.Key == "non-final-panic" {
				if nonFinalRuns.Add(1) == 1 {
					panic("transient panic on attempt 1")
				}
				return nil
			}
			panic("boom on final attempt")
		},
		NextRetry: func(Job[pgReconcileDiscardArgs]) time.Time {
			return time.Now().UTC().Add(10 * time.Millisecond)
		},
		OnDiscard: func(_ context.Context, job Job[pgReconcileDiscardArgs], _ error) error {
			if job.Args.Key == "non-final-panic" {
				nonFinalDisc.Add(1)
				return nil
			}
			if panicFailOnce.Add(1) == 1 {
				return errors.New("transient pg outage during HandlePanic")
			}
			healedCalls.Add(1)
			return nil
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.LeaderElectionDisabled = true

	// Build a worker whose riverErrorHandler has pool == nil to simulate a PG outage during
	// HandlePanic where both OnDiscard and markRiverJobDiscardMetadata fail, while River's
	// BatchCompleter subsequently commits JobSetStateDiscarded with executeRiver's defer-staged metadata.
	noPoolRiverCfg, _, err := buildRiverConfigForWorker(nil, reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfigForWorker(nil): %v", err)
	}
	rawClient, err := river.NewClient(riverpgxv5.New(pools.Worker.RawPool()), noPoolRiverCfg)
	if err != nil {
		t.Fatalf("river.NewClient: %v", err)
	}
	blipClient := &Client{pool: pools.Worker, river: rawClient, schema: defaultSchemaName}

	finalRes, err := blipClient.Insert(ctx, pgReconcileDiscardArgs{Key: "final-attempt-panic"}, &InsertOpts{MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Insert(final-attempt-panic): %v", err)
	}
	nonFinalRes, err := blipClient.Insert(ctx, pgReconcileDiscardArgs{Key: "non-final-panic"}, &InsertOpts{MaxAttempts: 2})
	if err != nil {
		t.Fatalf("Insert(non-final-panic): %v", err)
	}
	if err = blipClient.Start(ctx); err != nil {
		t.Fatalf("blipClient.Start: %v", err)
	}
	if err = blipClient.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("blipClient.WaitUntilIdle #1: %v", err)
	}
	// Wake retryable non-final-panic job so attempt 2 completes deterministically.
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job SET state = 'available', scheduled_at = now() WHERE id = $1 AND state = 'retryable'`,
		nonFinalRes.JobID,
	); execErr != nil {
		t.Fatalf("wake non-final-panic attempt 2: %v", execErr)
	}
	if err = blipClient.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("blipClient.WaitUntilIdle #2: %v", err)
	}
	stopBlip, cancelBlip := context.WithTimeout(ctx, 10*time.Second)
	defer cancelBlip()
	if err = blipClient.Stop(stopBlip); err != nil {
		t.Fatalf("blipClient.Stop: %v", err)
	}

	var finalState string
	var hasPending, hasDone bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT state::text, metadata ? 'memoh_on_discard_pending', metadata ? 'memoh_on_discard_done'
		 FROM public.river_job WHERE id = $1`,
		finalRes.JobID,
	).Scan(&finalState, &hasPending, &hasDone); err != nil {
		t.Fatalf("query final-attempt-panic row: %v", err)
	}
	if finalState != string(JobStateDiscarded) || !hasPending || hasDone {
		t.Fatalf("final-attempt-panic row = (state=%q, pending=%v, done=%v), want (discarded, true, false)",
			finalState, hasPending, hasDone)
	}

	var nonFinalState string
	var nonFinalPending bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT state::text, metadata ? 'memoh_on_discard_pending' FROM public.river_job WHERE id = $1`,
		nonFinalRes.JobID,
	).Scan(&nonFinalState, &nonFinalPending); err != nil {
		t.Fatalf("query non-final-panic row: %v", err)
	}
	if nonFinalState != string(JobStateCompleted) || nonFinalPending || nonFinalDisc.Load() != 0 {
		t.Fatalf("non-final-panic = (state=%q, pending=%v, discards=%d), want (completed, false, 0)",
			nonFinalState, nonFinalPending, nonFinalDisc.Load())
	}

	liveClient, err := NewWorkerClient(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(live): %v", err)
	}
	healed, err := liveClient.ReconcileDiscardedOnce(ctx)
	if err != nil || healed != 1 {
		t.Fatalf("ReconcileDiscardedOnce = (%d, %v), want (1, nil)", healed, err)
	}
	if healedCalls.Load() != 1 {
		t.Fatalf("healedCalls = %d, want 1", healedCalls.Load())
	}
	if again, recErr := liveClient.ReconcileDiscardedOnce(ctx); recErr != nil || again != 0 {
		t.Fatalf("second ReconcileDiscardedOnce = (%d, %v), want (0, nil)", again, recErr)
	}
}

func TestRemoteCancelRaceNonRunningAndRetryJobClearsMetadataPG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var (
		mu             sync.Mutex
		discardedByKey = make(map[string]int)
		discardErrByID = make(map[int64]error)
	)
	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterTask(reg, TaskSpec[pgReconcileDiscardArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(_ context.Context, job Job[pgReconcileDiscardArgs]) error {
			if job.Args.Key == "poll-race-snooze" {
				return Snooze(time.Minute)
			}
			return errors.New("always fails")
		},
		OnDiscard: func(_ context.Context, job Job[pgReconcileDiscardArgs], lastErr error) error {
			mu.Lock()
			discardedByKey[job.Args.Key]++
			discardErrByID[job.ID] = lastErr
			mu.Unlock()
			return nil
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.LeaderElectionDisabled = true

	client, err := NewWorkerClient(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}

	// 1. Non-running CancelJob transitions scheduled -> cancelled with metadata.cancel_attempted_at
	//    and empty errors; ReconcileDiscardedOnce MUST heal OnDiscard with ErrJobCancelledRemotely.
	nonRunRes, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: "non-running-cancel"}, &InsertOpts{
		ScheduledAt: time.Now().UTC().Add(time.Hour),
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("Insert(non-running-cancel): %v", err)
	}
	cancelledInfo, err := client.CancelJob(ctx, nonRunRes.JobID)
	if err != nil || cancelledInfo.State != JobStateCancelled {
		t.Fatalf("CancelJob(non-running) = (%+v, %v), want cancelled", cancelledInfo, err)
	}

	healedNonRun, err := client.ReconcileDiscardedOnce(ctx)
	if err != nil || healedNonRun != 1 {
		t.Fatalf("ReconcileDiscardedOnce(non-running cancel) = (%d, %v), want (1, nil)", healedNonRun, err)
	}
	mu.Lock()
	nonRunCount := discardedByKey["non-running-cancel"]
	nonRunErr := discardErrByID[nonRunRes.JobID]
	mu.Unlock()
	if nonRunCount != 1 || !errors.Is(nonRunErr, rivertype.ErrJobCancelledRemotely) {
		t.Fatalf("non-running cancel OnDiscard = (count=%d, err=%v), want (1, ErrJobCancelledRemotely)", nonRunCount, nonRunErr)
	}

	// 2. Running-job CancelJob racing ahead of PollOnly cancel poll while Handle returns Snooze:
	//    stamping cancel_attempted_at from River's HookWorkEnd runs strictly after taskWorker.Work
	//    returns Snooze (so PollOnly's cancel poller cannot cancel ctx before executeRiver checks
	//    context.Cause) and strictly before JobSetStateIfRunningMany commits, forcing River to
	//    override scheduled -> cancelled without calling HandleError or setting memoh_on_discard_done.
	//    Running a dedicated client without the background reconciler loop also ensures the periodic
	//    reconciler cannot heal the row before the explicit pre-reconcile assertion below.
	raceRes, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: "poll-race-snooze"}, &InsertOpts{MaxAttempts: 3})
	if err != nil {
		t.Fatalf("Insert(poll-race-snooze): %v", err)
	}
	raceRiverCfg, _, err := buildRiverConfigForWorker(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("buildRiverConfigForWorker(race): %v", err)
	}
	var raceHookStamped atomic.Bool
	raceRiverCfg.Hooks = append(raceRiverCfg.Hooks, river.HookWorkEndFunc(func(hookCtx context.Context, job *rivertype.JobRow, workErr error) error {
		if job.ID != raceRes.JobID {
			return workErr
		}
		tag, execErr := pools.Worker.RawPool().Exec(
			hookCtx,
			`UPDATE public.river_job
			 SET metadata = metadata || jsonb_build_object('cancel_attempted_at', $2::text)
			 WHERE id = $1 AND state = 'running'`,
			job.ID,
			time.Now().UTC().Format(time.RFC3339Nano),
		)
		if execErr != nil {
			return execErr
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("stamp cancel_attempted_at updated %d rows, want 1", tag.RowsAffected())
		}
		raceHookStamped.Store(true)
		return workErr
	}))
	raceRawClient, err := river.NewClient(riverpgxv5.New(pools.Worker.RawPool()), raceRiverCfg)
	if err != nil {
		t.Fatalf("river.NewClient(race): %v", err)
	}
	raceClient := &Client{pool: pools.Worker, river: raceRawClient, drainTimeout: cfg.DrainTimeout, schema: defaultSchemaName}
	if err = raceClient.Start(ctx); err != nil {
		t.Fatalf("raceClient.Start: %v", err)
	}
	if err = raceClient.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("raceClient.WaitUntilIdle: %v", err)
	}
	stopRace, cancelRace := context.WithTimeout(ctx, 10*time.Second)
	defer cancelRace()
	if err = raceClient.Stop(stopRace); err != nil {
		t.Fatalf("raceClient.Stop: %v", err)
	}
	if !raceHookStamped.Load() {
		t.Fatal("HookWorkEnd did not stamp cancel_attempted_at on poll-race-snooze")
	}

	var raceState string
	var raceHasCancelAt, raceHasDone bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT state::text, metadata ? 'cancel_attempted_at', metadata ? 'memoh_on_discard_done'
		 FROM public.river_job WHERE id = $1`,
		raceRes.JobID,
	).Scan(&raceState, &raceHasCancelAt, &raceHasDone); err != nil {
		t.Fatalf("query poll-race-snooze row: %v", err)
	}
	if raceState != string(JobStateCancelled) || !raceHasCancelAt || raceHasDone {
		t.Fatalf("poll-race-snooze before reconcile = (state=%q, cancelAt=%v, done=%v), want (cancelled, true, false)",
			raceState, raceHasCancelAt, raceHasDone)
	}

	healedRace, err := client.ReconcileDiscardedOnce(ctx)
	if err != nil || healedRace != 1 {
		t.Fatalf("ReconcileDiscardedOnce(poll-race-snooze) = (%d, %v), want (1, nil)", healedRace, err)
	}
	mu.Lock()
	raceCount := discardedByKey["poll-race-snooze"]
	raceErr := discardErrByID[raceRes.JobID]
	mu.Unlock()
	if raceCount != 1 || !errors.Is(raceErr, rivertype.ErrJobCancelledRemotely) {
		t.Fatalf("poll-race-snooze OnDiscard = (count=%d, err=%v), want (1, ErrJobCancelledRemotely)", raceCount, raceErr)
	}

	// 3. Client.RetryJob on a previously reconciled job MUST strip all memoh_on_discard_* metadata
	//    atomically so a subsequent discard runs OnDiscard cleanly again.
	retryRes, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: "retry-clears-meta"}, &InsertOpts{MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Insert(retry-clears-meta): %v", err)
	}
	if err = client.Start(ctx); err != nil {
		t.Fatalf("client.Start(retry1): %v", err)
	}
	if err = client.WaitUntilIdle(ctx, 10*time.Second); err != nil {
		t.Fatalf("WaitUntilIdle(retry1): %v", err)
	}
	stopRetry1, cancelRetry1 := context.WithTimeout(ctx, 10*time.Second)
	defer cancelRetry1()
	if err = client.Stop(stopRetry1); err != nil {
		t.Fatalf("client.Stop(retry1): %v", err)
	}

	retriedInfo, err := client.RetryJob(ctx, retryRes.JobID)
	if err != nil || retriedInfo.State != JobStateAvailable {
		t.Fatalf("RetryJob = (%+v, %v), want available", retriedInfo, err)
	}
	if hasDiscardReconcileMetadata(retriedInfo.Metadata) {
		t.Fatalf("RetryJob returned stale discard metadata: %s", string(retriedInfo.Metadata))
	}
	var stillHasDiscardMeta bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT metadata ?| ARRAY['memoh_on_discard_done','memoh_on_discard_pending','memoh_on_discard_at','memoh_on_discard_attempts','memoh_on_discard_lease_until']
		 FROM public.river_job WHERE id = $1`,
		retryRes.JobID,
	).Scan(&stillHasDiscardMeta); err != nil || stillHasDiscardMeta {
		t.Fatalf("expected all discard metadata cleared after RetryJob, got (%v, %v)", stillHasDiscardMeta, err)
	}

	// Simulate the retried job being rescued directly by JobRescuer -> reconciler MUST heal it again!
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job
		 SET state = 'discarded',
		     attempt = max_attempts,
		     finalized_at = now(),
		     errors = array_append(errors, jsonb_build_object('at', now(), 'attempt', max_attempts, 'error', $2::text, 'trace', ''))
		 WHERE id = $1`,
		retryRes.JobID,
		riverRescuerErrorMessage,
	); execErr != nil {
		t.Fatalf("simulate JobRescuer on retried job: %v", execErr)
	}
	healedRetried, err := client.ReconcileDiscardedOnce(ctx)
	if err != nil || healedRetried != 1 {
		t.Fatalf("ReconcileDiscardedOnce(after RetryJob) = (%d, %v), want (1, nil)", healedRetried, err)
	}
	mu.Lock()
	retryDiscardCount := discardedByKey["retry-clears-meta"]
	mu.Unlock()
	if retryDiscardCount != 2 {
		t.Fatalf("retry-clears-meta OnDiscard count = %d, want 2 (initial discard + post-RetryJob discard)", retryDiscardCount)
	}

	// 4. RetryJobTx also clears discard metadata atomically inside a caller transaction.
	if txErr := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		txRetried, rErr := client.RetryJobTx(txCtx, tx, retryRes.JobID)
		if rErr != nil {
			return rErr
		}
		if txRetried.State != JobStateAvailable {
			return fmt.Errorf("RetryJobTx state = %s, want available", txRetried.State)
		}
		if hasDiscardReconcileMetadata(txRetried.Metadata) {
			return fmt.Errorf("RetryJobTx left stale discard metadata: %s", string(txRetried.Metadata))
		}
		return nil
	}); txErr != nil {
		t.Fatalf("RetryJobTx metadata cleanup failed: %v", txErr)
	}
}

func TestRetryJobRacingDiscardReconcilerFencesMarkDoneAndEPQPG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	td := jobsCluster.NewDatabase(t)
	pools := td.OpenRolePools(t)

	var (
		discardCalls atomic.Int32
		barrierArmed atomic.Bool
		enteredCh    = make(chan struct{}, 1)
		releaseCh    = make(chan struct{})
	)
	reg := NewRegistry()
	reg.DefineQueue(QueueDefault, 2)
	RegisterTask(reg, TaskSpec[pgReconcileDiscardArgs]{
		Timeout:  15 * time.Second,
		Recovery: Recovery{Kind: RecoveryOnDiscard},
		Handle: func(context.Context, Job[pgReconcileDiscardArgs]) error {
			return errors.New("handler fail")
		},
		OnDiscard: func(context.Context, Job[pgReconcileDiscardArgs], error) error {
			discardCalls.Add(1)
			if barrierArmed.CompareAndSwap(true, false) {
				enteredCh <- struct{}{}
				<-releaseCh
			}
			return nil
		},
	})

	cfg := DefaultWorkerConfig()
	cfg.FetchPollInterval = 25 * time.Millisecond
	cfg.FetchCooldown = 10 * time.Millisecond
	cfg.DrainTimeout = 5 * time.Second
	cfg.LeaderElectionDisabled = true

	client, err := NewWorkerClient(pools.Worker, reg, cfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}

	// 1. Seed a JobRescuer-discarded job and pause discardReconciler mid-OnDiscard while
	//    Client.RetryJob transitions the job back to available and strips memoh_on_discard_*.
	//    Stale markDone MUST be fenced (0 rows affected) so memoh_on_discard_done is NEVER
	//    stamped onto the live retried job, and a subsequent discard MUST still reconcile.
	res, err := client.Insert(ctx, pgReconcileDiscardArgs{Key: "retry-markdone-race"}, &InsertOpts{MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job
		 SET state = 'discarded',
		     attempt = max_attempts,
		     finalized_at = now() - interval '1 second',
		     errors = ARRAY[jsonb_build_object('at', now(), 'attempt', max_attempts, 'error', $2::text, 'trace', '')]
		 WHERE id = $1`,
		res.JobID,
		riverRescuerErrorMessage,
	); execErr != nil {
		t.Fatalf("seed JobRescuer discard #1: %v", execErr)
	}

	barrierArmed.Store(true)
	var (
		wg        sync.WaitGroup
		raceCount int
		raceErr   error
	)
	wg.Go(func() {
		raceCount, raceErr = client.ReconcileDiscardedOnce(ctx)
	})
	select {
	case <-enteredCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for reconciler to enter OnDiscard")
	}

	retried, err := client.RetryJob(ctx, res.JobID)
	if err != nil || retried.State != JobStateAvailable {
		close(releaseCh)
		wg.Wait()
		t.Fatalf("RetryJob during in-flight OnDiscard = (%+v, %v), want available", retried, err)
	}
	if hasDiscardReconcileMetadata(retried.Metadata) {
		close(releaseCh)
		wg.Wait()
		t.Fatalf("RetryJob left discard metadata: %s", string(retried.Metadata))
	}

	close(releaseCh)
	wg.Wait()
	if raceErr != nil || raceCount != 0 {
		t.Fatalf("fenced ReconcileDiscardedOnce = (%d, %v), want (0, nil)", raceCount, raceErr)
	}

	var liveState string
	var liveHasDiscardMeta bool
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT state::text,
		        metadata ?| ARRAY['memoh_on_discard_done','memoh_on_discard_pending','memoh_on_discard_at','memoh_on_discard_attempts','memoh_on_discard_lease_until']
		 FROM public.river_job WHERE id = $1`,
		res.JobID,
	).Scan(&liveState, &liveHasDiscardMeta); err != nil {
		t.Fatalf("query retried row after stale markDone: %v", err)
	}
	if liveState != string(JobStateAvailable) || liveHasDiscardMeta {
		t.Fatalf("stale markDone clobbered live retried row: state=%q hasDiscardMeta=%v", liveState, liveHasDiscardMeta)
	}

	// Simulate the retried lifecycle discarding again via JobRescuer -> reconciler MUST heal it cleanly.
	if _, execErr := pools.Worker.RawPool().Exec(
		ctx,
		`UPDATE public.river_job
		 SET state = 'discarded',
		     attempt = max_attempts,
		     finalized_at = now(),
		     errors = array_append(errors, jsonb_build_object('at', now(), 'attempt', max_attempts, 'error', $2::text, 'trace', ''))
		 WHERE id = $1`,
		res.JobID,
		riverRescuerErrorMessage,
	); execErr != nil {
		t.Fatalf("seed JobRescuer discard #2: %v", execErr)
	}
	// A stale lease token must also be fenced (0 rows affected) before the real reconciler claims and marks done.
	var discard2FinalizedAt time.Time
	if err = pools.Worker.RawPool().QueryRow(
		ctx,
		`SELECT finalized_at FROM public.river_job WHERE id = $1`,
		res.JobID,
	).Scan(&discard2FinalizedAt); err != nil {
		t.Fatalf("read discard #2 finalized_at: %v", err)
	}
	staleMarked, staleErr := client.reconciler.markDone(ctx, res.JobID, &discard2FinalizedAt, "2020-01-01T00:00:00Z")
	if staleErr != nil || staleMarked {
		t.Fatalf("markDone with stale lease = (%v, %v), want (false, nil)", staleMarked, staleErr)
	}
	healedSecond, err := client.ReconcileDiscardedOnce(ctx)
	if err != nil || healedSecond != 1 {
		t.Fatalf("ReconcileDiscardedOnce after retried discard = (%d, %v), want (1, nil)", healedSecond, err)
	}
	if got := discardCalls.Load(); got != 2 {
		t.Fatalf("total OnDiscard calls across initial + retried discard = %d, want 2", got)
	}

	// 2. Verify PG18 EXPLAIN plan on claimSQL keeps river_job_state_and_finalized_at_index (zero Seq Scan)
	//    AND retains state/finalized_at EPQ re-check filters inside the LockRows scan on river_job.
	if _, err = pools.Worker.RawPool().Exec(
		ctx,
		`INSERT INTO public.river_job (state, attempt, max_attempts, kind, queue, priority, args, metadata, created_at, scheduled_at, finalized_at)
		 SELECT
		     CASE WHEN g <= 1550 THEN 'completed'::public.river_job_state ELSE 'available'::public.river_job_state END,
		     1, 3, 'test.noise', 'default', 1, '{}'::jsonb, '{}'::jsonb,
		     now() - interval '2 hours', now() - interval '2 hours',
		     CASE WHEN g <= 1550 THEN now() - interval '1 hour' ELSE NULL END
		 FROM generate_series(1, 1600) AS g`,
	); err != nil {
		t.Fatalf("seed noise rows for EPQ EXPLAIN: %v", err)
	}
	migConn := td.OpenMigrator(t)
	if _, err = migConn.Exec(ctx, `VACUUM ANALYZE public.river_job`); err != nil {
		t.Fatalf("VACUUM ANALYZE public.river_job: %v", err)
	}

	now := time.Now().UTC()
	planTx, err := pools.Worker.RawPool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin EXPLAIN tx: %v", err)
	}
	defer func() { _ = planTx.Rollback(context.WithoutCancel(ctx)) }()
	planRows, err := planTx.Query(
		ctx,
		"EXPLAIN (FORMAT TEXT) "+client.reconciler.claimSQL,
		now.Add(-defaultDiscardReconcileLookback),
		client.reconciler.kinds,
		riverRescuerErrorMessage,
		defaultDiscardReconcileMaxAttempts,
		now,
		defaultDiscardReconcileBatchSize,
		now.Add(defaultDiscardReconcileLease).Format(time.RFC3339Nano),
	)
	if err != nil {
		t.Fatalf("EXPLAIN claimSQL: %v", err)
	}
	var planLines []string
	for planRows.Next() {
		var line string
		if scanErr := planRows.Scan(&line); scanErr != nil {
			planRows.Close()
			t.Fatalf("scan EXPLAIN line: %v", scanErr)
		}
		planLines = append(planLines, line)
	}
	planRows.Close()
	plan := strings.Join(planLines, "\n")
	if strings.Contains(plan, "Seq Scan on river_job") {
		t.Fatalf("expected index scan on river_job, got Seq Scan:\n%s", plan)
	}
	if !strings.Contains(plan, "river_job_state_and_finalized_at_index") {
		t.Fatalf("expected river_job_state_and_finalized_at_index in EXPLAIN:\n%s", plan)
	}
	if !strings.Contains(plan, "LockRows") || !strings.Contains(plan, "finalized_at IS NOT NULL") || !strings.Contains(plan, "{discarded,cancelled}") {
		t.Fatalf("expected LockRows EPQ re-check predicates (finalized_at IS NOT NULL + state IN discarded/cancelled) in EXPLAIN:\n%s", plan)
	}
}
