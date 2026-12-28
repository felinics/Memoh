package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	kernelredis "github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// beforeWriteTx intercepts the first WithinTenantTx call (right after open()
// reads its baseline and verifies Redis ownership) to reproduce a worker pause
// and lease takeover deterministically.
type beforeWriteTx struct {
	db.TenantTransactor
	once      bool
	intercept func()
}

func (b *beforeWriteTx) WithinTenantTx(
	ctx context.Context,
	tenantID uuid.UUID,
	opts *db.TxOptions,
	fn func(context.Context, db.Tx) error,
) error {
	if !b.once && b.intercept != nil {
		b.once = true
		b.intercept()
	}
	return b.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
}

func TestStandaloneControlClock(t *testing.T) {
	first := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "next", Resume: new(false)}}
	view := store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: "switch", ExpectedTurnClock: 3}}}
	for _, tc := range []struct {
		clock int64
		open  bool
		code  string
	}{
		{3, false, ""},
		{4, true, ""},
		{4, false, public.CodeClockConflict},
	} {
		worker := turn{session: domain.Session{TurnClock: tc.clock, TurnOpen: tc.open}}
		_, err := worker.inputPosition(t.Context(), nil, first, view, domain.AgentState{})
		if rejectionCode(err) != tc.code || (err == nil) != (tc.code == "") {
			t.Errorf("clock=%d open=%t: %v, want %q", tc.clock, tc.open, err, tc.code)
		}
	}
}

func TestAdmittedFollowUpSurvivesClockAdvance(t *testing.T) {
	worker := turn{session: domain.Session{TurnClock: 5}}
	view := store.TurnSnapshot{
		Pending: []store.TurnControl{{MessageID: "follow-up", ExpectedTurnClock: 3}},
		Cancel:  &store.TurnCancel{Reason: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}},
	}
	state := domain.AgentState{Stage: domain.StateStageCompletedSuccess}
	message := turncontrol.Input{Text: "follow up", Predecessor: "first"}
	if err := worker.checkQueuedMessage(t.Context(), nil, message, view, state); err != nil {
		t.Fatalf("already admitted: %v", err)
	}
	message.Predecessor = ""
	if err := worker.checkQueuedMessage(t.Context(), nil, message, view, state); rejectionCode(err) != public.CodeClockConflict {
		t.Fatalf("stale submission: %v", err)
	}
}

func TestOpenTurnCannotReconcileUnacknowledgedStopAsClosed(t *testing.T) {
	t.Parallel()
	w := turn{session: domain.Session{TurnOpen: true}}
	view := store.TurnSnapshot{
		Cancel:  &store.TurnCancel{StopID: "cancel-1", TargetMessageID: "cmd"},
		Pending: []store.TurnControl{{MessageID: "cmd"}},
	}
	if isParkedCancelSnapshot(view) {
		t.Fatal("an unacknowledged client head must receive its own cancellation")
	}
	state := domain.AgentState{Stage: domain.StateStageCompletedFailure}
	first := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandResume}}
	// No receipt lookup is allowed until StopTurn closes this open fence.
	done, err := w.reconcileClose(t.Context(), dbtest.FakeTx(), first, view, state, turncontrol.ProjectPhase(state))
	if err != nil || done || !w.session.TurnOpen {
		t.Fatalf("open stop incorrectly reconciled: done=%t open=%t err=%v", done, w.session.TurnOpen, err)
	}
	view.Pending[0].Scope = store.ScopeSystem
	if !isParkedCancelSnapshot(view) {
		t.Fatal("system head must not inherit a client cancellation")
	}
	view.MessageID = "owner"
	if isParkedCancelSnapshot(view) {
		t.Fatal("the acknowledged owner must settle its cancellation")
	}
}

func TestControlHandoverAfterClose(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	st := store.New()
	ctx := t.Context()
	for _, code := range []string{"", llm.CodeProviderDisabled} {
		key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		worker := turn{pool: pool, store: st, lease: store.TurnLease{TurnKey: key}, messageID: "switch", result: store.TurnResult{Code: code}}
		if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
			return closeTestControl(ctx, tx, &worker)
		}); err != nil {
			t.Fatal(err)
		}
		next := turn{pool: pool, store: st, lease: worker.lease, messageID: worker.messageID}
		view := store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: worker.messageID}}}
		first := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "next", Resume: new(false)}}
		if err := next.open(ctx, first, view); err != nil {
			t.Fatal(err)
		}
		if next.session.TurnOpen || next.session.TurnClock != 1 || next.result != (store.TurnResult{Code: code}) {
			t.Fatalf("lost Finish: open=%t clock=%d result=%+v, want closed clock=1 code=%q", next.session.TurnOpen, next.session.TurnClock, next.result, code)
		}
	}
}

func closeTestControl(ctx context.Context, tx db.Tx, worker *turn) error {
	key := worker.lease.TurnKey
	if _, err := worker.store.CreateSession(ctx, tx, store.CreateSessionParams{ID: key.SessionID, TenantID: key.TenantID}); err != nil {
		return err
	}
	current, err := worker.store.BeginTurn(ctx, tx, store.BeginTurnParams{SessionID: key.SessionID, TenantID: key.TenantID})
	if err != nil {
		return err
	}
	worker.session = current
	if worker.result.Code == "" {
		_, err = worker.store.WithControl("control:switch").AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		})
	}
	if err != nil {
		return err
	}
	state := domain.AgentState{Stage: domain.StateStageCompletedSuccess}
	if err = worker.settleHead(ctx, tx, current, state, store.TurnSnapshot{}, errCommandDone); err != nil {
		return err
	}
	_, err = worker.store.StopTurn(ctx, tx, worker.stopParams())
	return err
}

func TestEmitStopsAppendingAfterDeliveryMismatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	queue := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner := store.TurnControl{MessageID: "owner", Payload: `{"text":"start"}`}
	if _, err := queue.AdmitControl(ctx, key, "", owner); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	if _, err = queue.AckAndInspect(ctx, lease, queuedClient(t, queue, lease, owner.MessageID), -1); err != nil {
		t.Fatal(err)
	}
	worker := turn{turns: queue, lease: lease, messageID: owner.MessageID}
	base, err := queue.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(base+":receipt:owner").FieldValue().FieldValue("delivery", uuid.NewV4().String()).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	event := op.Event{RequestIndex: 1, Content: op.TextDelta{Text: "delta"}}
	if err = worker.emit(ctx, event); err != nil || !worker.streamMismatched {
		t.Fatalf("first mismatch: stopped=%t err=%v", worker.streamMismatched, err)
	}
	// Any second Append would surface ErrTurnLeaseLost. Skipping the write
	// must not change the identity used to settle the durable turn.
	if _, err = queue.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	if err = worker.emit(ctx, event); err != nil || worker.messageID != owner.MessageID || worker.scope == store.ScopeSystem {
		t.Fatalf("unexpected retry or owner change: %v", err)
	}
}

func TestControlAdmissionAndReceipt(t *testing.T) {
	ctx := t.Context()
	queue := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	first := store.TurnControl{MessageID: "first", ExpectedTurnClock: 3, Payload: `{}`}
	next := store.TurnControl{MessageID: "switch", ExpectedTurnClock: 4, Payload: `{"command":{"kind":"config","model":"next","resume":false}}`}
	if _, err := queue.AdmitControl(ctx, key, "", first); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := queue.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	worker := turn{turns: queue, lease: lease, messageID: first.MessageID, session: domain.Session{TurnClock: 4}}
	if err = worker.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.AdmitControl(ctx, key, worker.controls().MessageID, next); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("new clock before Ack: %v", err)
	}
	if err = worker.ack(ctx, worker.controls().Pending[0]); err != nil {
		t.Fatal(err)
	}
	if _, err = queue.AdmitControl(ctx, key, worker.controls().MessageID, next); err != nil {
		t.Fatal(err)
	}
	entry := queuedClient(t, queue, lease, next.MessageID)
	late := store.TurnControl{MessageID: "late", ExpectedTurnClock: 4, Payload: `{"text":"follow up"}`}
	if _, err = queue.AdmitControl(ctx, key, worker.messageID, late); err != nil {
		t.Fatal(err)
	}
	if err = worker.receipt(ctx, entry, "", false, domain.AgentState{}); err != nil {
		t.Fatal(err)
	}
	if after := worker.controls(); after.Version != entry.Version+2 || len(after.Pending) != 1 || after.Pending[0].MessageID != late.MessageID {
		t.Fatalf("receipt after concurrent append: %+v", after)
	}
	page, err := queue.Read(ctx, key, next.MessageID, "")
	if err != nil || page.Result == nil || page.Result.Clock != 0 || page.Result.Code != "" || worker.controls().MessageID != first.MessageID {
		t.Fatalf("independent receipt: %+v, %v", page.Result, err)
	}
	if _, err = queue.Finish(ctx, lease, first, store.TurnResult{Clock: 4}); err != nil {
		t.Fatal(err)
	}
	if retry, retryErr := queue.CheckAdmission(ctx, key, first); retryErr != nil || !retry.Admitted || !retry.Consumed {
		t.Fatalf("retry after Finish: %+v, %v", retry, retryErr)
	}
	first.Payload = `{"changed":true}`
	if _, err = queue.CheckAdmission(ctx, key, first); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("different payload: %v", err)
	}
}

func expireTurnLease(ctx context.Context, t *testing.T, rc *kernelredis.Client, key store.TurnKey) {
	t.Helper()
	raw, err := rc.Raw(ctx)
	if err != nil {
		t.Fatalf("redis raw: %v", err)
	}
	stateKey, err := store.NewTurnStore(rc).StateKey(key)
	if err != nil {
		t.Fatalf("state key: %v", err)
	}
	leaseKey := stateKey + ":lease"
	if _, err := raw.Do(ctx, raw.B().Del().Key(leaseKey).Build()).AsInt64(); err != nil {
		t.Fatalf("expire lease %s: %v", leaseKey, err)
	}
}

func runStaleWorkerOpenTakeover(
	t *testing.T,
	pool *db.Pool,
	rc *kernelredis.Client,
	turns *store.TurnStore,
	st *store.Store,
	key store.TurnKey,
	first turncontrol.Input,
	view store.TurnSnapshot,
	msgID string,
	wantClock int64,
) {
	t.Helper()
	ctx := t.Context()
	leaseA, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire leaseA: ok=%t err=%v", ok, err)
	}
	var workerB turn
	var baselineB store.SessionBaseline
	pausedPool := &beforeWriteTx{
		TenantTransactor: pool,
		intercept: func() {
			expireTurnLease(ctx, t, rc, key)
			leaseB, gotB, acqErr := turns.Acquire(ctx, key)
			if acqErr != nil || !gotB {
				t.Fatalf("acquire leaseB: ok=%t err=%v", gotB, acqErr)
			}
			workerB = turn{
				pool: pool, turns: turns, store: st.WithLease(leaseB.Token),
				lease: leaseB, messageID: msgID,
			}
			if openErr := workerB.open(ctx, first, view); openErr != nil {
				t.Fatalf("Worker B open failed: %v", openErr)
			}
			if readErr := pool.WithinTenantRead(ctx, key.TenantID, func(rCtx context.Context, r db.Reader) error {
				var baseErr error
				baselineB, baseErr = st.GetSessionBaseline(rCtx, r, key.TenantID, key.SessionID)
				return baseErr
			}); readErr != nil {
				t.Fatalf("read Worker B baseline: %v", readErr)
			}
		},
	}
	workerA := turn{
		pool: pausedPool, turns: turns, store: st.WithLease(leaseA.Token),
		lease: leaseA, messageID: msgID,
	}
	if openErr := workerA.open(ctx, first, view); !errors.Is(openErr, store.ErrTurnLeaseLost) {
		t.Fatalf("stale Worker A open err = %v, want ErrTurnLeaseLost", openErr)
	}
	assertWorkerBStillOwnsTurn(t, pool, st, &workerB, wantClock, baselineB)
}

func assertWorkerBStillOwnsTurn(t *testing.T, pool *db.Pool, st *store.Store, workerB *turn, wantClock int64, wantBaseline store.SessionBaseline) {
	t.Helper()
	ctx := t.Context()
	if err := pool.WithinTenantRead(ctx, workerB.session.TenantID, func(rCtx context.Context, r db.Reader) error {
		got, err := st.GetSessionBaseline(rCtx, r, workerB.session.TenantID, workerB.session.ID)
		if err != nil {
			return err
		}
		if !got.Exists || got.TurnClock != wantClock || !got.TurnOpen || got.LeaseTokenHash != wantBaseline.LeaseTokenHash {
			t.Fatalf("post-race baseline = %+v, want clock=%d open=true hash=%q", got, wantClock, wantBaseline.LeaseTokenHash)
		}
		return nil
	}); err != nil {
		t.Fatalf("read post-race baseline: %v", err)
	}
	if err := workerB.lockedPG(ctx, func(txCtx context.Context, tx db.Tx, current domain.Session) error {
		if _, err := workerB.store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		}); err != nil {
			return err
		}
		_, err := workerB.store.StopTurn(txCtx, tx, workerB.stopParams())
		return err
	}); err != nil {
		t.Fatalf("successor Worker B fenced close failed after stale Worker A attempted open: %v", err)
	}
}

func TestStaleWorkerOpenFencedAfterTakeover(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 4)
	rc := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(rc)
	st := store.New()

	for _, tc := range []struct {
		name      string
		leaveOpen bool
	}{
		{name: "command_on_closed_session", leaveOpen: false},
		{name: "recovery_on_open_session", leaveOpen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
			seedSessionForTakeover(t, pool, st, key, tc.leaveOpen)
			view, first, msgID := admitTakeoverWork(t, turns, key, tc.leaveOpen)
			runStaleWorkerOpenTakeover(t, pool, rc, turns, st, key, first, view, msgID, 2)
		})
	}
}

func seedSessionForTakeover(t *testing.T, pool *db.Pool, st *store.Store, key store.TurnKey, leaveOpen bool) {
	t.Helper()
	ctx := t.Context()
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: key.SessionID, TenantID: key.TenantID}); err != nil {
			return err
		}
		cur, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if _, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: cur.Fence(),
			Commits: []store.CommitInput{{
				SourceEventID: "seed-msg",
				Payload:       domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "seed"}}},
			}},
		}); err != nil {
			return err
		}
		if !leaveOpen {
			_, err = st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: key.TenantID, SessionID: key.SessionID, Fence: cur.Fence()})
		}
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

func queuedClient(t *testing.T, turns *store.TurnStore, lease store.TurnLease, id string) store.TurnControl {
	t.Helper()
	view, err := turns.Inspect(t.Context(), lease.TurnKey)
	if err != nil || len(view.Pending) == 0 || view.Pending[0].MessageID != id || view.Pending[0].Scope != store.ScopeClient {
		t.Fatalf("expected queued client %q: %+v, %v", id, view, err)
	}
	return view.Pending[0]
}

func admitTakeoverWork(t *testing.T, turns *store.TurnStore, key store.TurnKey, leaveOpen bool) (store.TurnSnapshot, turncontrol.Input, string) {
	t.Helper()
	ctx := t.Context()
	if leaveOpen {
		if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "seed-msg", ExpectedTurnClock: 0, Payload: `{"text":"seed"}`}); err != nil {
			t.Fatalf("admit seed-msg: %v", err)
		}
		l0, ok, err := turns.Acquire(ctx, key)
		if err != nil || !ok {
			t.Fatalf("acquire seed lease: ok=%t err=%v", ok, err)
		}
		if _, err = turns.AckAndInspect(ctx, l0, queuedClient(t, turns, l0, "seed-msg"), -1); err != nil {
			t.Fatalf("ack seed-msg: %v", err)
		}
		if _, err = turns.Relinquish(ctx, l0, true); err != nil {
			t.Fatalf("relinquish seed lease: %v", err)
		}
		return store.TurnSnapshot{MessageID: "seed-msg"}, turncontrol.Input{}, "seed-msg"
	}
	const cmdID = "cmd-switch"
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{
		MessageID: cmdID, ExpectedTurnClock: 1, Payload: `{"command":{"kind":"config","model":"next","resume":false}}`,
	}); err != nil {
		t.Fatalf("admit cmd: %v", err)
	}
	cmd := turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "next", Resume: new(false)}
	return store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: cmdID, ExpectedTurnClock: 1}}}, turncontrol.Input{Command: &cmd}, cmdID
}

func TestStaleWorkerColdCreateFencedAfterTakeover(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 4)
	rc := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(rc)
	st := store.New()
	ctx := t.Context()

	tenant := uuid.NewV7()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-5"}
	first := turncontrol.Input{Actor: uuid.NewV7(), Conversation: uuid.NewV7(), Settings: &settings, Text: "hello"}
	sid, err := turncontrol.SessionID(tenant, first.Actor, first.Conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sid}
	const msgID = "cold-first"
	if _, err = turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: msgID, ExpectedTurnClock: 0, Payload: `{"text":"hello"}`}); err != nil {
		t.Fatal(err)
	}
	view := store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: msgID, ExpectedTurnClock: 0}}}
	runStaleWorkerOpenTakeover(t, pool, rc, turns, st, key, first, view, msgID, 1)
}

func TestColdCreatorExpiresBeforeTakingCreationLock(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 4)
	rc := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(rc)
	st := store.New()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tenant := uuid.NewV7()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "test"}
	first := turncontrol.Input{Actor: uuid.NewV7(), Conversation: uuid.NewV7(), Settings: &settings, Text: "hello"}
	sid, err := turncontrol.SessionID(tenant, first.Actor, first.Conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sid}
	payload, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	msg := store.TurnControl{MessageID: "first", Payload: string(payload)}
	if _, err = turns.AdmitControl(ctx, key, "", msg); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("opening: %+v %v", view, err)
	}
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := rc.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n, expireErr := raw.Do(ctx, raw.B().Pexpire().Key(base+":lease").Milliseconds(500).Build()).AsInt64(); expireErr != nil || n != 1 {
		t.Fatalf("shorten lease: %d %v", n, expireErr)
	}
	paused := &beforeWriteTx{TenantTransactor: pool, intercept: func() {
		// The original worker has verified the lease but has not started its transaction.
		if damageErr := raw.Do(ctx, raw.B().Lset().Key(base+":controls").Index(0).Element("damaged").Build()).Error(); damageErr != nil {
			t.Fatal(damageErr)
		}
		retireDamagedOpening(ctx, t, pool, st, turns, key)
	}}
	old := turn{pool: paused, turns: turns, store: st.WithLease(lease.Token), lease: lease, mirror: view}
	if _, err = old.startExecution(ctx, view); !paused.once || !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("expired cold creator: paused=%t err=%v", paused.once, err)
	}
	if err = pool.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		baseline, readErr := st.GetSessionBaseline(ctx, r, tenant, sid)
		if baseline.Exists {
			t.Error("expired owner created a session after cleanup")
		}
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
}

func retireDamagedOpening(ctx context.Context, t *testing.T, pool *db.Pool, st *store.Store, turns *store.TurnStore, key store.TurnKey) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
		lease, ok, err := turns.Acquire(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		view, err := turns.Inspect(ctx, key)
		if err != nil || len(view.Pending) != 1 || !view.Pending[0].Corrupted {
			t.Fatalf("damaged opening: %+v %v", view, err)
		}
		next := turn{pool: pool, turns: turns, store: st.WithLease(lease.Token), lease: lease, mirror: view}
		if ready, startErr := next.startExecution(ctx, view); startErr != nil || ready {
			t.Fatalf("retire: ready=%t err=%v", ready, startErr)
		}
		return
	}
}

func TestStaleWorkerOpenFencedAfterSuccessorPreTurnRejection(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 4)
	rc := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(rc)
	st := store.New()
	ctx := t.Context()

	tenant := uuid.NewV7()
	key := store.TurnKey{TenantID: tenant, SessionID: public.NewSessionID()}
	providerID := llm.NewProviderID()
	now := time.Now().UTC()
	providerRec := store.ProviderRecord{
		ID:          providerID,
		TenantID:    tenant,
		DisplayName: "openai",
		Protocol:    llm.ProtocolResponses,
		ConfigJSON:  []byte(`{"base_url":"https://api.example.com/v1","default_model":"gpt-5"}`),
		ModelsJSON:  []byte(`[]`),
		AuthMode:    llm.AuthModeNone,
		Enabled:     false,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateProvider(txCtx, tx, providerRec); err != nil {
			return err
		}
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: key.SessionID, TenantID: tenant}); err != nil {
			return err
		}
		cur, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if _, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: key.SessionID, Fence: cur.Fence(),
			Commits: []store.CommitInput{
				{SourceEventID: "seed-settings", Payload: domain.LlmSettingsSnapshotPayload{ProviderID: providerID, Protocol: llm.ProtocolResponses, Model: "gpt-5"}},
				{SourceEventID: "seed-1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}},
			},
		}); err != nil {
			return err
		}
		if _, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: key.SessionID, Fence: cur.Fence(),
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		}); err != nil {
			return err
		}
		_, err = st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: tenant, SessionID: key.SessionID, Fence: cur.Fence()})
		return err
	}); err != nil {
		t.Fatalf("seed closed session: %v", err)
	}

	const msgID = "rejected-msg"
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{
		MessageID: msgID, ExpectedTurnClock: 1, Payload: `{"text":"hello"}`,
	}); err != nil {
		t.Fatal(err)
	}
	leaseA, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire leaseA: ok=%t err=%v", ok, err)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != msgID || view.Pending[0].ExpectedTurnClock != 1 || view.Pending[0].Raw == "" {
		t.Fatalf("expected exact delivery before takeover: %+v, %v", view, err)
	}

	pausedPool := &beforeWriteTx{
		TenantTransactor: pool,
		intercept: func() {
			expireTurnLease(ctx, t, rc, key)
			leaseB, gotB, acqErr := turns.Acquire(ctx, key)
			if acqErr != nil || !gotB {
				t.Fatalf("acquire leaseB: ok=%t err=%v", gotB, acqErr)
			}
			workerB := turn{
				pool: pool, turns: turns, store: st.WithLease(leaseB.Token),
				lease: leaseB, mirror: view,
			}
			ready, startErr := workerB.startExecution(ctx, view)
			if startErr != nil || ready {
				t.Fatalf("workerB startExecution = (%t, %v), want (false, nil) after settling provider_disabled", ready, startErr)
			}
			// Re-enable provider before stale Worker A resumes.
			if enableErr := pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
				enabledRec := providerRec
				enabledRec.Enabled = true
				enabledRec.UpdatedAt = now.Add(time.Second)
				_, updErr := st.UpdateProvider(txCtx, tx, enabledRec)
				return updErr
			}); enableErr != nil {
				t.Fatalf("re-enable provider: %v", enableErr)
			}
		},
	}

	workerA := turn{
		pool: pausedPool, turns: turns, store: st.WithLease(leaseA.Token),
		lease: leaseA, mirror: view,
	}
	if _, startErr := workerA.startExecution(ctx, view); !errors.Is(startErr, store.ErrTurnLeaseLost) {
		t.Fatalf("stale Worker A startExecution err = %v, want ErrTurnLeaseLost", startErr)
	}

	// Verify PG stays closed with clock=1 and ZERO ghost message persisted.
	if err = pool.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, tenant, key.SessionID)
		if getErr != nil {
			return getErr
		}
		if sess.TurnOpen || sess.TurnClock != 1 {
			t.Fatalf("post-rejection session = (open=%t clock=%d), want (false, 1)", sess.TurnOpen, sess.TurnClock)
		}
		if _, found, findErr := st.FindInput(rCtx, r, tenant, key.SessionID, msgID); findErr != nil || found {
			t.Fatalf("rejected input persisted as ghost: found=%t err=%v", found, findErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	page, err := turns.Read(ctx, key, msgID, "")
	if err != nil || page.Result == nil || page.Result.Code != llm.CodeProviderDisabled {
		t.Fatalf("Redis receipt = (%+v, %v), want %s", page.Result, err, llm.CodeProviderDisabled)
	}
}

func TestStaleWorkerClosedTurnBaselineAndStreamFence(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 4)
	rc := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(rc)
	st := store.New()
	ctx := t.Context()

	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionForTakeover(t, pool, st, key, true)

	// Closing the same turn changes the open flag without advancing its clock.
	var base store.SessionBaseline
	var cur domain.Session
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(rCtx context.Context, r db.Reader) error {
		var err error
		base, err = st.GetSessionBaseline(rCtx, r, key.TenantID, key.SessionID)
		if err != nil {
			return err
		}
		cur, err = st.GetSession(rCtx, r, key.TenantID, key.SessionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		closed, err := st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: key.TenantID, SessionID: key.SessionID, Fence: cur.Fence()})
		if err == nil && (!base.TurnOpen || closed.TurnOpen || closed.Fence() != cur.Fence()) {
			t.Fatalf("expected the same turn to close: before=%+v after=%+v", base, closed)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, lockErr := st.LockSessionMatchingBaseline(txCtx, tx, key.TenantID, key.SessionID, base)
		return lockErr
	}); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("LockSessionMatchingBaseline after close = %v, want ErrTurnLeaseLost", err)
	}

	// Both inference and compaction must observe a cancellation before dispatch.
	const msgID = "stream-fence-msg"
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: msgID, ExpectedTurnClock: 0, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%t err=%v", ok, err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, msgID), -1); err != nil {
		t.Fatal(err)
	}
	snap, err := turns.Inspect(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = turns.Cancel(ctx, key, msgID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	w := turn{turns: turns, lease: lease, dispatchVersion: snap.Version}
	if err = w.checkDispatchControls(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkDispatchControls after StopTurn err = %v, want context.Canceled", err)
	}
	if err = w.verifyRunningLease(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, domain.ErrDispatchCheckFailed) {
		t.Fatalf("running lease after StopTurn err = %v, want context.Canceled only", err)
	}
	if _, err = turns.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	if err = w.verifyRunningLease(ctx); !errors.Is(err, store.ErrTurnLeaseLost) || errors.Is(err, domain.ErrDispatchCheckFailed) {
		t.Fatalf("released lease err = %v, want lease loss only", err)
	}
}

func TestStopRaceAfterCompletedSuccessPreservesDurableOutcome(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	st := store.New()
	ctx := t.Context()

	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	var openSession domain.Session
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: key.SessionID, TenantID: key.TenantID}); err != nil {
			return err
		}
		var err error
		openSession, err = st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		res, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: openSession.Fence(),
			Commits: []store.CommitInput{{SourceEventID: "m1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}}},
		})
		if err != nil {
			return err
		}
		openSession.HeadCommitIndex = res.CommitIndex
		res, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: openSession.Fence(),
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		})
		if err != nil {
			return err
		}
		openSession.HeadCommitIndex = res.CommitIndex
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	worker := turn{pool: pool, store: st, session: openSession, messageID: "m1"}
	stopView := store.TurnSnapshot{
		MessageID: "m1",
		Cancel:    &store.TurnCancel{Reason: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}},
	}
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		state := domain.AgentState{Stage: domain.StateStageCompletedSuccess}
		if err := worker.settleHead(txCtx, tx, openSession, state, stopView, nil); err != nil {
			return err
		}
		_, err := worker.store.StopTurn(txCtx, tx, worker.stopParams())
		return err
	}); err != nil {
		t.Fatalf("settleHead on completed turn with late stop: %v", err)
	}
	if worker.result != (store.TurnResult{}) {
		t.Fatalf("result = %+v, want empty (CompletedSuccess must not be overwritten)", worker.result)
	}
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, err := st.GetSession(rCtx, r, key.TenantID, key.SessionID)
		if err != nil {
			return err
		}
		state, err := st.GetStateAt(rCtx, r, store.GetStateAtParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if sess.TurnOpen || sess.HeadCommitIndex != openSession.HeadCommitIndex || state.Stage != domain.StateStageCompletedSuccess {
			t.Fatalf("post-close state = (open=%t head=%d stage=%s), want (false, %d, CompletedSuccess)",
				sess.TurnOpen, sess.HeadCommitIndex, state.Stage, openSession.HeadCommitIndex)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenClosedAwaitPending(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	st := store.New().WithLease("lease-await")
	ctx := t.Context()

	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	awaitTimeout := time.Now().UTC().Add(time.Minute)
	awaitCall := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(),
		CallID:     "call_await_1",
		Name:       "await_event",
		Arguments:  []byte(`{"message":"waiting","timeout":30}`),
		Kind:       domain.PendingCallKindAwaitEvent,
		TimeoutAt:  &awaitTimeout,
	}
	var closedSession domain.Session
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: key.SessionID, TenantID: key.TenantID}); err != nil {
			return err
		}
		open, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if _, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence(),
			Commits: []store.CommitInput{
				{SourceEventID: "m1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "first"}}}},
			},
		}); err != nil {
			return err
		}
		if _, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence(),
			Commits: []store.CommitInput{
				{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{awaitCall}}},
			},
		}); err != nil {
			return err
		}
		closedSession, err = st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence()})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	worker := turn{
		pool: pool, store: st,
		lease:     store.TurnLease{TurnKey: key, Token: "lease-await"},
		messageID: "m2",
	}
	baseline := store.SessionBaseline{
		Exists:      true,
		RevertClock: closedSession.RevertClock,
		TurnClock:   closedSession.TurnClock,
		TurnOpen:    false,
	}
	open := func(first turncontrol.Input) error {
		return pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			locked, err := st.WithLease("").LockSessionStateMatchingBaseline(txCtx, tx, key.TenantID, key.SessionID, baseline)
			if err != nil {
				return err
			}
			state, err := turncontrol.StateAtHeadLocked(txCtx, st, tx, locked.Session)
			if err != nil {
				return err
			}
			if err = worker.finalizeOpenLocked(txCtx, tx, locked, first, baseline, state.AtSafePoint(), 0); err != nil {
				return err
			}
			if first.Text == "" {
				return worker.stopLockedTurn(txCtx, tx)
			}
			return nil
		})
	}
	if err := open(turncontrol.Input{}); err != nil {
		t.Fatalf("open without new input: %v", err)
	}
	if worker.knownState == nil || worker.knownState.Stage != domain.StateStageAwaitPending ||
		len(worker.knownState.PendingCalls) != 1 || worker.knownState.PendingCalls[0].InstanceID != awaitCall.InstanceID {
		t.Fatalf("open without new input lost wait %s: %+v", awaitCall.InstanceID, worker.knownState)
	}
	baseline.TurnClock = worker.session.TurnClock
	worker.knownState = nil
	first := turncontrol.Input{Text: "follow-up while awaiting"}
	if err := open(first); err != nil {
		t.Fatalf("open with new input: %v", err)
	}
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		snap, err := st.GetTurnSnapshot(ctx, r, store.TurnSnapshotParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if snap.Session.HeadCommitIndex != closedSession.HeadCommitIndex+1 || snap.State.Stage != domain.StateStageUserMessage || len(snap.State.PendingCalls) != 0 {
			t.Fatalf("open with new input: head=%d, state=%+v", snap.Session.HeadCommitIndex, snap.State)
		}
		group, err := st.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: key.TenantID, SessionID: key.SessionID, CommitIndex: snap.Session.HeadCommitIndex})
		if err != nil {
			return err
		}
		if len(group) != 3 {
			t.Fatalf("want one interruption, pending snapshot and input, got %+v", group)
		}
		tool, toolOK := group[0].Payload.(domain.CompletedToolPayload)
		pending, pendingOK := group[1].Payload.(domain.PendingToolsSnapshotPayload)
		message, messageOK := group[2].Payload.(domain.UserMessagePayload)
		if !toolOK || tool.Call.InstanceID != awaitCall.InstanceID || tool.SettlementKind != domain.SettlementInterrupted ||
			!pendingOK || len(pending.Calls) != 0 || !messageOK || len(message.Parts) != 1 || message.Parts[0].Text != first.Text {
			t.Fatalf("unexpected wait interruption group: %+v", group)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
