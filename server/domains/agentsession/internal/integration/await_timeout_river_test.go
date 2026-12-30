package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

const awaitRiverSchema = "await_river_jobs"

type countingScheduler struct{}

type registrationScheduler struct {
	*agentjobs.AwaitTimeoutEnqueuer
	prepared atomic.Bool
	injected atomic.Bool
	failLong bool
	failPark bool
}

type suppressCompletionRelayEnqueuer struct {
	kerneljobs.Enqueuer
}

type blockingOnceSystemReadPool struct {
	eventbus.EventsTransactor
	entered     chan struct{}
	blockFirst  atomic.Bool
	blockAlways atomic.Bool
}

type drainWaitReads struct {
	db.TenantTransactor
	tenant  uuid.UUID
	count   atomic.Int32
	blockAt int32
	blocked chan struct{}
}

func (p *drainWaitReads) WithinTenantRead(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Reader) error) error {
	if tenant == p.tenant && p.count.Add(1) == p.blockAt {
		close(p.blocked)
		<-ctx.Done()
		return ctx.Err()
	}
	return p.TenantTransactor.WithinTenantRead(ctx, tenant, fn)
}

func seedParkedAwaitSession(
	ctx context.Context,
	t *testing.T,
	pool *db.Pool,
	st *store.Store,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	instanceID string,
	timeoutAt time.Time,
	now time.Time,
) {
	t.Helper()
	argsJSON, err := json.Marshal(struct {
		Message string `json:"message"`
		Timeout int64  `json:"timeout"`
	}{
		Message: "wait for " + instanceID,
		Timeout: max(int64(timeoutAt.Sub(now).Seconds()), 1),
	})
	if err != nil {
		t.Fatalf("marshal await args: %v", err)
	}
	metaJSON, err := domain.EncodeAwaitMeta(domain.AwaitMeta{
		Message: "wait for " + instanceID,
	})
	if err != nil {
		t.Fatalf("EncodeAwaitMeta: %v", err)
	}
	call := domain.PendingToolCall{
		InstanceID: instanceID,
		CallID:     "call_" + instanceID,
		Name:       domain.AwaitEventToolName,
		Kind:       domain.PendingCallKindAwaitEvent,
		Arguments:  argsJSON,
		AwaitMeta:  metaJSON,
		TimeoutAt:  &timeoutAt,
	}
	seedStoppedTurn(ctx, t, pool, st, tenantID, sessionID, now, "mock-model", "start wait",
		store.CommitInput{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}})
}

func seedStoppedTurn(
	ctx context.Context, t *testing.T, pool *db.Pool, st *store.Store,
	tenantID uuid.UUID, sessionID public.SessionID, now time.Time,
	model, prompt string, reply ...store.CommitInput,
) store.AppendCommitGroupResult {
	t.Helper()
	var res store.AppendCommitGroupResult
	if err := pool.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{
			ID: sessionID, TenantID: tenantID, Now: now,
		}); err != nil {
			return err
		}
		openSess, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID: tenantID, SessionID: sessionID, Now: now,
		})
		if err != nil {
			return err
		}
		res1, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     openSess.Fence(),
			Commits: []store.CommitInput{
				{
					Payload: domain.LlmSettingsSnapshotPayload{
						ProviderID: llm.NewProviderID(),
						Protocol:   llm.ProtocolResponses,
						Model:      model,
					},
				},
				{
					Payload: domain.UserMessagePayload{
						Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: prompt}},
					},
				},
			},
			Now: now,
		})
		if err != nil {
			return err
		}
		openSess.HeadCommitIndex = res1.CommitIndex
		// A final answer closes its own turn, as the worker does with an empty queue.
		_, answered := reply[len(reply)-1].Payload.(domain.CompletedSuccessPayload)
		res, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     openSess.Fence(),
			CloseTurn: answered,
			Commits:   reply,
			Now:       now,
		})
		if err != nil || answered {
			return err
		}
		openSess.HeadCommitIndex = res.CommitIndex
		_, err = st.StopTurn(txCtx, tx, store.StopTurnParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     openSess.Fence(),
			Now:       now,
		})
		return err
	}); err != nil {
		t.Fatalf("seed stopped turn %s: %v", sessionID, err)
	}
	return res
}

func seedCompleteTurn(
	ctx context.Context, t *testing.T, pool *db.Pool, st *store.Store,
	tenantID uuid.UUID, sessionID public.SessionID, now time.Time, model string,
) {
	t.Helper()
	res := seedStoppedTurn(ctx, t, pool, st, tenantID, sessionID, now, model, "hi",
		store.CommitInput{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}}},
		store.CommitInput{Payload: domain.CompletedSuccessPayload{}},
	)
	if len(res.CompletionIntents) != 1 || res.CompletionIntents[0].Operation != domain.CompletionOpComplete {
		t.Fatalf("expected 1 Complete intent, got %+v", res.CompletionIntents)
	}
}

func requireRelayedCompletion(ctx context.Context, t *testing.T, env dualTestEnv, tenantID uuid.UUID, sessionID public.SessionID, seq int64, occurred bool) {
	t.Helper()
	id := mustCompletionEventID(t, sessionID).String()
	var ev domain.DynamicEvent
	var found bool
	err := env.EventPool.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		ev, found, readErr = store.NewEventStore().GetEvent(rCtx, r, tenantID, id)
		return readErr
	})
	if err != nil || !found || ev.CompletionSeq == nil || *ev.CompletionSeq != seq || ev.Occurred() != occurred {
		t.Fatalf("relayed %s = (%+v, found=%t, %v), want seq=%d occurred=%t", id, ev, found, err, seq, occurred)
	}
}

func newAwaitRiverEnqueuer(t *testing.T, env dualTestEnv) *agentjobs.AwaitTimeoutEnqueuer {
	t.Helper()
	return agentjobs.NewAwaitTimeoutEnqueuer(newAwaitRiverQueue(t, env))
}

func newAwaitRiverQueue(t *testing.T, env dualTestEnv) kerneljobs.Enqueuer {
	t.Helper()
	wakeupCfg := agentsession.DefaultWakeupConfig()
	wakeupCfg.WakeupRiverSchema = awaitRiverSchema
	return newRiverQueue(t, env, wakeupCfg)
}

func newRiverQueue(t *testing.T, env dualTestEnv, wakeupCfg agentsession.WakeupConfig) kerneljobs.Enqueuer {
	t.Helper()
	ctx := t.Context()
	if err := kerneljobs.MigrateWithConfig(ctx, migrateConfigFor(env.PrimaryDB), wakeupCfg.RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatalf("migrate river: %v", err)
	}
	enqueuer, err := kerneljobs.NewEnqueuer(env.PrimaryPools.Worker, kerneljobs.WithSchema(wakeupCfg.WakeupRiverSchema))
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}
	return enqueuer
}

func TestDeliveryDrainInterruptsDiscoveryAndFirstPush(t *testing.T) {
	env := openDualTestEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pool := &blockingOnceSystemReadPool{EventsTransactor: env.EventPool, entered: make(chan struct{}, 1)}
	pool.blockFirst.Store(true)
	wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), InstanceID: "first"}
	const id = "terminal:drain-push:exited"
	t1 := time.Now().UTC().Truncate(time.Microsecond)
	bus := eventbus.New(env.EventPool, nil, nil, eventbus.Config{Now: func() time.Time { return t1 }})
	registerPendingWait(ctx, t, bus, wait, t1.Add(time.Hour), id)
	if _, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: wait.TenantID, EventID: id}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	push := turncontrol.NewSystemDeliverer(turns, func(c context.Context, _ domain.WakeupRequest) error {
		close(entered)
		<-c.Done()
		return c.Err()
	})
	worker := eventbus.NewDeliveryWorker(pool, nil, push, pendingWaitChecker, eventbus.DeliveryWorkerConfig{Now: func() time.Time { return t1 }})
	var gc sweep.Cursor[store.ExpiredEventCursor]
	var delivery sweep.Cursor[store.EventListenerCursor]
	var wg sync.WaitGroup
	wg.Go(func() {
		r, err := worker.RunGC(ctx, &gc)
		if err != nil || !r.PausedAtCursor || r.Pages != 0 || !gc.Cutoff.IsZero() {
			t.Errorf("interrupted GC read: %+v %+v %v", r, gc, err)
		}
	})
	select {
	case <-pool.entered:
	case <-ctx.Done():
		wg.Wait()
		t.Fatal(ctx.Err())
	}
	wg.Go(func() {
		r, err := worker.SweepListeners(ctx, &delivery)
		if err != nil || !r.PausedAtCursor || r.OccurredDeliveryErrors != 0 || delivery.After != nil || !delivery.Cutoff.Equal(t1) {
			t.Errorf("interrupted push: %+v %+v %v", r, delivery, err)
		}
	})
	select {
	case <-entered:
	case <-ctx.Done():
		wg.Wait()
		t.Fatal(ctx.Err())
	}
	started := time.Now()
	worker.BeginDrain()
	wg.Wait()
	if elapsed := time.Since(started); elapsed >= 3*time.Second || ctx.Err() != nil {
		t.Fatalf("maintenance dispatch exceeded soft drain: %v, parent=%v", elapsed, ctx.Err())
	}
	var dispatched int
	retry := turncontrol.NewSystemDeliverer(turns, func(context.Context, domain.WakeupRequest) error {
		dispatched++
		return nil
	})
	key := store.TurnKey{TenantID: wait.TenantID, SessionID: wait.SessionID}
	ctrl := turncontrol.EventReadyControl{InstanceID: wait.InstanceID, EventID: id}
	if err := retry.DeliverEventReady(ctx, key, ctrl); err != nil || dispatched != 1 {
		t.Fatalf("redeliver after interrupted dispatch: calls=%d err=%v", dispatched, err)
	}
	if snap, err := turns.Inspect(ctx, key); err != nil || len(snap.Pending) != 1 {
		t.Fatalf("redelivery should reuse the admitted head: %+v %v", snap, err)
	}
	worker.BeginDrain()
	if r, err := worker.SweepListeners(ctx, &delivery); err != nil || !r.PausedAtCursor || r.Pages != 0 {
		t.Fatalf("late work after drain: %+v %v", r, err)
	}
	assertFirstPushHandoff(t, env.EventPool, delivery, wait, id, t1)
	cancel()
	if _, err := worker.RunGC(ctx, &gc); !errors.Is(err, context.Canceled) {
		t.Fatalf("parent cancellation lost: %v", err)
	}
}

func assertFirstPushHandoff(t *testing.T, pool *db.Pool, pos sweep.Cursor[store.EventListenerCursor], wait domain.EventWaitKey, id string, t1 time.Time) {
	t.Helper()
	if pos.Cutoff.IsZero() || !pos.Cutoff.Equal(t1) || pos.After != nil {
		t.Fatalf("first push checkpoint: %+v, want cutoff %v without seek key", pos, t1)
	}
	clock := func() time.Time { return t1.Add(time.Minute) }
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: clock})
	wait.InstanceID = "late"
	if hit, err := bus.RegisterAndRead(t.Context(), eventbus.RegisterAndReadRequest{
		Wait: wait, EventIDs: []string{id}, TimeoutAt: t1.Add(time.Hour),
	}); err != nil || !hit.Occurred {
		t.Fatalf("late listener on same event: %+v %v", hit, err)
	}
	var pushed []string
	push := &recordingDelivery{onDeliver: func(_ store.TurnKey, ctrl turncontrol.EventReadyControl) {
		pushed = append(pushed, ctrl.InstanceID)
	}}
	successor := eventbus.NewDeliveryWorker(pool, nil, push, pendingWaitChecker, eventbus.DeliveryWorkerConfig{Now: clock})
	for _, want := range []string{"first", "first,late"} {
		pushed = nil
		r, err := successor.SweepListeners(t.Context(), &pos)
		if err != nil || r.PausedAtCursor || strings.Join(pushed, ",") != want || r.Scanned != len(pushed) {
			t.Fatalf("successor pushed %v, want %s: %+v %v", pushed, want, r, err)
		}
	}
}

func TestEventMaintenanceWorkerDrainWhileBlocked(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	cfg := agentsession.DefaultWakeupConfig()
	cfg.WakeupRiverSchema = awaitRiverSchema
	queue := newRiverQueue(t, env, cfg)
	redisClient := redistest.Connect(t).NewClient(t)
	tenant, session := uuid.NewV7(), public.NewSessionID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedPrimaryAwaitSession(ctx, t, env, tenant, session, "a", now.Add(time.Hour), now)
	bus := eventbus.New(env.EventPool, nil, nil, eventbus.Config{})
	for _, instance := range []string{"a", "b", "c"} {
		registerPendingWait(ctx, t, bus, domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: instance}, now.Add(time.Hour), "terminal:drain:exited")
	}
	reads := &drainWaitReads{TenantTransactor: env.PrimaryPools.Worker, tenant: tenant, blockAt: 2, blocked: make(chan struct{})}
	start := func() (*agentsession.Module, *kerneljobs.DrainStop) {
		t.Helper()
		mod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Worker: true, Pool: env.PrimaryPools.Worker, AgentEventsPool: env.EventPool,
			TenantTx: reads, Redis: redisClient, WakeupConfig: cfg, WakeupEnqueuer: queue,
		})
		base := kerneljobs.DefaultWorkerConfig()
		base.FetchPollInterval, base.FetchCooldown = 50*time.Millisecond, 25*time.Millisecond
		stop, err := mod.StartWakeupWorker(ctx, base)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if stopErr := stop.Wait(context.WithoutCancel(ctx)); stopErr != nil {
				t.Errorf("join drain: %v", stopErr)
			}
		})
		return mod, stop
	}
	first, stop := start()
	select {
	case <-reads.blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("maintenance did not reach second listener")
	}
	// The only way out of the second check is cancellation. A soft stop
	// must save the first key without cancelling River's own job context.
	stop.Start(ctx)
	if err := stop.Wait(ctx); err != nil {
		t.Fatalf("blocked worker drain: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	conn := env.PrimaryDB.OpenMigrator(t)
	var jobID int64
	var key string
	if err := conn.QueryRow(ctx, `SELECT id, metadata #>> '{output,After,Key}' FROM await_river_jobs.river_job
        WHERE args->>'ticker_id'='agentsession.event_delivery' AND state IN ('scheduled','available')
          AND metadata->>'snoozes'='1' AND attempt=0 AND COALESCE(cardinality(errors),0)=0`).Scan(&jobID, &key); err != nil || key != session.UUID().String()+":a" || reads.count.Load() != 2 {
		t.Fatalf("checkpoint: %q reads=%d err=%v", key, reads.count.Load(), err)
	}
	successor, _ := start()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var done bool
		if err := conn.QueryRow(ctx, `SELECT state='completed' AND COALESCE(cardinality(errors),0)=0 FROM await_river_jobs.river_job WHERE id=$1`, jobID).Scan(&done); err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("successor did not finish the same job")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := successor.Close(); err != nil {
		t.Fatal(err)
	}
	if n := reads.count.Load(); n != 4 {
		t.Fatalf("wait reads = %d, want a,b then b,c", n)
	}
	for instance, want := range map[string]int64{"a": 1, "b": 0, "c": 0} {
		wait := domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: instance}
		if n := countWaitListeners(ctx, t, env.EventPool, wait); n != want {
			t.Fatalf("%s listeners=%d want %d", instance, n, want)
		}
	}
}

func TestEventMaintenanceWithSlowWakeupPolling(t *testing.T) {
	env := openDualTestEnv(t)
	wakeup := agentsession.DefaultWakeupConfig()
	wakeup.WakeupRiverSchema = awaitRiverSchema
	mod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Worker: true, Pool: env.PrimaryPools.Worker, AgentEventsPool: env.EventPool,
		Redis: redistest.Connect(t).NewClient(t), WakeupConfig: wakeup, WakeupEnqueuer: newRiverQueue(t, env, wakeup),
	})
	t.Cleanup(func() { _ = mod.Close() })
	base := kerneljobs.DefaultWorkerConfig()
	base.FetchPollInterval, base.FetchCooldown = 3*time.Second, 2*time.Second
	cfg, reg := mod.WakeupWorkerConfig(base), mod.BuildWakeupRegistry()
	if cfg.FetchPollInterval != base.FetchPollInterval || cfg.FetchCooldown != base.FetchCooldown {
		t.Fatalf("wakeup polling changed: %v/%v", cfg.FetchPollInterval, cfg.FetchCooldown)
	}
	if q := reg.QueueConfigs()["agentcore_event_maintenance"]; q.FetchPollInterval != time.Second || q.FetchCooldown <= 0 || q.FetchCooldown > q.FetchPollInterval {
		t.Fatalf("maintenance polling: %+v", q)
	}
	if _, err := kerneljobs.NewWorkerClient(env.PrimaryPools.Worker, reg, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestEventMaintenanceRiverReplicaHandoff(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	if err := kerneljobs.MigrateWithConfig(ctx, migrateConfigFor(env.PrimaryDB), app.RiverMigrateOptions()); err != nil {
		t.Fatal(err)
	}
	newAwaitRiverQueue(t, env)
	pool := env.EventPool
	tenant, session := uuid.NewV7(), public.NewSessionID()
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	// The publisher exits after commit, before pushing either notification.
	bus := eventbus.New(pool, nil, nil, eventbus.Config{Now: func() time.Time { return now }})
	const id = "terminal:handoff:exited"
	for _, instance := range []string{"a", "b"} {
		registerPendingWait(ctx, t, bus, domain.EventWaitKey{TenantID: tenant, SessionID: session, InstanceID: instance}, now.Add(time.Hour), id)
	}
	if res, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: id}); err != nil || res.DeferredCount != 2 {
		t.Fatalf("publication: %+v %v", res, err)
	}
	const expired = "terminal:expired:exited"
	if _, err := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenant, EventID: expired, Deadline: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	conn := env.PrimaryDB.OpenSuperuser(t)
	first := make(chan struct{}, 1)
	release := make(chan struct{})
	tail := make(chan string, 4)
	start := func(check eventbus.WaitStatusChecker) func() {
		t.Helper()
		reg := kerneljobs.NewRegistry()
		delivery := &recordingDelivery{onDeliver: func(_ store.TurnKey, ctrl turncontrol.EventReadyControl) {
			select {
			case tail <- ctrl.InstanceID:
			default:
			}
		}}
		worker := eventbus.NewDeliveryWorker(pool, nil, delivery, check, eventbus.DeliveryWorkerConfig{ScanBatchSize: 1, MaxPagesPerSweep: 1})
		worker.RegisterPeriodic(reg)
		if q := reg.QueueConfigs()["agentcore_event_maintenance"]; q.FetchPollInterval != time.Second || q.MaxWorkers != eventbus.MaintenanceWorkers {
			t.Fatalf("unexpected maintenance polling: %+v", q)
		}
		cfg := kerneljobs.DefaultWorkerConfig()
		cfg.Schema = awaitRiverSchema
		cfg.FetchOnlyKnownKinds, cfg.PeriodicSchedulerDisabled, cfg.LeaderElectionDisabled = true, true, false
		cfg.FetchPollInterval, cfg.FetchCooldown = 50*time.Millisecond, 25*time.Millisecond
		client, err := kerneljobs.NewWorkerClient(env.PrimaryPools.Worker, reg, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Start(ctx); err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := client.Stop(stopCtx); err != nil {
				t.Errorf("drain: %v", err)
			}
			select {
			case <-client.Stopped():
			case <-stopCtx.Done():
				t.Error("client did not stop")
			}
		})
		t.Cleanup(stop)
		return stop
	}
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	stop := start(eventbus.WaitStatusCheckerFunc(func(c context.Context, wait domain.EventWaitKey) (eventbus.WaitStatus, error) {
		if wait.InstanceID != "a" {
			return "", fmt.Errorf("wrong prefix: %s", wait.InstanceID)
		}
		select {
		case first <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-c.Done():
		}
		return "", errors.New("persistent prefix failure")
	}))
	select {
	case <-first:
	case <-time.After(10 * time.Second):
		t.Fatal("periodic delivery did not run")
	}
	competitor := start(pendingWaitChecker)
	// Hold the first job across the next leader tick. GC must be independent.
	deadline := time.Now().Add(8 * time.Second)
	for {
		_, exists, err := bus.GetEvent(ctx, tenant, expired)
		if err != nil {
			t.Fatal(err)
		}
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("GC was blocked by a running delivery")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Use the same numeric job ID on both data planes. The platform catalog
	// must neither expose the isolated job nor allow mutating its cadence.
	if tag, err := conn.Exec(ctx, `INSERT INTO public.river_job (id, kind, args, queue, max_attempts)
		SELECT id, 'platform_job', '{}', 'default', 1 FROM await_river_jobs.river_job WHERE args->>'ticker_id'='agentsession.event_delivery'`); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("overlap fixture: %v %v", tag, err)
	}
	assertEventMaintenanceHidden(t, env)
	select {
	case got := <-tail:
		t.Fatalf("overlapping tick delivered %q", got)
	case <-time.After(5500 * time.Millisecond):
	}
	competitor()
	var jobs int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM await_river_jobs.river_job
		WHERE args->>'ticker_id'='agentsession.event_delivery' AND queue='agentcore_event_maintenance'`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("overlapping periodic jobs: %d, %v", jobs, err)
	}
	unblock()
	stop()
	var jobID int64
	var key string
	if err := conn.QueryRow(ctx, `SELECT id, metadata #>> '{output,After,Key}' FROM await_river_jobs.river_job
        WHERE args->>'ticker_id'='agentsession.event_delivery' AND state IN ('scheduled','available')`).Scan(&jobID, &key); err != nil || key != session.UUID().String()+":a" {
		t.Fatalf("missing durable listener cursor: %q %v", key, err)
	}
	successor := start(pendingWaitChecker)
	select {
	case got := <-tail:
		if got != "b" {
			t.Fatalf("restarted at %q instead of the next listener", got)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("replacement replica failed to resume")
	}
	successor()
	var completed bool
	if err := conn.QueryRow(ctx, `SELECT state='completed' FROM await_river_jobs.river_job WHERE id=$1`, jobID).Scan(&completed); err != nil || !completed {
		t.Fatalf("original pass not completed: %t %v", completed, err)
	}
	assertEventMaintenanceHidden(t, env)
}

func assertEventMaintenanceHidden(t *testing.T, env dualTestEnv) {
	t.Helper()
	ctx := t.Context()
	list, err := kerneljobs.ListPeriodicSchedules(ctx, env.PrimaryPools.AdminRO)
	if err != nil || len(list) != 0 {
		t.Fatalf("unexpected platform catalog rows: %+v %v", list, err)
	}
	for _, id := range []string{"agentsession.event_delivery", "agentsession.event_gc"} {
		if _, _, err := kerneljobs.ListPeriodicJobRuns(ctx, env.PrimaryPools.AdminRO, id, 1); !errors.Is(err, kerneljobs.ErrPeriodicScheduleNotFound) {
			t.Fatalf("platform runs %s: %v", id, err)
		}
		for _, pause := range []bool{true, false} {
			err := env.PrimaryPools.AdminRW.WithinGlobalTx(ctx, nil, func(c context.Context, tx db.GlobalTx) error {
				if pause {
					_, err := kerneljobs.SetPeriodicSchedulePausedTx(c, tx, id, true, time.Now())
					return err
				}
				_, err := kerneljobs.RequestPeriodicScheduleTriggerTx(c, tx, id, time.Now())
				return err
			})
			if !errors.Is(err, kerneljobs.ErrPeriodicScheduleNotFound) {
				t.Fatalf("platform mutation %s (pause=%t): %v", id, pause, err)
			}
		}
	}
}

func TestAwaitTimeoutRiverScheduledFiring(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	redisClient := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(redisClient)
	timeoutEnq := newAwaitRiverEnqueuer(t, env)
	deliverer := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)

	tenantID := uuid.NewV7()
	now := time.Now().UTC().Truncate(time.Millisecond)
	fireSession := public.NewSessionID()
	fireDeadline := time.Now().UTC().Add(1200 * time.Millisecond)
	seedParkedAwaitSession(ctx, t, env.PrimaryPools.Worker, env.Store, tenantID, fireSession, "inst-fire", fireDeadline, now)
	if _, err := timeoutEnq.Enqueue(ctx, domain.AwaitTimeoutRequest{
		TenantID: tenantID, SessionID: fireSession, InstanceID: "inst-fire", TimeoutAt: fireDeadline,
	}); err != nil {
		t.Fatalf("Enqueue scheduled await_timeout: %v", err)
	}

	var delivered atomic.Bool
	liveHandler := runner.NewAwaitTimeoutHandler(env.PrimaryPools.Worker, env.Store, nil, deliverer, ignoreWakeup, nil)
	startAwaitRiverWorker(t, env, func(hCtx context.Context, req domain.AwaitTimeoutRequest) error {
		runErr := liveHandler(hCtx, req)
		if runErr == nil && req.InstanceID == "inst-fire" {
			delivered.Store(true)
		}
		return runErr
	})

	if !pollUntil(15*time.Second, 50*time.Millisecond, delivered.Load) {
		t.Fatal("timed out waiting for River scheduled await_timeout job to fire")
	}

	snap, err := turns.Inspect(ctx, store.TurnKey{TenantID: tenantID, SessionID: fireSession})
	if err != nil {
		t.Fatalf("Inspect Redis after timeout job: %v", err)
	}
	if len(snap.Pending) != 1 {
		t.Fatalf("expected 1 queued AwaitTimeout control, got %d (%+v)", len(snap.Pending), snap.Pending)
	}
	sc, ok, err := turncontrol.DecodeSystemControl(snap.Pending[0])
	if err != nil || !ok || sc.Kind != turncontrol.SystemKindAwaitTimeout || sc.AwaitTimeout.InstanceID != "inst-fire" {
		t.Fatalf("decoded control = (%+v, ok=%t, err=%v)", sc, ok, err)
	}
}

func startAwaitRiverWorker(t *testing.T, env dualTestEnv, handler domain.AwaitTimeoutHandler) {
	t.Helper()
	reg := kerneljobs.NewRegistry()
	agentjobs.RegisterAwaitTimeoutWorkers(reg, agentjobs.AwaitTimeoutWorkerOptions{
		Workers: 2, Timeout: 5 * time.Second, Handler: handler,
	})
	startRiverWorker(t, env, reg, awaitRiverSchema)
}

func startRiverWorker(t *testing.T, env dualTestEnv, reg *kerneljobs.Registry, schema string) {
	t.Helper()
	ctx := t.Context()
	workerCfg := kerneljobs.DefaultWorkerConfig()
	workerCfg.Schema = schema
	workerCfg.LeaderElectionDisabled = false
	workerCfg.PeriodicSchedulerDisabled = true
	workerCfg.FetchOnlyKnownKinds = true
	workerCfg.FetchPollInterval = 50 * time.Millisecond
	workerCfg.FetchCooldown = 25 * time.Millisecond
	workerCfg.QueueWorkers = map[string]int{public.WakeupQueueName: 2}
	client, err := kerneljobs.NewWorkerClient(env.PrimaryPools.Worker, reg, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient: %v", err)
	}
	if err = client.Start(ctx); err != nil {
		t.Fatalf("River client Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})
}

func (s *registrationScheduler) EnqueueScheduledAtTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest, at time.Time) (kerneljobs.InsertResult, error) {
	res, err := s.AwaitTimeoutEnqueuer.EnqueueScheduledAtTx(ctx, tx, req, at)
	if err == nil {
		s.prepared.Store(true)
		if s.failLong && at.Before(req.TimeoutAt) {
			s.injected.Store(res.JobID > 0 && !res.Deduplicated)
			return kerneljobs.InsertResult{}, errors.New("failed after inserting a long registration job")
		}
	}
	return res, err
}

func (s *registrationScheduler) EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest) (kerneljobs.InsertResult, error) {
	res, err := s.AwaitTimeoutEnqueuer.EnqueueTx(ctx, tx, req)
	if err == nil && s.failPark {
		s.injected.Store(res.JobID > 0 && !res.Deduplicated)
		return kerneljobs.InsertResult{}, errors.New("owner lost before parking committed")
	}
	return res, err
}

func TestAwaitTimeoutRiverSnoozePreservesAbsoluteDeadline(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	queue := newAwaitRiverQueue(t, env)
	conn := env.PrimaryDB.OpenMigrator(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	delivery := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)
	var now time.Time
	if err := conn.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	req := domain.AwaitTimeoutRequest{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), InstanceID: "early", TimeoutAt: now.Add(time.Hour)}
	seedParkedAwaitSession(ctx, t, env.PrimaryPools.Worker, env.Store, req.TenantID, req.SessionID, req.InstanceID, req.TimeoutAt, now)
	// The clock offset must not extend the absolute deadline River stores.
	primary := func() time.Time { return now.Add(-time.Minute) }
	startAwaitRiverWorker(t, env, runner.NewAwaitTimeoutHandler(env.PrimaryPools.Worker, env.Store, nil, delivery, ignoreWakeup, primary))
	job, err := queue.Insert(ctx, agentjobs.AwaitTimeoutJobArgs{
		TenantID: req.TenantID.String(), SessionID: req.SessionID.String(),
		InstanceID: req.InstanceID, TimeoutAt: req.TimeoutAt,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var scheduled time.Time
	if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
		if err := conn.QueryRow(ctx, `SELECT scheduled_at FROM await_river_jobs.river_job WHERE id=$1`, job.JobID).Scan(&scheduled); err != nil {
			t.Fatal(err)
		}
		return scheduled.After(now.Add(time.Minute))
	}) || scheduled.Sub(req.TimeoutAt).Abs() > 50*time.Millisecond {
		t.Fatalf("scheduled=%v deadline=%v", scheduled, req.TimeoutAt)
	}
}

func TestAwaitTimeoutOnlyDeliversCurrentInstanceAtPrimaryDeadline(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	deadline := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
	seedParkedAwaitSession(ctx, t, env.PrimaryPools.Worker, env.Store, key.TenantID, key.SessionID, "current", deadline, deadline.Add(-time.Hour))
	req := domain.AwaitTimeoutRequest{TenantID: key.TenantID, SessionID: key.SessionID, InstanceID: "current", TimeoutAt: deadline}
	primary := deadline
	worker := deadline.Add(time.Second)
	delivery := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)
	handle := runner.NewAwaitTimeoutHandler(env.PrimaryPools.Worker, env.Store, nil, delivery, ignoreWakeup,
		func() time.Time { return primary }, func() time.Time { return worker })
	oldInstance, oldDeadline := req, req
	oldInstance.InstanceID = "settled"
	oldDeadline.TimeoutAt = deadline.Add(-time.Second)
	for _, stale := range []domain.AwaitTimeoutRequest{oldInstance, oldDeadline} {
		if err := handle(ctx, stale); err != nil {
			t.Fatal(err)
		}
	}
	primary = deadline.Add(-time.Minute)
	if err := handle(ctx, req); !kerneljobs.IsSnooze(err) {
		t.Fatalf("fast worker crossed primary deadline: %v", err)
	}
	if snap, err := turns.Inspect(ctx, key); err != nil || len(snap.Pending) != 0 {
		t.Fatalf("early or stale signal: %+v %v", snap, err)
	}
	primary = deadline
	worker = deadline.Add(-time.Second)
	for range 2 {
		if err := handle(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if snap, err := turns.Inspect(ctx, key); err != nil || len(snap.Pending) != 1 {
		t.Fatalf("deadline signal: %+v %v", snap, err)
	}
}

func TestAwaitTimeoutRiverRegistrationFailureRollsBackReply(t *testing.T) {
	ctx := t.Context()
	conv := uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	id := mustAskEventID(t, h.sessionID(conv), 1).String()
	models.steps = []scriptedModelStep{stepAwaitCall("batch",
		fmt.Sprintf(`{"events":[%q],"message":"short","timeout":1}`, id),
		fmt.Sprintf(`{"events":[%q],"message":"long","timeout":30}`, id))}
	scheduler := &registrationScheduler{AwaitTimeoutEnqueuer: newAwaitRiverEnqueuer(t, h.env), failLong: true}
	h.startRunner(ctx, models, runner.WithAwaitSupport(h.bus, scheduler, nil))
	h.submitUser(conv, 0, "wait")
	h.waitState(conv, "failed model reply rolled back", func(s domain.Session, st domain.AgentState) bool {
		return !s.TurnOpen && s.NextAwaitTimeoutAt == nil && st.Stage == domain.StateStageCompletedFailure
	})
	if !scheduler.injected.Load() {
		t.Fatal("reply failed before the registration job was inserted")
	}
	var jobs int
	if err := h.env.PrimaryDB.OpenMigrator(t).QueryRow(ctx, `SELECT count(*) FROM await_river_jobs.river_job`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 || len(h.recordsOfType(conv, domain.CommitTypeSnapshotPendingTools)) != 0 {
		t.Fatalf("partial reply after failed insert: jobs=%d", jobs)
	}
}

func TestAwaitTimeoutRiverShortDeadlineAfterRegistrationHandoff(t *testing.T) {
	ctx := t.Context()
	conv := uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	id := mustAskEventID(t, h.sessionID(conv), 1).String()
	models.steps = []scriptedModelStep{stepAwaitCall("short",
		fmt.Sprintf(`{"events":[%q],"message":"short","timeout":1}`, id)), stepFinalText("done")}
	h.startRunner(ctx, models, runner.WithAwaitSupport(h.bus, newAwaitRiverEnqueuer(t, h.env), nil))
	var offline atomic.Bool
	offline.Store(true)
	h.eventsTx.onRead.Store(new(func(context.Context) { h.eventsTx.broken.Store(offline.Swap(false)) }))
	h.submitUser(conv, 0, "wait")
	_, state := h.waitState(conv, "Redis handoff parked the short wait", func(s domain.Session, st domain.AgentState) bool {
		return !s.TurnOpen && len(st.PendingCalls) == 1
	})
	call := state.PendingCalls[0]
	var scheduled time.Time
	if err := h.env.PrimaryDB.OpenMigrator(t).QueryRow(ctx, `SELECT scheduled_at FROM await_river_jobs.river_job WHERE args->>'instance_id' = $1`, call.InstanceID).Scan(&scheduled); err != nil {
		t.Fatal(err)
	}
	if !scheduled.Equal(*call.TimeoutAt) {
		t.Fatalf("scheduled=%v deadline=%v", scheduled, call.TimeoutAt)
	}
	startAwaitRiverWorker(t, h.env, runner.NewAwaitTimeoutHandler(h.env.PrimaryPools.Worker, h.env.Store, h.bus, h.delivery, h.dispatch, nil))
	h.waitClosed(conv, "short wait timed out", domain.StateStageCompletedSuccess)
	tools := h.listCompletedTools(conv)
	if len(tools) != 1 {
		t.Fatalf("got %d tool results", len(tools))
	}
	out := decodeAwaitResult(t, tools[0])
	if out.Status != "timed_out" || out.Timestamp.Before(*call.TimeoutAt) {
		t.Fatalf("unexpected short timeout: %+v", out)
	}
}

func TestAwaitTimeoutRiverParkReplacesOnlyScheduledChecks(t *testing.T) {
	ctx := t.Context()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	conv := uuid.NewV7().String()
	models.steps = []scriptedModelStep{stepAwaitCall("park", h.askArgs(conv, 1, "long", 3600),
		h.askArgs(conv, 2, "lookahead", 4500), h.askArgs(conv, 3, "snoozed", 5400), h.askArgs(conv, 4, "claimed", 7200))}
	queue := newAwaitRiverEnqueuer(t, h.env)
	h.startRunner(ctx, models, runner.WithAwaitSupport(h.bus, queue, nil))
	conn := h.env.PrimaryDB.OpenSuperuser(t)
	if err := kerneljobs.MigrateWithConfig(ctx, migrateConfigFor(h.env.PrimaryDB), app.RiverMigrateOptions()); err != nil {
		t.Fatal(err)
	}
	// Between committing the pending snapshot and registering the listeners,
	// simulate a lookahead promotion, a prior snooze and a concurrent claim.
	var once sync.Once
	h.eventsTx.onRead.Store(new(func(c context.Context) {
		once.Do(func() {
			if tag, err := conn.Exec(c, `INSERT INTO public.river_job(id,kind,args,queue,state,scheduled_at,max_attempts)
				SELECT id,kind,args,queue,'scheduled',scheduled_at,max_attempts FROM await_river_jobs.river_job
				WHERE state='scheduled' AND scheduled_at <= now()+interval '6 seconds'`); err != nil || tag.RowsAffected() != 4 {
				t.Errorf("registration checks: %v %v", tag, err)
			}
			if _, err := conn.Exec(c, `WITH ordered AS (SELECT id, row_number() OVER (ORDER BY id) AS n FROM await_river_jobs.river_job)
				UPDATE await_river_jobs.river_job j SET
				state=CASE n WHEN 2 THEN 'available' WHEN 4 THEN 'running' ELSE j.state END,
				attempt=CASE WHEN n=4 THEN 1 ELSE 0 END, attempted_at=CASE WHEN n>=3 THEN now() END
				FROM ordered o WHERE j.id=o.id`); err != nil {
				t.Error(err)
			}
		})
	}))
	_, state := h.park(conv, "wait", "long dynamic waits")
	if len(state.PendingCalls) != 4 {
		t.Fatalf("parked calls: %+v", state.PendingCalls)
	}
	var scheduled, available, snoozed, running, untouched int
	if err := conn.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE a.state='scheduled' AND a.scheduled_at=(a.args->>'timeout_at')::timestamptz AND a.attempt=0),
		count(*) FILTER (WHERE a.state='available' AND a.scheduled_at=(a.args->>'timeout_at')::timestamptz AND a.attempt=0),
		count(*) FILTER (WHERE a.state='scheduled' AND a.scheduled_at=p.scheduled_at AND a.attempted_at IS NOT NULL),
		count(*) FILTER (WHERE a.state='running' AND a.scheduled_at=p.scheduled_at AND a.attempt=1),
		count(*) FILTER (WHERE p.state='scheduled' AND p.scheduled_at < now()+interval '10 seconds')
		FROM await_river_jobs.river_job a JOIN public.river_job p USING (id)`).Scan(&scheduled, &available, &snoozed, &running, &untouched); err != nil || scheduled != 1 || available != 1 || snoozed != 1 || running != 1 || untouched != 4 {
		t.Fatalf("scheduled=%d available=%d snoozed=%d running=%d untouched=%d err=%v", scheduled, available, snoozed, running, untouched, err)
	}
}

func TestAwaitTimeoutRiverRequiresEventInspection(t *testing.T) {
	ctx := t.Context()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	conv := uuid.NewV7().String()
	models.steps = []scriptedModelStep{stepAwaitCall("retry", h.askArgs(conv, 1, "wait", 1)), stepFinalText("done")}
	queue := newAwaitRiverEnqueuer(t, h.env)
	h.startRunner(ctx, models, runner.WithAwaitSupport(h.bus, queue, nil))
	_, state := h.park(conv, "wait", "outage")
	h.eventsTx.broken.Store(true)
	handler := runner.NewAwaitTimeoutHandler(h.env.PrimaryPools.Worker, h.env.Store, h.bus, h.delivery, h.dispatch, nil)
	startAwaitRiverWorker(t, h.env, handler)
	conn := h.env.PrimaryDB.OpenMigrator(t)
	if !pollUntil(10*time.Second, 25*time.Millisecond, func() bool {
		var failed bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM await_river_jobs.river_job WHERE args->>'instance_id'=$1 AND cardinality(errors)>0 AND finalized_at IS NULL)`, state.PendingCalls[0].InstanceID).Scan(&failed); err != nil {
			t.Fatal(err)
		}
		return failed
	}) {
		t.Fatal("unavailable event inspection did not leave a retryable check")
	}
	if len(h.listCompletedTools(conv)) != 0 {
		t.Fatal("generated a timeout without checking the event")
	}
	h.eventsTx.broken.Store(false)
	h.waitClosed(conv, "recovered after event outage", domain.StateStageCompletedSuccess)
	tools := h.listCompletedTools(conv)
	if len(tools) != 1 {
		t.Fatalf("completed=%d", len(tools))
	}
	if out := decodeAwaitResult(t, tools[0]); out.Status != "timed_out" || out.Timestamp.Before(*state.PendingCalls[0].TimeoutAt) {
		t.Fatalf("invalid timeout: %+v", out)
	}
}

func assertRegistrationResumed(t *testing.T, h *testAwaitHarness, conv string, call domain.PendingToolCall) {
	t.Helper()
	ctx := t.Context()
	h.waitState(conv, "same instance registered after recovery", func(s domain.Session, st domain.AgentState) bool {
		return !s.TurnOpen && s.NextAwaitTimeoutAt != nil && s.NextAwaitTimeoutAt.Equal(*call.TimeoutAt) && len(st.PendingCalls) == 1 && st.PendingCalls[0].Equal(call)
	})
	h.waitRedisIdle(conv, "registration recovered")
	id := mustAskEventID(t, h.sessionID(conv), 1).String()
	if res, err := h.bus.Occur(ctx, eventbus.OccurRequest{TenantID: h.tenantID, EventID: id}); err != nil || res.NotifiedListeners != 1 {
		t.Fatalf("recovered listener: %+v %v", res, err)
	}
	closed, _ := h.waitClosed(conv, "recovered event", domain.StateStageCompletedSuccess)
	if tools := h.listCompletedTools(conv); closed.NextAwaitTimeoutAt != nil || len(tools) != 2 || decodeAwaitResult(t, tools[1]).EventID != id {
		t.Fatalf("recovered results: %+v", tools)
	}
}

func TestAwaitRecoveryFromOpenSnapshot(t *testing.T) {
	t.Run("registration_job", func(t *testing.T) { testMixedRecovery(t, true) })
	t.Run("no_job_history", func(t *testing.T) { testMixedRecovery(t, false) })
	t.Run("long_timer_without_history", testLongTimerRecovery)
}

func testLongTimerRecovery(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	models := newScriptedModelResolver(stepAwaitCall("timer", `{"timeout":10800,"message":"later"}`))
	h := newTestAwaitHarness(t, models, nil)
	queue := newAwaitRiverQueue(t, h.env)
	timeouts := agentjobs.NewAwaitTimeoutEnqueuer(queue)
	fault := &registrationScheduler{AwaitTimeoutEnqueuer: timeouts, failPark: true}
	h.dispatch = ignoreWakeup // Lose the original owner's handoff, not the admitted input.
	h.startRunner(ctx, models, runner.WithAwaitSupport(nil, fault, nil))
	conv := uuid.NewV7().String()
	msg := h.submitUser(conv, 0, "wait")
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
		view, err := h.turns.Inspect(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return fault.injected.Load() && !view.Running && view.MessageID == msg
	}) {
		t.Fatal("failed park did not leave the original Redis work available for takeover")
	}
	open, state := h.waitState(conv, "unparked timer", func(s domain.Session, st domain.AgentState) bool {
		return s.TurnOpen && len(st.PendingCalls) == 1
	})
	wait := state.PendingCalls[0]
	snapshots := h.recordsOfType(conv, domain.CommitTypeSnapshotPendingTools)
	if len(snapshots) != 1 {
		t.Fatalf("expected the original timer snapshot, got %d", len(snapshots))
	}
	anchor := snapshots[0].CreatedAt
	if wait.TimeoutAt == nil || !wait.TimeoutAt.Equal(anchor.Add(3*time.Hour)) || open.NextAwaitTimeoutAt == nil || open.NextAwaitTimeoutAt.After(h.primaryClock()) {
		t.Fatalf("timer check=%v deadline=%v anchor=%v", open.NextAwaitTimeoutAt, wait.TimeoutAt, anchor)
	}
	pool := h.env.PrimaryPools.Worker
	if err := agentsession.NewAgentEventsMaintenance(pool, nil).VerifySafeToDisable(ctx); err != nil {
		t.Fatalf("timer blocked event database disable: %v", err)
	}
	conn := h.env.PrimaryDB.OpenMigrator(t)
	var jobs int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM await_river_jobs.river_job`).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("timer left jobs before parking: %d %v", jobs, err)
	}
	scanner := runner.NewAwaitTimeoutScanner(pool, pool, h.env.Store, timeouts, agentjobs.NewWakeupEnqueuer(queue, 0).EnqueueTx,
		runner.AwaitTimeoutScannerConfig{Now: func() time.Time { return anchor.Add(time.Minute) }})
	if report, err := scanner.Sweep(ctx); err != nil || report.Reenqueued != 1 {
		t.Fatalf("missing pre-deadline handoff: %+v %v", report, err)
	}
	h.startRunner(ctx, models, runner.WithAwaitSupport(nil, timeouts, nil))
	reg := kerneljobs.NewRegistry()
	agentjobs.RegisterWakeupWorkers(reg, agentjobs.WakeupWorkerOptions{Workers: 2, Handler: h.runner.Load().Wake})
	startRiverWorker(t, h.env, reg, awaitRiverSchema)
	parked, pending := h.waitClosed(conv, "timer takeover", domain.StateStageAwaitPending)
	h.waitRedisIdle(conv, "timer takeover")
	// Taking over an open timer parks the same turn. A new clock would
	// invalidate controls already admitted for this turn.
	if parked.TurnClock != open.TurnClock || parked.NextAwaitTimeoutAt == nil || !parked.NextAwaitTimeoutAt.Equal(*wait.TimeoutAt) ||
		len(pending.PendingCalls) != 1 || !wait.Equal(pending.PendingCalls[0]) || len(h.listCompletedTools(conv)) != 0 {
		t.Fatalf("takeover changed or settled the timer: %+v %+v", parked, pending)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM await_river_jobs.river_job WHERE kind=$1 AND args->>'instance_id'=$2
		AND scheduled_at=$3 AND finalized_at IS NULL`, domain.AwaitTimeoutJobKind, wait.InstanceID, *wait.TimeoutAt).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("parked timer jobs=%d err=%v", jobs, err)
	}
}

func testMixedRecovery(t *testing.T, keepJob bool) {
	t.Helper()
	ctx := t.Context()
	conv := uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	args := h.askArgs(conv, 1, "dynamic", 3600)
	models.steps = []scriptedModelStep{func(c context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		if _, err := stepToolCall("ordinary", `{"cmd":"test"}`)(c, req, emit); err != nil {
			return llm.StreamResult{}, err
		}
		return stepAwaitCall("dynamic", args)(c, req, emit)
	}, stepFinalText("recovered")}
	queue := newAwaitRiverQueue(t, h.env)
	scheduler := &registrationScheduler{AwaitTimeoutEnqueuer: agentjobs.NewAwaitTimeoutEnqueuer(queue)}
	wake := agentjobs.NewWakeupEnqueuer(queue, public.DefaultWakeupMaxAttempts)
	pool := h.env.PrimaryPools.Worker
	release := make(chan struct{})
	h.runnerTx = &preTxHook{TenantTransactor: h.runnerTx, beforeTx: func() {
		if scheduler.prepared.Load() {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}}
	// Lose the departing owner's signal, without losing the admitted input.
	dispatch := h.dispatch
	lost := make(chan struct{}, 1)
	h.dispatch = func(_ context.Context, req domain.WakeupRequest) error {
		if req.Reason == domain.WakeupReasonHandoff {
			select {
			case lost <- struct{}{}:
			default:
			}
		}
		return nil
	}
	h.eventsTx.broken.Store(true)
	h.startRunner(ctx, models, runner.WithAwaitSupport(h.bus, scheduler, nil))
	h.submitUser(conv, 0, "wait")
	mixed, initial := h.waitState(conv, "mixed pending snapshot", func(s domain.Session, st domain.AgentState) bool {
		return s.TurnOpen && st.Stage == domain.StateStageToolPending && len(st.PendingCalls) == 2
	})
	wait := initial.PendingCalls[1]
	anchor := wait.TimeoutAt.Add(-time.Hour)
	conn := h.env.PrimaryDB.OpenMigrator(t)
	var scheduled time.Time
	if err := conn.QueryRow(ctx, `SELECT scheduled_at FROM await_river_jobs.river_job WHERE args->>'instance_id'=$1`, wait.InstanceID).Scan(&scheduled); err != nil {
		t.Fatal(err)
	}
	if scheduled.Before(anchor) || scheduled.After(anchor.Add(5*time.Second)) || mixed.NextAwaitTimeoutAt == nil || mixed.NextAwaitTimeoutAt.After(scheduled) {
		t.Fatalf("anchor=%v check=%v scheduled=%v", anchor, mixed.NextAwaitTimeoutAt, scheduled)
	}
	if keepJob {
		// Let River inspect the mixed batch before its ordinary tool finishes.
		if _, err := conn.Exec(ctx, `UPDATE await_river_jobs.river_job SET state='available', scheduled_at=now() WHERE args->>'instance_id'=$1`, wait.InstanceID); err != nil {
			t.Fatal(err)
		}
		enqueue := func(c context.Context, req domain.WakeupRequest) error {
			select {
			case <-release:
				return dispatch(c, req)
			default:
				t.Error("registration check woke an unfinished ordinary tool")
				return nil
			}
		}
		startAwaitRiverWorker(t, h.env, runner.NewAwaitTimeoutHandler(pool, h.env.Store, h.bus, h.delivery, enqueue, nil))
		if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
			var armed bool
			if err := conn.QueryRow(ctx, `SELECT scheduled_at > now() AND scheduled_at <= now()+interval '5 seconds'
				AND (args->>'timeout_at')::timestamptz=$2 AND finalized_at IS NULL
				FROM await_river_jobs.river_job WHERE args->>'instance_id'=$1`, wait.InstanceID, *wait.TimeoutAt).Scan(&armed); err != nil {
				t.Fatal(err)
			}
			return armed
		}) {
			t.Fatal("mixed batch lost its registration check or changed its deadline")
		}
	} else if _, err := conn.Exec(ctx, `DELETE FROM await_river_jobs.river_job`); err != nil {
		t.Fatal(err)
	}
	cfg := runner.AwaitTimeoutScannerConfig{Now: func() time.Time { return anchor.Add(time.Minute) }}
	sweep := func() {
		scanner := runner.NewAwaitTimeoutScanner(pool, pool, h.env.Store, scheduler, wake.EnqueueTx, cfg)
		if rep, err := scanner.Sweep(ctx); err != nil || rep.Errors != 0 {
			t.Errorf("sweep: %+v %v", rep, err)
		}
	}
	sweep()
	var jobs int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM await_river_jobs.river_job WHERE kind=$1`, public.WakeupJobKind).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("mixed batch must not dispatch: jobs=%d err=%v", jobs, err)
	}
	close(release)
	select {
	case <-lost:
	case <-time.After(10 * time.Second):
		t.Fatal("registration did not release ownership")
	}
	h.waitState(conv, "registration still due", func(s domain.Session, st domain.AgentState) bool {
		return s.TurnOpen && s.NextAwaitTimeoutAt != nil && !s.NextAwaitTimeoutAt.After(*mixed.NextAwaitTimeoutAt) && len(st.PendingCalls) == 1 && st.PendingCalls[0].Equal(wait)
	})
	if keepJob {
		h.eventsTx.broken.Store(false)
		assertRegistrationResumed(t, h, conv, wait)
		return
	}
	var replicas sync.WaitGroup
	for range 2 {
		replicas.Go(sweep)
	}
	replicas.Wait()
	var matching int
	if err := conn.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE kind=$1 AND args->>'tenant_id'=$2
		AND args->>'session_id'=$3 AND args->>'reason'='handoff') FROM await_river_jobs.river_job`,
		public.WakeupJobKind, h.tenantID.String(), mixed.ID.String()).Scan(&jobs, &matching); err != nil || jobs != 1 || matching != 1 {
		t.Fatalf("recovered signals=%d handoffs=%d err=%v", jobs, matching, err)
	}
	h.eventsTx.broken.Store(false)
	reg := kerneljobs.NewRegistry()
	agentjobs.RegisterWakeupWorkers(reg, agentjobs.WakeupWorkerOptions{Workers: 2, Handler: h.runner.Load().Wake})
	startRiverWorker(t, h.env, reg, awaitRiverSchema)
	assertRegistrationResumed(t, h, conv, wait)
}

func TestAwaitProjectionAcrossSystemTakeoverAndRevert(t *testing.T) {
	ctx := t.Context()
	conv := uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	models.steps = []scriptedModelStep{stepAwaitCall("batch", `{"timeout":60,"message":"timer"}`, h.askArgs(conv, 1, "dynamic", 3600))}
	queue := newAwaitRiverQueue(t, h.env)
	timeouts := agentjobs.NewAwaitTimeoutEnqueuer(queue)
	wake := agentjobs.NewWakeupEnqueuer(queue, public.DefaultWakeupMaxAttempts)
	h.startRunner(ctx, models, runner.WithAwaitSupport(h.bus, timeouts, nil))
	parked, state := h.park(conv, "wait", "timer and dynamic wait")
	timer, dynamic := state.PendingCalls[0], state.PendingCalls[1]
	if parked.NextAwaitTimeoutAt == nil || !parked.NextAwaitTimeoutAt.Equal(*timer.TimeoutAt) {
		t.Fatalf("parked deadline: %+v", parked)
	}
	pool, st := h.env.PrimaryPools.Worker, h.env.Store
	write := func(fn func(context.Context, db.Tx) error) {
		t.Helper()
		if err := pool.WithinTenantTx(ctx, h.tenantID, nil, fn); err != nil {
			t.Fatal(err)
		}
	}
	open := func(c context.Context, tx db.Tx, mode store.TurnOpenMode) (domain.Session, error) {
		return st.BeginTurn(c, tx, store.BeginTurnParams{TenantID: h.tenantID, SessionID: parked.ID, TurnOpenMode: mode})
	}
	write(func(c context.Context, tx db.Tx) error {
		session, err := open(c, tx, store.TurnOpenModeSystemStart)
		if err != nil {
			return err
		}
		_, err = st.CompleteToolCall(c, tx, store.CompleteToolCallParams{
			TenantID: h.tenantID, SessionID: parked.ID, Fence: session.Fence(),
			ExpectedCall: timer, Result: domain.AwaitTimedOutResult(domain.AwaitMeta{}, *timer.TimeoutAt),
		})
		return err
	})
	check := func() domain.Session {
		t.Helper()
		session, pending := h.waitState(conv, "system turn", func(s domain.Session, _ domain.AgentState) bool { return s.TurnOpen })
		if session.SystemOriginTurnClock == nil || *session.SystemOriginTurnClock != parked.TurnClock ||
			session.NextAwaitTimeoutAt == nil || session.NextAwaitTimeoutAt.After(h.primaryClock()) ||
			len(pending.PendingCalls) != 1 || !pending.PendingCalls[0].Equal(dynamic) {
			t.Fatalf("system turn lost its pending check: %+v %+v", session, pending)
		}
		return session
	}
	check()
	// A legacy NULL cannot be discovered through a partial index. A known
	// session must repair it on takeover, even without another snapshot.
	conn := h.env.PrimaryDB.OpenSuperuser(t)
	if tag, err := conn.Exec(ctx, `UPDATE public.agent_sessions SET next_await_timeout_at=NULL WHERE id=$1 AND turn_open`, parked.ID.UUID()); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("legacy check: %v %v", tag, err)
	}
	write(func(c context.Context, tx db.Tx) error {
		_, err := open(c, tx, store.TurnOpenModeSystemTakeover)
		return err
	})
	current := check()
	cfg := runner.AwaitTimeoutScannerConfig{Now: func() time.Time { return timer.TimeoutAt.Add(time.Minute) }}
	scan := func(tenantTx db.TenantTransactor) runner.AwaitTimeoutSweepReport {
		t.Helper()
		report, err := runner.NewAwaitTimeoutScanner(pool, tenantTx, st, timeouts, wake.EnqueueTx, cfg).Sweep(ctx)
		if err != nil || report.Errors != 0 {
			t.Fatalf("scan: %+v %v", report, err)
		}
		return report
	}
	if report := scan(pool); report.Reenqueued != 1 {
		t.Fatalf("far deadline blocked handoff: %+v", report)
	}
	var handoffs, deadlines int
	if err := conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE kind=$1 AND args->>'reason'='handoff'),
		count(*) FILTER (WHERE args->>'instance_id'=$2 AND scheduled_at=$3) FROM await_river_jobs.river_job
		WHERE args->>'session_id'=$4 AND finalized_at IS NULL`, public.WakeupJobKind, dynamic.InstanceID, *dynamic.TimeoutAt, parked.ID.String()).Scan(&handoffs, &deadlines); err != nil || handoffs != 1 || deadlines != 1 {
		t.Fatalf("handoffs=%d deadlines=%d err=%v", handoffs, deadlines, err)
	}
	// Revert after discovery, before the tenant transaction locks its candidate.
	report := scan(&preTxHook{TenantTransactor: pool, beforeTx: func() {
		write(func(c context.Context, tx db.Tx) error {
			_, err := st.RevertTo(c, tx, store.RevertToParams{TenantID: h.tenantID, SessionID: parked.ID, Fence: current.Fence(), TargetCommitIndex: parked.HeadCommitIndex})
			return err
		})
	}})
	if report.Skipped != 1 || report.Reenqueued+report.Deduplicated != 0 || scan(pool).Scanned != 0 {
		t.Fatalf("reverted candidate was still actionable: %+v", report)
	}
}

func TestAwaitTimeoutScannerOverdueFallbackAndCrossSweepKeysetCursor(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)

	wakeupCfg := agentsession.DefaultWakeupConfig()
	wakeupCfg.WakeupRiverSchema = "scanner_river_jobs"
	enqueuer := newRiverQueue(t, env, wakeupCfg)
	timeoutEnq := agentjobs.NewAwaitTimeoutEnqueuer(enqueuer)
	wakeTx := agentjobs.NewWakeupEnqueuer(enqueuer, public.DefaultWakeupMaxAttempts).EnqueueTx

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	// All due sessions tie on the first index key and reuse the same instance
	// name. The tenant and session keys must disambiguate both scans and jobs.
	want := make(map[string]string)
	seed := func(tenant uuid.UUID, deadline time.Time, open bool) public.SessionID {
		t.Helper()
		sid := public.NewSessionID()
		seedParkedAwaitSession(ctx, t, env.PrimaryPools.Worker, env.Store, tenant, sid, "shared", deadline, deadline.Add(-time.Minute))
		if open {
			if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
				_, err := env.Store.BeginTurn(c, tx, store.BeginTurnParams{TenantID: tenant, SessionID: sid})
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		return sid
	}
	for i := range 4 {
		tenant := tenantA
		if i%2 == 1 {
			tenant = tenantB
		}
		want[seed(tenant, now.Add(-30*time.Second), false).String()] = tenant.String() + ":" + domain.AwaitTimeoutJobKind + ":shared"
	}
	want[seed(tenantA, now.Add(-30*time.Second), true).String()] = tenantA.String() + ":" + public.WakeupJobKind + ":handoff"
	// An open timer needs its owner back even if the deadline is still far away.
	early := seed(tenantB, now.Add(time.Hour), true)
	want[early.String()] = tenantB.String() + ":" + public.WakeupJobKind + ":handoff"
	if tag, err := env.PrimaryDB.OpenSuperuser(t).Exec(ctx, `UPDATE public.agent_sessions SET next_await_timeout_at=$2 WHERE id=$1`, early.UUID(), now.Add(-30*time.Second)); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("seed stale check: %v %v", tag, err)
	}
	newScanner := func() *runner.AwaitTimeoutScanner {
		return runner.NewAwaitTimeoutScanner(env.PrimaryPools.Worker, env.PrimaryPools.Worker, env.Store, timeoutEnq, wakeTx,
			runner.AwaitTimeoutScannerConfig{GracePeriod: 30 * time.Second, BatchSize: 2, MaxPagesPerTick: 1, Now: func() time.Time { return now }})
	}
	conn := env.PrimaryDB.OpenMigrator(t)
	assertSet := func() {
		t.Helper()
		rows, err := conn.Query(ctx, `SELECT args->>'session_id', args->>'tenant_id', coalesce(args->>'instance_id',args->>'reason'), kind
			FROM scanner_river_jobs.river_job WHERE finalized_at IS NULL`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := make(map[string]string)
		for rows.Next() {
			var sid, tenant, target, kind string
			if err := rows.Scan(&sid, &tenant, &target, &kind); err != nil {
				t.Fatal(err)
			}
			if _, exists := got[sid]; exists {
				t.Fatalf("duplicate signal: %s %s %s", sid, target, kind)
			}
			got[sid] = tenant + ":" + kind + ":" + target
		}
		if rows.Err() != nil || !maps.Equal(got, want) {
			t.Fatalf("active waits=%v want=%v err=%v", got, want, rows.Err())
		}
	}
	finishPass := func(scanner *runner.AwaitTimeoutScanner) {
		for range len(want) + 1 {
			rep, err := scanner.Sweep(ctx)
			if err != nil || rep.Errors != 0 || rep.Pages > 1 || rep.Scanned > 2 {
				t.Errorf("bounded scan: %+v %v", rep, err)
				return
			}
			if !rep.PausedAtCursor {
				return
			}
		}
		t.Error("keyset scan did not reach the tail")
	}
	scanner := newScanner()
	if rep, err := scanner.Sweep(ctx); err != nil || !rep.PausedAtCursor || rep.Scanned > 2 {
		t.Fatalf("first bounded page: %+v %v", rep, err)
	}
	late := seed(tenantB, now.Add(-30*time.Second+time.Microsecond), false)
	now = now.Add(time.Minute)
	finishPass(scanner)
	assertSet()
	want[late.String()] = tenantB.String() + ":" + domain.AwaitTimeoutJobKind + ":shared"
	if _, err := conn.Exec(ctx, `DELETE FROM scanner_river_jobs.river_job`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { finishPass(newScanner()) })
	}
	wg.Wait()
	assertSet()
}

func TestCompletionRelayRejectsPrimaryOnlyRestore(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	tenant, sid := uuid.NewV7(), public.NewSessionID()
	seedCompletedSessionIntent(ctx, t, env, tenant, sid, time.Now().UTC())
	bus := eventbus.New(env.EventPool, nil, nil, eventbus.Config{})
	relay := eventbus.NewCompletionRelay(env.PrimaryPools.Worker, env.Store, bus, eventbus.RelayConfig{})
	// Mimic a primary restored to the unacknowledged first intent while the
	// events store retains the next reset. Neither replay may discard that intent.
	var intent domain.CompletionIntent
	if err := env.PrimaryPools.Worker.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		var readErr error
		intent, _, readErr = env.Store.GetEarliestCompletionIntent(c, r, tenant, sid)
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{TenantID: tenant, SessionID: sid, Seq: intent.Seq, SourceEventID: intent.SourceEventID, Payload: intent.ImmutableResult}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.ResetCompletion(ctx, eventbus.ResetCompletionRequest{TenantID: tenant, SessionID: sid, Seq: 2}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rep, err := relay.RelaySession(ctx, tenant, sid)
		if !errors.Is(err, eventbus.ErrCompletionAhead) || rep.Acked != 0 {
			t.Fatalf("divergent replay = %+v, %v", rep, err)
		}
	}
	if err := withRawTenantTx(ctx, env.PrimaryPools.Worker, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.agent_sessions SET completion_seq = 2 WHERE id = $1`, sid.UUID())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Once the primary confirms the applied sequence, a stale replay is safe.
	if rep, err := relay.RelaySession(ctx, tenant, sid); err != nil || rep.Acked != 1 {
		t.Fatalf("concurrent replay = %+v, %v", rep, err)
	}
}

func TestCompletionRelayRiverJobAndFallbackSweep(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	redisClient := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(redisClient)

	wakeupCfg := agentsession.DefaultWakeupConfig()
	wakeupCfg.WakeupRiverSchema = "relay_river_jobs"
	enqueuer := newRiverQueue(t, env, wakeupCfg)
	relayEnq := agentjobs.NewCompletionRelayEnqueuer(enqueuer)
	triggeredStore := env.Store.WithCompletionRelayTrigger(func(txCtx context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID) error {
		_, enqErr := relayEnq.EnqueueTx(txCtx, tx, domain.CompletionRelayRequest{
			TenantID: tenantID, SessionID: sessionID,
		})
		return enqErr
	})

	deliverer := turncontrol.NewSystemDeliverer(turns, ignoreWakeup)
	eventsStore := store.NewEventStore()
	bus := eventbus.New(env.EventPool, eventsStore, deliverer, eventbus.Config{})
	relay := eventbus.NewCompletionRelay(env.PrimaryPools.Worker, triggeredStore, bus, eventbus.RelayConfig{})

	var relayedCalls atomic.Int32
	reg := kerneljobs.NewRegistry()
	agentjobs.RegisterCompletionRelayWorkers(reg, agentjobs.CompletionRelayWorkerOptions{
		Workers: 2,
		Timeout: 5 * time.Second,
		Handler: func(hCtx context.Context, req domain.CompletionRelayRequest) error {
			rep, rErr := relay.RelaySession(hCtx, req.TenantID, req.SessionID)
			if rErr != nil {
				return rErr
			}
			relayedCalls.Add(int32(rep.Acked))
			if rep.HitCap {
				return kerneljobs.Snooze(50 * time.Millisecond)
			}
			return nil
		},
	})
	startRiverWorker(t, env, reg, wakeupCfg.WakeupRiverSchema)

	// Commit CompletedSuccess via triggeredStore so completion_relay job is inserted atomically in the same primary tx.
	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()
	now := time.Now().UTC()
	seedCompleteTurn(ctx, t, env.PrimaryPools.Worker, triggeredStore, tenantID, sessionID, now, "mock")

	// Wait for the River completion_relay worker to apply & ack the intent automatically.
	if !pollUntil(10*time.Second, 40*time.Millisecond, func() bool { return relayedCalls.Load() >= 1 }) {
		t.Fatal("timed out waiting for River completion_relay job to ack intent")
	}

	// Verify the completion event reached the dedicated events DB at seq=1.
	requireRelayedCompletion(ctx, t, env, tenantID, sessionID, 1, true)

	// Now commit a Reset intent WITHOUT a River trigger (using untriggered env.Store) and prove
	// CompletionRelay.SweepPendingIntents recovers it via fallback scan.
	resetAt := time.Now().UTC().Add(-time.Second)
	if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		openSess, bErr := env.Store.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: sessionID, Now: resetAt})
		if bErr != nil {
			return bErr
		}
		_, aErr := env.Store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: sessionID, Fence: openSess.Fence(),
			Commits: []store.CommitInput{{
				SourceEventID: uuid.NewV7().String(),
				Payload:       domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "follow-up"}}},
			}},
			Now: resetAt,
		})
		return aErr
	}); err != nil {
		t.Fatalf("commit untriggered user reset: %v", err)
	}
	sweepRep, err := relay.SweepPendingIntents(ctx)
	if err != nil {
		t.Fatalf("SweepPendingIntents: %v", err)
	}
	if sweepRep.IntentsAcked != 1 {
		t.Fatalf("SweepPendingIntents report = %+v, want IntentsAcked=1", sweepRep)
	}
	requireRelayedCompletion(ctx, t, env, tenantID, sessionID, 2, false)
}

func (c *countingScheduler) EnqueueScheduledAt(_ context.Context, _ domain.AwaitTimeoutRequest, _ time.Time) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, nil
}

func (c *countingScheduler) EnqueueTx(_ context.Context, _ db.WriteTx, _ domain.AwaitTimeoutRequest) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, nil
}

func (c *countingScheduler) EnqueueScheduledAtTx(context.Context, db.WriteTx, domain.AwaitTimeoutRequest, time.Time) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, nil
}

func TestAwaitTimeoutScannerPausesAtBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		batch   int32
		blocked int
	}{
		{"slow_head", 1, 0},
		{"partial_page", 3, 1},
		{"next_page", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			env := openDualTestEnv(t)
			pool := env.PrimaryPools.Worker
			queue := newAwaitRiverQueue(t, env)
			slow := &unavailableTenant{EventsTransactor: pool, block: true}
			for i := range 3 {
				tenant := uuid.NewV7()
				if i == tc.blocked {
					slow.tenant = tenant
				}
				past := time.Now().UTC().Add(time.Duration(i-5) * time.Minute)
				seedParkedAwaitSession(ctx, t, pool, env.Store, tenant, public.NewSessionID(), fmt.Sprintf("wait-%d", i), past, past.Add(-time.Minute))
			}
			scanner := runner.NewAwaitTimeoutScanner(pool, slow, env.Store, agentjobs.NewAwaitTimeoutEnqueuer(queue),
				agentjobs.NewWakeupEnqueuer(queue, 0).EnqueueTx, runner.AwaitTimeoutScannerConfig{BatchSize: tc.batch, SweepBudget: time.Second})
			if rep, err := scanner.Sweep(ctx); err != nil || !rep.PausedAtCursor || rep.Errors == 0 || rep.Reenqueued != tc.blocked {
				t.Fatalf("incomplete prefix: %+v %v", rep, err)
			}
			if tc.blocked != 0 {
				slow.tenant = uuid.Nil()
			}
			if rep, err := scanner.Sweep(ctx); err != nil || rep.PausedAtCursor || rep.Errors != 0 || rep.Deduplicated != 0 || rep.Reenqueued != 2 {
				t.Fatalf("lost interrupted work or starved the tail: %+v %v", rep, err)
			}
		})
	}
}

func TestGracefulWorkerShutdownDrainsFinalTurnIntentAndStandaloneDrainPostgres18(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	redisClient := redistest.Connect(t).NewClient(t)

	wakeupCfg := agentsession.DefaultWakeupConfig()
	wakeupCfg.WakeupRiverSchema = "shutdown_drain_river_jobs"
	rawEnq := newRiverQueue(t, env, wakeupCfg)
	// Suppress only the River completion_relay fast-path trigger so the completed turn's intent
	// remains unacknowledged in primary PG until graceful worker Stop runs its final relay drain.
	enq := suppressCompletionRelayEnqueuer{Enqueuer: rawEnq}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
				"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"id\":\"msg_done\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_done\",\"status\":\"completed\",\"usage\":{\"input_tokens\":6,\"output_tokens\":2,\"total_tokens\":8}}}\n\n",
		))
	}))
	defer upstream.Close()

	kr, err := crypto.NewKeyring("test-v1", []byte(strings.Repeat("k", 32)), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	cfg := agentsession.DefaultConfig()
	cfg.AllowInsecureCustomBaseURL = true
	apiMod := agentsession.New(cfg, agentsession.Dependencies{
		Pool:           env.PrimaryPools.App,
		TenantTx:       env.PrimaryPools.App,
		Redis:          redisClient,
		Worker:         false,
		Keyring:        kr,
		WakeupConfig:   wakeupCfg,
		WakeupEnqueuer: enq,
	})
	workerMod := agentsession.New(cfg, agentsession.Dependencies{
		Pool:            env.PrimaryPools.Worker,
		AgentEventsPool: env.EventPool,
		TenantTx:        env.PrimaryPools.Worker,
		Redis:           redisClient,
		Worker:          true,
		Keyring:         kr,
		HTTPClient:      upstream.Client(),
		WakeupConfig:    wakeupCfg,
		WakeupEnqueuer:  enq,
	})
	workerCfg := kerneljobs.DefaultWorkerConfig()
	workerCfg.FetchPollInterval = 50 * time.Millisecond
	workerCfg.FetchCooldown = 25 * time.Millisecond
	workerCfg.DrainTimeout = 8 * time.Second
	drainStop, err := workerMod.StartWakeupWorker(ctx, workerCfg)
	if err != nil {
		t.Fatalf("StartWakeupWorker: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		drainStop.Start(stopCtx)
		_ = drainStop.Wait(stopCtx)
	})

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	convID := uuid.NewV7().String()
	customerCtx := authctx.WithContext(ctx, authctxtest.Customer(
		actorID, tenantID,
		public.PermProvidersRead,
		public.PermProvidersWrite,
		public.PermChatUse,
	))
	prov, err := apiMod.Providers().CreateProvider(customerCtx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "shutdown-mock",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: upstream.URL + "/v1", DefaultModel: "mock-model"},
		Models:      []llm.ModelSpec{{ID: "mock-model", ContextWindow: new(int64(256000)), SupportsTools: new(true)}},
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if _, err = apiMod.Operator().SubmitControl(customerCtx, op.Submission{
		TenantID:       tenantID,
		ActorID:        actorID,
		ConversationID: convID,
		MessageID:      uuid.NewV7().String(),
		Action: &op.InputCommand{
			Text:       "finish before graceful stop",
			ProviderID: prov.ID,
			Model:      "mock-model",
		},
	}); err != nil {
		t.Fatalf("SubmitControl: %v", err)
	}

	// Wait until the real turn finishes and writes its unacknowledged Completed intent into primary PG.
	sessionID := waitForPendingIntentAndSessionID(ctx, t, env, tenantID, actorID)

	// 1. Trigger graceful worker Stop while the intent is still pending in primary PG.
	// Shutdown MUST stop River -> stop turns -> stop loops -> run final CompletionRelay drain.
	stopCtx, cancelStop := context.WithTimeout(ctx, 10*time.Second)
	defer cancelStop()
	drainStop.Start(stopCtx)
	if stopErr := drainStop.Wait(stopCtx); stopErr != nil {
		t.Fatalf("StartWakeupWorker graceful Stop: %v", stopErr)
	}

	if remainingAfterStop := pendingIntentCount(ctx, t, env); remainingAfterStop != 0 {
		t.Fatalf("pending completion intents after graceful worker Stop = %d, want 0", remainingAfterStop)
	}
	if err = agentsession.NewAgentEventsMaintenance(env.PrimaryPools.Worker, nil).VerifySafeToDisable(ctx); err != nil {
		t.Fatalf("VerifySafeToDisableAgentEvents after graceful Stop failed: %v", err)
	}

	requireRelayedCompletion(ctx, t, env, tenantID, sessionID, 1, true)

	// 2. Simulate a crash leaving an unacknowledged Reset(2) intent in primary PG (no workers running!).
	now := time.Now().UTC()
	if err = env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		openSess, bErr := env.Store.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: sessionID, Now: now})
		if bErr != nil {
			return bErr
		}
		res, aErr := env.Store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: sessionID, Fence: openSess.Fence(),
			Commits: []store.CommitInput{{
				SourceEventID: "crash-leftover-u2",
				Payload:       domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "leftover"}}},
			}},
			Now: now,
		})
		if aErr != nil {
			return aErr
		}
		openSess.HeadCommitIndex = res.CommitIndex
		_, sErr := env.Store.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: tenantID, SessionID: sessionID, Fence: openSess.Fence(), Now: now})
		return sErr
	}); err != nil {
		t.Fatalf("seed crash-leftover Reset(2) intent: %v", err)
	}
	// Close must not start a second relay pass over work created after Stop.
	if err = workerMod.Close(); err != nil {
		t.Fatalf("close drained worker: %v", err)
	}
	if err = agentsession.NewAgentEventsMaintenance(env.PrimaryPools.Worker, nil).VerifySafeToDisable(ctx); err == nil {
		t.Fatal("expected VerifySafeToDisableAgentEvents to reject crash-leftover intent before drain")
	}

	// Standalone zero-producer DrainAgentEvents flushes the crash-leftover intent to 0 and verifies safety.
	drainRep, err := agentsession.NewAgentEventsMaintenance(env.PrimaryPools.Worker, env.EventPool).Drain(ctx)
	if err != nil {
		t.Fatalf("DrainAgentEvents(crash leftover) failed: %v (rep=%+v)", err, drainRep)
	}
	if drainRep.IntentsApplied != 1 || drainRep.IntentsAcked != 1 || drainRep.RemainingIntents != 0 || drainRep.RemainingListeners != 0 {
		t.Fatalf("DrainAgentEvents report = %+v, want Applied=1 Acked=1 RemainingIntents=0 RemainingListeners=0", drainRep)
	}
	if err = agentsession.NewAgentEventsMaintenance(env.PrimaryPools.Worker, nil).VerifySafeToDisable(ctx); err != nil {
		t.Fatalf("VerifySafeToDisableAgentEvents after DrainAgentEvents failed: %v", err)
	}

	// A remaining listener blocks drain even after primary settlement.
	bus := eventbus.New(env.EventPool, nil, nil, eventbus.Config{})
	wait := domain.EventWaitKey{TenantID: tenantID, SessionID: public.NewSessionID(), InstanceID: "inst-active-drain"}
	registerPendingWait(ctx, t, bus, wait, now.Add(time.Hour), "terminal:still-waiting:exited")
	failRep, failErr := agentsession.NewAgentEventsMaintenance(env.PrimaryPools.Worker, env.EventPool).Drain(ctx)
	if failErr == nil || failRep.RemainingListeners != 1 || !strings.Contains(failErr.Error(), "unsettled listeners (remaining_listeners=1)") {
		t.Fatalf("DrainAgentEvents with active listener = (%+v, %v), want error with RemainingListeners=1", failRep, failErr)
	}
}

func pendingIntentCount(ctx context.Context, t *testing.T, env dualTestEnv) int64 {
	t.Helper()
	var count int64
	if err := env.PrimaryPools.Worker.WithinSystemRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var err error
		count, err = env.Store.CountPendingCompletionIntents(rCtx, r)
		return err
	}); err != nil {
		t.Fatalf("CountPendingCompletionIntents: %v", err)
	}
	return count
}

func waitForPendingIntentAndSessionID(ctx context.Context, t *testing.T, env dualTestEnv, tenantID, actorID uuid.UUID) public.SessionID {
	t.Helper()
	var convs []store.OwnedConversation
	if !pollUntil(15*time.Second, 40*time.Millisecond, func() bool {
		if pendingIntentCount(ctx, t, env) <= 0 {
			return false
		}
		if err := env.PrimaryPools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			var err error
			convs, err = env.Store.ListOwnedConversations(rCtx, r, tenantID, actorID, nil, false, 10)
			return err
		}); err != nil {
			t.Fatalf("ListOwnedConversations: %v", err)
		}
		return len(convs) > 0 && !convs[0].TurnOpen
	}) {
		t.Fatal("timed out waiting for completed turn to write pending completion intent")
	}
	return convs[0].ID
}

func (e suppressCompletionRelayEnqueuer) InsertTx(ctx context.Context, tx db.WriteTx, args kerneljobs.JobArgs, opts *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	if args != nil && args.Kind() == domain.CompletionRelayJobKind {
		return kerneljobs.InsertResult{}, nil
	}
	return e.Enqueuer.InsertTx(ctx, tx, args, opts)
}

func (p *blockingOnceSystemReadPool) WithinSystemRead(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	if p.blockAlways.Load() || p.blockFirst.CompareAndSwap(true, false) {
		select {
		case p.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return p.EventsTransactor.WithinSystemRead(ctx, fn)
}

func seedCompletedSessionIntent(ctx context.Context, t *testing.T, env dualTestEnv, tenantID uuid.UUID, sessionID public.SessionID, now time.Time) {
	t.Helper()
	seedCompleteTurn(ctx, t, env.PrimaryPools.Worker, env.Store, tenantID, sessionID, now, "mock-model")
}

func TestCompletionRelayShutdownInterruptsSlowPeriodicSweepAndHonorsHardBudgetPostgres18(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	// Seed one unacknowledged completion intent in primary PG.
	seedCompletedSessionIntent(ctx, t, env, tenantID, sessionID, now)

	eventsStore := store.NewEventStore()
	bus := eventbus.New(env.EventPool, eventsStore, nil, eventbus.Config{})

	// 1. Periodic sweep is blocked in a slow scan holding sweepSem -> stopping the loop first aborts
	// the slow scan immediately so DrainPending takes over and drains the intent within a tight budget.
	t.Run("stop_cancels_slow_periodic_sweep_so_final_drain_finishes_within_budget", func(t *testing.T) {
		pool := &blockingOnceSystemReadPool{
			EventsTransactor: env.PrimaryPools.Worker,
			entered:          make(chan struct{}, 2),
		}
		pool.blockFirst.Store(true)

		relay := eventbus.NewCompletionRelay(pool, env.Store, bus, eventbus.RelayConfig{
			SweepInterval: 10 * time.Millisecond,
			SweepBudget:   30 * time.Second,
		})
		if err := relay.Start(ctx); err != nil {
			t.Fatalf("relay.Start: %v", err)
		}
		select {
		case <-pool.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for periodic sweep to enter slow scan")
		}

		start := time.Now()
		stopCtx, cancelStop := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancelStop()
		if err := relay.Stop(stopCtx); err != nil {
			t.Fatalf("relay.Stop: %v", err)
		}
		drainCtx, cancelDrain := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancelDrain()
		rep, err := relay.DrainPending(drainCtx)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("relay.DrainPending after Stop failed: %v (rep=%+v)", err, rep)
		}
		if rep.IntentsApplied != 1 || rep.IntentsAcked != 1 {
			t.Fatalf("DrainPending report = %+v, want Applied=1 Acked=1", rep)
		}
		if elapsed > 800*time.Millisecond {
			t.Fatalf("shutdown stop + final relay exceeded hard budget (elapsed %v)", elapsed)
		}
	})

	// 2. If another SweepPendingIntents call holds sweepSem on an independent context, DrainPending
	// honors its own hard ctx deadline via channel semaphore instead of blocking indefinitely.
	t.Run("drain_pending_honors_hard_deadline_when_sweep_sem_held", func(t *testing.T) {
		pool := &blockingOnceSystemReadPool{
			EventsTransactor: env.PrimaryPools.Worker,
			entered:          make(chan struct{}, 2),
		}
		pool.blockAlways.Store(true)

		relay := eventbus.NewCompletionRelay(pool, env.Store, bus, eventbus.RelayConfig{
			SweepBudget: 30 * time.Second,
		})
		sweepCtx, cancelSweep := context.WithTimeout(ctx, 3*time.Second)
		defer cancelSweep()
		sweepDone := make(chan struct{})
		go func() {
			defer close(sweepDone)
			_, _ = relay.SweepPendingIntents(sweepCtx)
		}()
		select {
		case <-pool.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for concurrent sweep to acquire sweepSem")
		}

		start := time.Now()
		tightCtx, cancelTight := context.WithTimeout(ctx, 120*time.Millisecond)
		defer cancelTight()
		_, err := relay.DrainPending(tightCtx)
		elapsed := time.Since(start)
		cancelSweep()
		<-sweepDone

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("DrainPending with held sweepSem = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 600*time.Millisecond {
			t.Fatalf("DrainPending blocked past hard 120ms deadline (elapsed %v)", elapsed)
		}
	})
}

func TestBackgroundScannerStopPreservesFinalRelayBudgetPostgres18(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	seedCompletedSessionIntent(ctx, t, env, tenantID, sessionID, now)

	eventsStore := store.NewEventStore()
	bus := eventbus.New(env.EventPool, eventsStore, nil, eventbus.Config{})
	relay := eventbus.NewCompletionRelay(env.PrimaryPools.Worker, env.Store, bus, eventbus.RelayConfig{
		SweepInterval: time.Hour,
	})
	timeoutScanner := runner.NewAwaitTimeoutScanner(
		env.PrimaryPools.Worker,
		env.PrimaryPools.Worker,
		env.Store,
		&countingScheduler{},
		agentjobs.NewWakeupEnqueuer(&jobstest.FakeEnqueuer{}, 0).EnqueueTx,
		runner.AwaitTimeoutScannerConfig{
			Interval: time.Hour,
		},
	)

	if err := relay.Start(ctx); err != nil {
		t.Fatalf("relay.Start: %v", err)
	}
	if err := timeoutScanner.Start(ctx); err != nil {
		t.Fatalf("timeoutScanner.Start: %v", err)
	}

	totalStart := time.Now()
	totalDeadline := totalStart.Add(240 * time.Millisecond)
	loopsCtx, cancelLoops := context.WithTimeout(ctx, 100*time.Millisecond)
	var stopWG sync.WaitGroup
	stopWG.Go(func() { _ = relay.Stop(loopsCtx) })
	stopWG.Go(func() { _ = timeoutScanner.Stop(loopsCtx) })
	stopWG.Wait()
	cancelLoops()
	loopsElapsed := time.Since(totalStart)

	if loopsElapsed > 350*time.Millisecond {
		t.Fatalf("stopBackgroundLoops overran 100ms budget (elapsed %v)", loopsElapsed)
	}

	remaining := time.Until(totalDeadline)
	if remaining <= 20*time.Millisecond {
		t.Fatalf("remaining shutdown budget after bounded loop stop too small for final relay (%v)", remaining)
	}
	finalCtx, cancelFinal := context.WithDeadline(ctx, totalDeadline)
	defer cancelFinal()
	rep, err := relay.DrainPending(finalCtx)
	if err != nil {
		t.Fatalf("final relay.DrainPending within remaining shutdown budget failed: %v (rep=%+v)", err, rep)
	}
	if rep.IntentsApplied != 1 || rep.IntentsAcked != 1 {
		t.Fatalf("final relay report = %+v, want Applied=1 Acked=1", rep)
	}
}

func TestDrainAgentEventsHonorsStrictTimeoutUnderBlockingEventsDBPostgres18(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	seedCompletedSessionIntent(ctx, t, env, tenantID, sessionID, now)

	// Hold an ACCESS EXCLUSIVE lock on public.pending_events in a separate connection so DrainAgentEvents
	// blocks inside the events DB until the caller's tight 150ms deadline expires.
	lockConn := env.EventsDB.OpenSuperuser(t)
	lockTx, err := lockConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	t.Cleanup(func() { _ = lockTx.Rollback(context.WithoutCancel(ctx)) })
	if _, err = lockTx.Exec(ctx, `LOCK TABLE public.pending_events IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("lock public.pending_events: %v", err)
	}

	start := time.Now()
	drainCtx, cancelDrain := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancelDrain()
	_, err = agentsession.NewAgentEventsMaintenance(env.PrimaryPools.Worker, env.EventPool).Drain(drainCtx)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DrainAgentEvents under blocked events DB = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("DrainAgentEvents overran strict 150ms deadline (elapsed %v)", elapsed)
	}
}
