package bootstrap_test

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestAgentWatchdogStartupPostgres18(t *testing.T) {
	dbtest.RequirePostgres(t)
	testDB := ossBootstrapCluster.NewDatabase(t)
	mig := db.DefaultMigrateConfig()
	mig.DSN = config.NewSecret(testDB.Migrator)
	if err := bootstrap.RunMigrations(t.Context(), mig); err != nil {
		t.Fatal(err)
	}
	worker := testDB.OpenRolePool(t, dbtest.RoleWorker, 4)
	app := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 4)
	t.Run("standalone", func(t *testing.T) { checkWatchdogStart(t, worker, false) })
	t.Run("embedded_worker", func(t *testing.T) { checkWatchdogStart(t, worker, true) })
	t.Run("embedded_shared_pool", func(t *testing.T) { checkWatchdogStart(t, app, true) })
}

func checkWatchdogStart(t *testing.T, pool *db.Pool, embedded bool) {
	t.Helper()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	cfg := bootstrap.DefaultAllInOneConfig()
	cfg.Env = "production"
	cfg.AgentWorker.WakeupWorkers = 1
	wdCfg := cfg.ToAgentWatchdogConfig()
	wdCfg.AgentWatchdog.Interval = 20 * time.Millisecond
	var polls atomic.Int32
	before := pool.RawPool().Stat().AcquireCount()
	wd, err := bootstrap.AssembleAgentWatchdog(wdCfg, bootstrap.AgentWatchdogDeps{
		Pool: pool, Redis: client, Now: func() time.Time {
			polls.Add(1)
			return time.Now()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wd.Close() })
	var drainer *jobs.DrainStop
	if embedded {
		host, hostErr := bootstrap.Assemble(bootstrap.DefaultAPIConfig(), bootstrap.InfraDeps{})
		if hostErr != nil {
			t.Fatal(hostErr)
		}
		t.Cleanup(func() { _ = host.Close() })
		worker, workerErr := bootstrap.AssembleAgentWorker(cfg.ToAgentWorkerConfig(), bootstrap.AgentWorkerDeps{Pool: pool, Redis: client, WorkspaceOperations: host.WorkspaceOperations})
		if workerErr != nil {
			t.Fatal(workerErr)
		}
		t.Cleanup(func() { _ = worker.Close() })
		drainer, err = worker.StartWithWatchdog(ctx, wd)
	} else {
		drainer, err = wd.Start(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for (!wd.Watchdog.Ready() || polls.Load() < 2) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	ready := wd.Watchdog.Ready()
	if err = drainer.Wait(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if !ready || wd.Watchdog.Ready() || polls.Load() < 2 {
		t.Fatalf("unexpected readiness or poll count: ready=%t polls=%d", ready, polls.Load())
	}
	// In embedded mode the River consumer also uses this pool.
	if acquired := pool.RawPool().Stat().AcquireCount() - before; !embedded && acquired != 0 {
		t.Fatalf("idle watchdog acquired %d PostgreSQL connections during startup and polling", acquired)
	}
}
