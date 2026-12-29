package bootstrap_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// Keep the turn alive after cancellation until the assembly has closed.
type blockedTurnResolver struct {
	entered chan context.Context
	release chan struct{}
}

func (r *blockedTurnResolver) ResolveTarget(ctx context.Context, _ uuid.UUID, _ llm.ProviderID) (spi.ResolvedTarget, bool, error) {
	select {
	case r.entered <- ctx:
		<-r.release
	case <-r.release:
	}
	return spi.ResolvedTarget{}, true, context.Canceled
}

func TestAgentWorkerAssemblyCloseAfterTurnDrainTimeout(t *testing.T) {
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
	cfg.AgentWorker.DrainTimeout = 200 * time.Millisecond
	if err := jobs.MigrateWithConfig(ctx, mig, cfg.AgentWorker.WakeupConfig().RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatal(err)
	}
	pools := testDB.OpenRolePools(t)
	queue, err := jobs.NewEnqueuer(pools.App, jobs.WithSchema(cfg.AgentWorker.WakeupRiverSchema))
	if err != nil {
		t.Fatal(err)
	}
	api := agentsession.New(cfg.LLMRequests, agentsession.Dependencies{
		Pool: pools.App, Redis: cache, WakeupEnqueuer: queue,
	})
	t.Cleanup(api.DrainObservers)
	actor, tenant := uuid.NewV7(), uuid.NewV7()
	member := authctxtest.WithCustomer(ctx, actor, tenant, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)
	provider, err := api.Providers().CreateProvider(member, llm.CreateProviderInput{
		TenantID: tenant, DisplayName: "Drain test", AuthMode: llm.AuthModeNone,
		Config: llm.ResponsesConfig{BaseURL: "https://provider.invalid", DefaultModel: "local"},
		Models: []llm.ModelSpec{{ID: "local", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, submitErr := api.Operator().SubmitControl(member, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: uuid.NewV7().String(), MessageID: uuid.NewV7().String(),
		Action: &op.InputCommand{ProviderID: provider.ID, Model: "local", Text: "ping"},
	}); submitErr != nil {
		t.Fatal(submitErr)
	}
	gate := &blockedTurnResolver{entered: make(chan context.Context), release: make(chan struct{})}
	worker, err := bootstrap.AssembleAgentWorker(cfg, bootstrap.AgentWorkerDeps{
		Pool: pools.Worker, Redis: cache, Extension: spi.Extension{TargetResolver: gate},
	})
	if err != nil {
		t.Fatal(err)
	}
	drain, err := worker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(gate.release)
		join, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = drain.Wait(join)
		// The join must finish, but the late handoff still reports the original deadline.
		if stopErr := worker.AgentSession.StopTurns(join); join.Err() != nil || !errors.Is(stopErr, context.DeadlineExceeded) {
			t.Errorf("released turn: join=%v handoff=%v, want completed join and expired handoff", join.Err(), stopErr)
		}
	})
	select {
	case turnCtx := <-gate.entered:
		if waitErr := drain.Wait(ctx); !errors.Is(waitErr, context.DeadlineExceeded) {
			t.Fatalf("worker drain returned %v, want deadline exceeded", waitErr)
		}
		if turnCtx.Err() == nil {
			t.Fatal("worker drain did not cancel the active turn")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not reach target resolution")
	}
	started := time.Now()
	if closeErr := worker.Close(); closeErr != nil {
		t.Fatalf("close after drain timeout: %v", closeErr)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("Close took %v after the drain deadline", elapsed)
	}
}
