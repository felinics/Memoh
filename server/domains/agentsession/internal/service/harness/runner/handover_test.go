package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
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

type stubBoundModel struct {
	streamCalls int
}

type stubModelResolver struct {
	bound llm.BoundModel
}

type mixedSteerModel struct {
	replay []llm.InputItem
}

func (m *stubBoundModel) Profile() llm.ModelProfile { return (&mixedSteerModel{}).Profile() }

func (m *stubBoundModel) Stream(context.Context, llm.StreamRequest, func(llm.StreamEvent) error) (llm.StreamResult, error) {
	m.streamCalls++
	return llm.StreamResult{}, nil
}

func (r stubModelResolver) BindModel(context.Context, uuid.UUID, llm.ProviderID, string) (llm.BoundModel, error) {
	return r.bound, nil
}

func (*mixedSteerModel) Profile() llm.ModelProfile {
	return llm.ModelProfile{
		Protocol: llm.ProtocolResponses, Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		EndpointDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Model:          llm.ModelSpec{ID: "mock-model", ContextWindow: new(int64(256000)), SupportsTools: new(true)},
		Compaction:     llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto},
	}
}

func (m *mixedSteerModel) Stream(_ context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
	res := llm.StreamResult{Model: "mock-model", Usage: llm.Usage{InputTokens: new(int64(10)), OutputTokens: new(int64(5)), TotalTokens: new(int64(15))}}
	if len(req.Input) > 1 {
		m.replay = req.Input
		res.FinishReason = llm.FinishReasonStop
		return res, emit(llm.OutputItemEvent{Item: llm.MessageItem{ID: "answer", Role: llm.RoleAssistant, Phase: llm.MessagePhaseFinal, Text: "done"}})
	}
	for _, call := range []llm.ToolCallItem{
		{ID: "fc_a", CallID: "a", Name: "spawn_terminal", Arguments: []byte(`{"cmd":"echo a"}`)},
		{ID: "fc_wait", CallID: "wait", Name: domain.AwaitEventToolName, Arguments: []byte(`{"message":"waiting","timeout":300}`)},
		{ID: "fc_b", CallID: "b", Name: "lookup", Arguments: []byte(`{"query":"example"}`)},
	} {
		if err := emit(llm.OutputItemEvent{Item: call}); err != nil {
			return res, err
		}
	}
	res.FinishReason = llm.FinishReasonToolCalls
	return res, nil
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

func TestDeferredAnswerBeforeOpening(t *testing.T) {
	t.Parallel()
	baseline := store.SessionBaseline{TurnOpen: true, TurnClock: 3, RevertClock: 1, CompletionResetPending: true}
	resume := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandResume}}
	for _, tc := range []struct {
		name  string
		input turncontrol.Input
		clock int64
		next  bool
	}{
		{"fresh input", turncontrol.Input{Text: "next"}, 3, true},
		{"follow-up", turncontrol.Input{Text: "same", Predecessor: "owner"}, 3, false},
		{"old revision", turncontrol.Input{Text: "stale", ManagedRevertClock: new(int64)}, 3, false},
		{"queued command", resume, 3, true},
		{"opened command", resume, 2, false},
		{"revision-bound form", turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandCreateAsk}}, 2, true},
		{"recovery", turncontrol.Input{System: &turncontrol.SystemControl{RecoveryResume: &turncontrol.RecoveryResumeControl{}}}, 3, false},
	} {
		view := store.TurnSnapshot{Pending: []store.TurnControl{{ExpectedTurnClock: tc.clock}}}
		if got := opensNextTurn(tc.input, view, baseline); got != tc.next {
			t.Errorf("%s opens next turn = %t, want %t", tc.name, got, tc.next)
		}
	}
}

func TestOnlyHeadFollowUpContinuesAnsweredTurn(t *testing.T) {
	t.Parallel()
	worker := turn{session: domain.Session{TurnOpen: true, TurnClock: 3, RevertClock: 1, CompletionResetPending: true}}
	state := domain.AgentState{Stage: domain.StateStageCompletedSuccess}
	follow := store.TurnControl{Payload: `{"text":"follow-up","predecessor":"owner","managed_revert_clock":1}`}
	command := store.TurnControl{Payload: `{"command":{"kind":"resume"}}`}
	stale := store.TurnControl{Payload: `{"text":"stale","predecessor":"owner","managed_revert_clock":0}`}
	for _, tc := range []struct {
		pending []store.TurnControl
		close   bool
	}{
		{[]store.TurnControl{follow, command}, false},
		{[]store.TurnControl{command, follow}, true},
		{[]store.TurnControl{stale}, true},
	} {
		view := store.TurnSnapshot{MessageID: "owner", Pending: tc.pending}
		if got := worker.canReconcileParked(turncontrol.Input{}, view, state, turncontrol.ProjectPhase(state)); got != tc.close {
			t.Errorf("close with queue %+v = %t, want %t", tc.pending, got, tc.close)
		}
	}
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

func TestOnlyQueuedRecoveryReleasesExecutionWait(t *testing.T) {
	t.Parallel()
	deadline := time.Now().UTC().Add(time.Hour)
	deadlineState := domain.AgentState{Stage: domain.StateStageAwaitPending, PendingCalls: []domain.PendingToolCall{{
		InstanceID: "wait", DispatchID: "dispatch", Kind: domain.PendingCallKindAwaitExecution, TimeoutAt: &deadline,
		WorkspaceID: "wks_01h455vb4pex5vsknk084sn02q", ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm",
	}}}
	noDeadlineState := domain.AgentState{Stage: domain.StateStageAwaitPending, PendingCalls: []domain.PendingToolCall{{
		InstanceID: "wait", DispatchID: "dispatch", Kind: domain.PendingCallKindAwaitExecution,
		WorkspaceID: "wks_01h455vb4pex5vsknk084sn02q", ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm",
	}}}
	recovery, err := turncontrol.NewRecoveryResumeControl(1, 4, 12)
	if err != nil {
		t.Fatal(err)
	}
	staleRecovery, err := turncontrol.NewRecoveryResumeControl(1, 3, 12)
	if err != nil {
		t.Fatal(err)
	}
	wrongHeadRecovery, err := turncontrol.NewRecoveryResumeControl(1, 4, 11)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		state   domain.AgentState
		first   turncontrol.Input
		view    store.TurnSnapshot
		release bool
	}{
		{"acknowledged system owner", deadlineState, turncontrol.Input{}, store.TurnSnapshot{MessageID: "sys:owner", Scope: store.ScopeSystem}, false},
		{"queued recovery", deadlineState, turncontrol.Input{System: &recovery}, store.TurnSnapshot{}, true},
		{"queued recovery with a stop", deadlineState, turncontrol.Input{System: &recovery}, store.TurnSnapshot{Cancel: &store.TurnCancel{StopID: "stop"}}, false},
		{"zero-deadline matching recovery proceeds", noDeadlineState, turncontrol.Input{System: &recovery}, store.TurnSnapshot{}, false},
		{"zero-deadline stale turn clock releases", noDeadlineState, turncontrol.Input{System: &staleRecovery}, store.TurnSnapshot{}, true},
		{"zero-deadline wrong head releases", noDeadlineState, turncontrol.Input{System: &wrongHeadRecovery}, store.TurnSnapshot{}, true},
	} {
		w := turn{scope: store.ScopeSystem}
		w.recordBaseline(domain.Session{TurnClock: 4, RevertClock: 1, MainTrackCommitIndex: 12, TurnOpen: true})
		done, reconcileErr := w.reconcileClose(t.Context(), dbtest.FakeTx(), tc.first, tc.view, tc.state, turncontrol.ProjectPhase(tc.state))
		if reconcileErr != nil || done != tc.release || w.releaseOnly != tc.release || !w.session.TurnOpen {
			t.Fatalf("%s: done=%t releaseOnly=%t open=%t err=%v", tc.name, done, w.releaseOnly, w.session.TurnOpen, reconcileErr)
		}
	}
}

func TestRecoveryHandoffDistinguishesOpenAndParkedWaits(t *testing.T) {
	t.Parallel()
	deadline := time.Now().UTC().Add(time.Hour)
	state := domain.AgentState{Stage: domain.StateStageAwaitPending, PendingCalls: []domain.PendingToolCall{{
		InstanceID: "wait", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &deadline,
		Arguments: []byte(`{"events":["terminal:job:exited"],"message":"waiting","timeout":3600}`),
	}}}
	recovery, err := turncontrol.NewRecoveryResumeControl(1, 4, 12)
	if err != nil {
		t.Fatal(err)
	}
	for _, open := range []bool{true, false} {
		var w turn
		w.recordBaseline(domain.Session{TurnClock: 4, RevertClock: 1, MainTrackCommitIndex: 12, TurnOpen: open})
		for _, first := range []turncontrol.Input{{}, {System: &recovery}} {
			view := store.TurnSnapshot{}
			if first.System == nil {
				view.MessageID = "owner"
			}
			done, reconcileErr := w.reconcileClose(t.Context(), dbtest.FakeTx(), first, view, state, turncontrol.ProjectPhase(state))
			if reconcileErr != nil || done == open || w.session.TurnOpen != open {
				t.Fatalf("open=%t: reconcile wait before registration or after parking: done=%t err=%v", open, done, reconcileErr)
			}
		}
	}
	var w turn
	w.recordBaseline(domain.Session{TurnClock: 5, RevertClock: 1, MainTrackCommitIndex: 14})
	next := domain.AgentState{Stage: domain.StateStageToolCompleted}
	done, err := w.reconcileClose(t.Context(), dbtest.FakeTx(), turncontrol.Input{System: &recovery}, store.TurnSnapshot{}, next, turncontrol.ProjectPhase(next))
	if err != nil || !done || w.session.TurnOpen {
		t.Fatalf("stale recovery reopened a newer frontier: done=%t err=%v", done, err)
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
	if err = worker.receipt(ctx, entry, "", false); err != nil {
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

func TestCancelledIdleProgressReportsCancelledWithoutWriting(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	st := store.New()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionForTakeover(t, pool, st, key, false)
	ctx := t.Context()
	readSession := func() domain.Session {
		t.Helper()
		var session domain.Session
		if err := pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
			var err error
			session, err = st.GetSession(ctx, r, key.TenantID, key.SessionID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return session
	}
	before := readSession()
	note := store.TurnControl{
		MessageID: uuid.NewV7().String(), ExpectedTurnClock: before.TurnClock,
		Payload: `{"command":{"kind":"progress","text":"cancel before consumption"}}`,
	}
	if _, err := turns.AdmitControl(ctx, key, "", note); err != nil {
		t.Fatal(err)
	}
	if err := turns.Cancel(ctx, key, note.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	r := New(pool, st, nil, turns, nil, nil, 1)
	worker := &turn{pool: pool, turns: turns, lease: lease, wakePending: r.wakePending}
	if outcome, runErr := r.run(ctx, worker); runErr != nil || outcome != metrics.TurnOutcomeCancelled {
		t.Fatalf("runner outcome=%q err=%v, want cancelled", outcome, runErr)
	}
	after := readSession()
	if after.TurnOpen || after.TurnClock != before.TurnClock || after.HeadCommitIndex != before.HeadCommitIndex ||
		after.CommitSeq != before.CommitSeq || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("cancelled progress changed session: before=%+v after=%+v", before, after)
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
	msgID := uuid.NewV7().String()
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{
		Scope: store.ScopeClient, MessageID: msgID, ExpectedTurnClock: cur.TurnClock, Payload: `{"text":"next"}`,
	}); err != nil {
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
	stub := &stubBoundModel{}
	w := turn{pool: pool, store: st.WithLease(lease.Token), models: stubModelResolver{bound: stub}, turns: turns, lease: lease, dispatchVersion: snap.Version}
	if err = pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var openErr error
		w.session, openErr = w.store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if openErr != nil {
			return openErr
		}
		_, appendErr := w.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: w.session.Fence(),
			Commits: []store.CommitInput{
				{SourceEventID: "settings:" + msgID, Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "mock-model"}},
				{SourceEventID: msgID, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "next"}}}},
			},
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	machine, err := w.machine("")
	if err != nil {
		t.Fatal(err)
	}
	if _, streamErr := machine.RequestLLM(ctx, nil); !errors.Is(streamErr, context.Canceled) {
		t.Fatalf("fenced Stream after StopTurn err = %v, want context.Canceled", streamErr)
	}
	if stub.streamCalls != 0 {
		t.Fatalf("underlying model Stream called %d times after StopTurn, want 0", stub.streamCalls)
	}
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

func TestSteerMixedToolBatchReplay(t *testing.T) {
	t.Run("drive", func(t *testing.T) { checkMixedSteer(t, false) })
	t.Run("atomic input", func(t *testing.T) { checkMixedSteer(t, true) })
}

func checkMixedSteer(t *testing.T, consumeDirectly bool) {
	t.Helper()
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	first := turncontrol.Input{Actor: uuid.NewV7(), Conversation: uuid.NewV7(), Text: "first", Settings: &domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "mock-model",
	}}
	tenant := uuid.NewV7()
	id, err := turncontrol.SessionID(tenant, first.Actor, first.Conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	if _, err = turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "m1", Payload: `{"text":"first"}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	model := &mixedSteerModel{}
	st := store.New().WithLease(lease.Token)
	w := &turn{
		pool: pool, store: st, turns: turns, lease: lease, models: stubModelResolver{bound: model},
		messageID: "m1", scope: store.ScopeClient,
	}
	if err = w.open(ctx, first, store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: "m1"}}}); err != nil {
		t.Fatal(err)
	}
	if err = w.ack(ctx, queuedClient(t, turns, lease, "m1")); err != nil {
		t.Fatal(err)
	}
	machine, err := w.machine("")
	if err != nil {
		t.Fatal(err)
	}
	state, err := w.nextState(ctx, machine)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.driveStep(ctx, machine, w.controls(), state); err != nil {
		t.Fatal(err)
	}
	// Steer at the safe point where all three calls are still pending.
	var before int64
	if err = pool.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
		current, readErr := st.GetSession(rCtx, r, tenant, id)
		if readErr != nil {
			return readErr
		}
		before = current.HeadCommitIndex
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, key, "m1", store.TurnControl{MessageID: "m2", ExpectedTurnClock: 1, Payload: `{"text":"follow-up","predecessor":"m1"}`}); err != nil {
		t.Fatal(err)
	}
	if err = w.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if consumeDirectly {
		// Exercise input settlement independently of the scheduler's deferral.
		pending, readErr := w.nextState(ctx, machine)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if inv, ok := machine.(cacheInvalidator); ok {
			inv.InvalidateCache()
		}
		if err = w.consume(ctx, machine, w.controls().Pending[0], pending); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.drive(ctx, machine); err != nil {
		t.Fatalf("drive after Steer: %v", err)
	}
	if err = w.release(ctx, w.result); err != nil {
		t.Fatal(err)
	}
	checkMixedSteerReplay(t, model.replay)
	if err = pool.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		group, readErr := st.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: tenant, SessionID: id, CommitIndex: before + 1})
		if readErr != nil {
			return readErr
		}
		if !consumeDirectly {
			if len(group) != 3 {
				t.Fatalf("expected two ordinary settlements and the remaining wait: %+v", group)
			}
			for i, callID := range []string{"a", "b"} {
				tool, ok := group[i].Payload.(domain.CompletedToolPayload)
				if !ok || tool.Call.CallID != callID || tool.SettlementKind != domain.SettlementExecuted {
					t.Fatalf("ordinary tool did not execute before Steer: %+v", group)
				}
			}
			left, ok := group[2].Payload.(domain.PendingToolsSnapshotPayload)
			if !ok || len(left.Calls) != 1 || left.Calls[0].CallID != "wait" {
				t.Fatalf("ordinary settlement lost the wait: %+v", group)
			}
			group, readErr = st.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: tenant, SessionID: id, CommitIndex: before + 2})
			if readErr != nil {
				return readErr
			}
		}
		if len(group) != 3 || group[2].SourceEventID != "m2" || group[2].CommitType != domain.CommitTypeIndexEventSteerUserMessage {
			t.Fatalf("expected one settlement group ending in Steer: %+v", group)
		}
		wait, completed := group[0].Payload.(domain.CompletedToolPayload)
		pending, snapshot := group[1].Payload.(domain.PendingToolsSnapshotPayload)
		if !completed || wait.Call.CallID != "wait" || wait.SettlementKind != domain.SettlementInterrupted || !snapshot {
			t.Fatalf("unexpected wait interruption: %+v", group)
		}
		if consumeDirectly && (len(pending.Calls) != 2 || pending.Calls[0].CallID != "a" || pending.Calls[1].CallID != "b") {
			t.Fatalf("unexpected mixed settlement: %+v", group)
		}
		if !consumeDirectly && len(pending.Calls) != 0 {
			t.Fatalf("Steer left a pending tool: %+v", pending)
		}
		current, readErr := st.GetSession(ctx, r, tenant, id)
		if readErr != nil {
			return readErr
		}
		state, readErr := turncontrol.StateAtHead(ctx, st, r, current)
		if readErr == nil && (current.TurnOpen || current.NextAwaitTimeoutAt != nil || state.Stage != domain.StateStageCompletedSuccess || len(state.PendingCalls) != 0) {
			t.Fatalf("unexpected final session: %+v, %+v", current, state)
		}
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
}

func checkMixedSteerReplay(t *testing.T, input []llm.InputItem) {
	t.Helper()
	if len(input) != 8 {
		t.Fatalf("expected initial user, three calls, three results and Steer: %#v", input)
	}
	if msg, ok := input[0].(llm.MessageItem); !ok || msg.Role != llm.RoleUser || msg.Text != "first" {
		t.Fatalf("missing initial user input: %#v", input)
	}
	for i, id := range []string{"a", "wait", "b"} {
		call, okCall := input[1+i].(llm.ToolCallItem)
		result, okResult := input[4+i].(llm.ToolResultItem)
		if !okCall || !okResult || call.CallID != id || result.CallID != id || call.Name != result.Name || result.IsError != (id != "wait") {
			t.Fatalf("wrong replay slot %d: %#v", i, input)
		}
		if id != "wait" {
			var failure struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal([]byte(result.Output), &failure); err != nil || failure.Error != "Unsupported tool. Nothing was executed." {
				t.Fatalf("unsupported tool %s replayed as %s: %v", id, result.Output, err)
			}
			continue
		}
		var outcome struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(result.Output), &outcome); err != nil || outcome.Status != "interrupted" || outcome.Reason != "user_input" {
			t.Fatalf("wait result: %s, %v", result.Output, err)
		}
	}
	if msg, ok := input[7].(llm.MessageItem); !ok || msg.Role != llm.RoleUser || msg.Text != "follow-up" {
		t.Fatalf("expected Steer after all tool results: %#v", input)
	}
}

func TestParkedWorkerControlOutcomes(t *testing.T) {
	pool, st, key, call, parked := seedClosedAwait(t, nil)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })
	rec := metrics.New(mp, nil)
	t.Cleanup(func() { _ = rec.Close() })
	r := New(pool, store.New(), nil, turns, nil, nil, 1, WithMetrics(rec))
	run := func(want metrics.TurnOutcome) {
		t.Helper()
		lease, acquired, err := turns.Acquire(t.Context(), key)
		if err != nil || !acquired {
			t.Fatalf("acquire: %t, %v", acquired, err)
		}
		r.slots <- struct{}{}
		r.runTurn(t.Context(), lease, nil)
		if err := pool.WithinTenantRead(t.Context(), key.TenantID, func(c context.Context, rd db.Reader) error {
			state, err := st.GetStateAt(c, rd, store.GetStateAtParams{TenantID: key.TenantID, SessionID: key.SessionID})
			if err != nil {
				return err
			}
			if want == metrics.TurnOutcomeCancelled {
				if !state.FailureCancelled || len(state.PendingCalls) != 0 {
					t.Fatalf("cancelled worker left a pending wait: %+v", state)
				}
			} else if state.Stage != domain.StateStageAwaitPending || len(state.PendingCalls) != 1 || !state.PendingCalls[0].Equal(call) {
				t.Fatalf("invalid control changed the parked wait: %+v", state)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		got := collectRunnerMetrics(t, reader)
		assertRunnerCounterAttr(t, got[metrics.MetricWorkerTurnsOutcomes], "outcome", string(want), 1)
		assertRunnerHistogramAttrCount(t, got[metrics.MetricWorkerTurnsDuration], "outcome", string(want), 1)
	}
	// Valid JSON with a missing event payload must fail semantic validation.
	if _, err := turns.AdmitSystemControl(t.Context(), key, store.TurnControl{
		Scope: store.ScopeSystem, MessageID: "sys:event:incomplete", Payload: `{"system":{"kind":"event_ready"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	run(metrics.TurnOutcomeFailed)

	target := store.TurnTarget{RevertClock: parked.RevertClock, TurnClock: parked.TurnClock}
	auth := store.TurnCancelAuth{OriginTurnClock: parked.TurnClock, CurrentTurnClock: parked.TurnClock}
	if err := turns.CancelTurn(t.Context(), key, target, auth, "stop-parked", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	run(metrics.TurnOutcomeCancelled)
}

func seedClosedAwait(t *testing.T, siblings []domain.PendingToolCall) (*db.Pool, *store.Store, store.TurnKey, domain.PendingToolCall, domain.Session) {
	t.Helper()
	awaitTimeout := time.Now().UTC().Add(time.Minute)
	awaitCall := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(),
		CallID:     "call_await_1",
		Name:       domain.AwaitEventToolName,
		Arguments:  []byte(`{"message":"waiting","timeout":60}`),
		Kind:       domain.PendingCallKindAwaitEvent,
		TimeoutAt:  &awaitTimeout,
	}
	pool, st, key, closedSession := seedParkedCalls(t, append([]domain.PendingToolCall{awaitCall}, siblings...))
	return pool, st, key, awaitCall, closedSession
}

func seedParkedCalls(t *testing.T, calls []domain.PendingToolCall) (*db.Pool, *store.Store, store.TurnKey, domain.Session) {
	t.Helper()
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	st := store.New().WithLease("lease-await")
	ctx := t.Context()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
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
				{Payload: domain.PendingToolsSnapshotPayload{Calls: calls}},
			},
		}); err != nil {
			return err
		}
		closedSession, err = st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return pool, st, key, closedSession
}

func TestOpenAwaitControlConservation(t *testing.T) {
	for _, tc := range []struct {
		name               string
		admitted, consumed bool
		settled            int
	}{
		{"due", true, true, 1},
		{"obsolete", true, true, 0},
		{"early", false, false, 0},
		{"events_unavailable", false, false, 0},
		{"changed_sibling", true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			sibling := domain.PendingToolCall{
				InstanceID: domain.NewToolInstanceID(), CallID: "other", Name: domain.AwaitEventToolName,
				Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: new(time.Now().UTC().Add(time.Hour)),
				Arguments: []byte(`{"message":"other","timeout":3600,"events":["terminal:job:exited"]}`),
			}
			pool, st, key, timer, parked := seedClosedAwait(t, []domain.PendingToolCall{sibling})
			queue := store.NewTurnStore(redistest.Connect(t).NewClient(t))
			owner := store.TurnControl{MessageID: "owner", ExpectedTurnClock: parked.TurnClock, Payload: `{}`}
			_, err := queue.AdmitControl(ctx, key, "", owner)
			check(err)
			lease, ok, err := queue.Acquire(ctx, key)
			if err != nil || !ok {
				t.Fatalf("acquire: %t, %v", ok, err)
			}
			st = st.WithLease(lease.Token)
			now := *timer.TimeoutAt
			if tc.name == "early" {
				now = now.Add(-time.Microsecond)
			}
			w := turn{pool: pool, store: st, turns: queue, lease: lease, scope: store.ScopeClient, messageID: owner.MessageID, now: func() time.Time { return now }}
			var observed domain.AgentState
			updated := sibling
			updated.AwaitMeta = []byte(`{"event_ids":["terminal:job:exited"],"message":"updated"}`)
			check(pool.WithinTenantTx(ctx, key.TenantID, nil, func(c context.Context, tx db.Tx) error {
				open, txErr := st.BeginTurn(c, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
				if txErr != nil {
					return txErr
				}
				_, txErr = st.ReplacePendingTool(c, tx, store.ReplacePendingToolParams{
					TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence(), ExpectedCall: sibling, NewCall: updated,
				})
				if txErr != nil {
					return txErr
				}
				// Even the stale decision gets the current head and lease. Only the
				// unselected sibling's metadata distinguishes it from the valid one.
				w.session, txErr = st.LockTurn(c, tx, store.StopTurnParams{TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence()})
				if txErr != nil {
					return txErr
				}
				snapshot := w.session
				if tc.name == "changed_sibling" {
					snapshot = open
				}
				observed, txErr = turncontrol.StateAtHead(c, st, tx, snapshot)
				return txErr
			}))
			check(w.ack(ctx, queuedClient(t, queue, lease, owner.MessageID)))
			timeout := turncontrol.AwaitTimeoutControl{InstanceID: timer.InstanceID}
			switch tc.name {
			case "obsolete":
				timeout.InstanceID = "retired"
			case "events_unavailable":
				timeout.InstanceID, timeout.Dynamic = sibling.InstanceID, true
			}
			head, _, err := turncontrol.EncodeSystemControl(turncontrol.SystemControl{
				Kind: turncontrol.SystemKindAwaitTimeout, AwaitTimeout: &timeout,
			})
			check(err)
			_, err = queue.AdmitSystemControl(ctx, key, head)
			check(err)
			tail := store.TurnControl{MessageID: "next", ExpectedTurnClock: w.session.TurnClock, Payload: `{"text":"next"}`}
			_, err = queue.AdmitControl(ctx, key, owner.MessageID, tail)
			check(err)
			before := w.session
			check(w.refresh(ctx))
			original := w.controls()
			if len(original.Pending) != 2 || original.Pending[0].Scope != store.ScopeSystem || original.Pending[0].MessageID != head.MessageID ||
				original.Pending[0].Payload != head.Payload || original.Pending[1].Scope != store.ScopeClient || original.Pending[1].MessageID != tail.MessageID ||
				original.Pending[1].Payload != tail.Payload || original.Pending[1].ExpectedTurnClock != tail.ExpectedTurnClock {
				t.Fatalf("unexpected deliveries: %+v", original)
			}
			wantQueue := slices.Clone(original.Pending[1:])
			wantQueue[0].Index = 0
			wantQueue[0].Version++
			err = w.consume(ctx, nil, original.Pending[0], observed)
			if tc.name == "changed_sibling" {
				wantQueue = original.Pending
				conflict, handedOff := errors.AsType[handoff](err)
				if ae, ok := errors.AsType[*apperr.Error](conflict.error); !handedOff || !ok || ae.Code != public.CodeClockConflict {
					t.Fatalf("stale batch: %v", err)
				}
			} else {
				check(err)
			}
			view, err := queue.Inspect(ctx, key)
			check(queue.VerifyRunning(ctx, lease))
			if err != nil || view.MessageID != owner.MessageID || !slices.Equal(view.Pending, wantQueue) {
				t.Fatalf("owner or queue changed: %+v, %v", view, err)
			}
			receipt, err := queue.CheckAdmission(ctx, key, head)
			if err != nil || receipt.Admitted != tc.admitted || receipt.Consumed != tc.consumed {
				t.Fatalf("control receipt: %+v, %v", receipt, err)
			}
			check(w.lockedPG(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
				state, err := turncontrol.StateAtHead(c, st, tx, current)
				if err != nil {
					return err
				}
				pending := []domain.PendingToolCall{timer, updated}
				if !current.TurnOpen || current.Fence() != before.Fence() || current.HeadCommitIndex != before.HeadCommitIndex+int64(tc.settled) ||
					!slices.EqualFunc(state.PendingCalls, pending[tc.settled:], domain.PendingToolCall.Equal) {
					t.Fatalf("wrong settlement partition: %+v, %+v", current, state)
				}
				if tc.settled == 0 {
					return nil
				}
				group, err := st.GetCommitExact(c, tx, store.GetCommitExactParams{TenantID: key.TenantID, SessionID: key.SessionID, CommitIndex: current.HeadCommitIndex})
				if err != nil || len(group) != 2 {
					t.Fatalf("incomplete settlement: %+v, %v", group, err)
				}
				tool, ok := group[0].Payload.(domain.CompletedToolPayload)
				var result struct {
					Status string `json:"status"`
				}
				if !ok || tool.Call.InstanceID != timer.InstanceID || tool.Result.IsError || json.Unmarshal(tool.Result.Output, &result) != nil || result.Status != "timed_out" {
					t.Fatalf("wrong settlement: %+v", group)
				}
				return nil
			}))
		})
	}
}

func TestOpenClosedAwaitPending(t *testing.T) {
	checkClosedAwaitInput(t, true, nil, domain.StateStageAwaitPending, domain.StateStageUserMessage)
}

func TestOpenClosedAwaitPendingPreservesAwaitStage(t *testing.T) {
	ordinary := []domain.PendingToolCall{{
		InstanceID: domain.NewToolInstanceID(), CallID: "ordinary", Name: "lookup",
		Arguments: []byte(`{}`), Kind: domain.PendingCallKindTool,
	}}
	for _, tc := range []struct {
		name          string
		steer         bool
		ordinary      []domain.PendingToolCall
		before, after domain.StateStage
	}{
		{"progress", false, nil, domain.StateStageAwaitPending, domain.StateStageAwaitPending},
		{"mixed", true, ordinary, domain.StateStageToolPending, domain.StateStageToolPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkClosedAwaitInput(t, tc.steer, tc.ordinary, tc.before, tc.after)
		})
	}
}

func checkClosedAwaitInput(t *testing.T, steer bool, ordinary []domain.PendingToolCall, before, after domain.StateStage) {
	t.Helper()
	ctx := t.Context()
	pool, st, key, awaitCall, closedSession := seedClosedAwait(t, ordinary)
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
			if state.Stage != before || len(state.PendingCalls) != 1+len(ordinary) || state.PendingCalls[0].InstanceID != awaitCall.InstanceID {
				t.Fatalf("lost parked input before opening: %+v", state)
			}
			var commits []store.CommitInput
			if first.IsInput() {
				commits, err = worker.inputCommits(txCtx, tx, locked.Session, worker.messageID, first)
				if err != nil {
					return err
				}
			}
			if err = worker.finalizeOpenLocked(txCtx, tx, locked, commits, baseline, state.AtSafePoint()); err != nil {
				return err
			}
			if first.Text == "" && first.Command == nil {
				return worker.stopLockedTurn(txCtx, tx)
			}
			return nil
		})
	}
	if err := open(turncontrol.Input{}); err != nil {
		t.Fatalf("open without new input: %v", err)
	}
	if worker.knownState == nil || worker.knownState.Stage != before ||
		len(worker.knownState.PendingCalls) != 1+len(ordinary) || worker.knownState.PendingCalls[0].InstanceID != awaitCall.InstanceID {
		t.Fatalf("open without new input lost wait %s: %+v", awaitCall.InstanceID, worker.knownState)
	}
	baseline.TurnClock = worker.session.TurnClock
	worker.knownState = nil
	first := turncontrol.Input{Text: "follow-up while awaiting"}
	if !steer {
		first = turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandProgress, Text: "still working"}}
	}
	if err := open(first); err != nil {
		t.Fatalf("open with new input: %v", err)
	}
	settled := worker.settledWaits
	pending, consumed := ordinary, []domain.PendingToolCall{awaitCall}
	if !steer {
		pending, consumed = consumed, nil
	}
	if !slices.EqualFunc(settled, consumed, domain.PendingToolCall.Equal) || worker.knownState == nil ||
		worker.knownState.Stage != after || !slices.EqualFunc(worker.knownState.PendingCalls, pending, domain.PendingToolCall.Equal) {
		t.Fatalf("unexpected partition: settled=%+v, state=%+v", settled, worker.knownState)
	}
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(c context.Context, r db.Reader) error {
		current, err := st.GetSession(c, r, key.TenantID, key.SessionID)
		if err != nil {
			return err
		}
		state, err := turncontrol.StateAtHead(c, st, r, current)
		if err != nil {
			return err
		}
		if !current.TurnOpen || state.Stage != after || !slices.EqualFunc(state.PendingCalls, pending, domain.PendingToolCall.Equal) {
			t.Fatalf("durable partition: %+v, %+v", current, state)
		}
		if !steer {
			return nil
		}
		snap, err := st.GetTurnSnapshot(c, r, store.TurnSnapshotParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if snap.Session.HeadCommitIndex != closedSession.HeadCommitIndex+1 || snap.State.Stage != after ||
			!slices.EqualFunc(snap.State.PendingCalls, pending, domain.PendingToolCall.Equal) {
			t.Fatalf("open with new input: head=%d, state=%+v", snap.Session.HeadCommitIndex, snap.State)
		}
		if current.HeadCommitIndex != closedSession.HeadCommitIndex+1 || current.NextAwaitTimeoutAt != nil {
			t.Fatalf("unexpected session after Steer: %+v", current)
		}
		group, err := st.GetCommitExact(c, r, store.GetCommitExactParams{TenantID: key.TenantID, SessionID: key.SessionID, CommitIndex: current.HeadCommitIndex})
		if err != nil {
			return err
		}
		if len(group) != 3 || group[0].CommitType != domain.CommitTypeWorkCompletedTool || group[1].CommitType != domain.CommitTypeSnapshotPendingTools ||
			group[2].CommitType != domain.CommitTypeIndexEventSteerUserMessage || group[2].SourceEventID != "m2" {
			t.Fatalf("expected wait settlement, snapshot and Steer in one group: %+v", group)
		}
		tool, toolOK := group[0].Payload.(domain.CompletedToolPayload)
		left, pendingOK := group[1].Payload.(domain.PendingToolsSnapshotPayload)
		message, messageOK := group[2].Payload.(domain.UserMessagePayload)
		if !toolOK || tool.Call.InstanceID != awaitCall.InstanceID || tool.SettlementKind != domain.SettlementInterrupted ||
			!pendingOK || !slices.EqualFunc(left.Calls, pending, domain.PendingToolCall.Equal) || !messageOK || len(message.Parts) != 1 || message.Parts[0].Text != first.Text {
			t.Fatalf("unexpected wait interruption group: %+v", group)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A command cannot apply while a wait is pending. Its rejection must leave the
// wait and its deadline in place, whatever the caller asked to happen next.
func TestParkedWaitPreservesIntent(t *testing.T) {
	dbtest.RequirePostgres(t)
	for _, kind := range []string{turncontrol.CommandConfig, turncontrol.CommandCompact} {
		for name, resume := range map[string]*bool{"omitted": nil, "true": new(true), "false": new(false)} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				pool, st, key, call, parked := seedClosedAwait(t, nil)
				turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
				cmd := turncontrol.Command{Kind: kind, Resume: resume}
				if kind == turncontrol.CommandConfig {
					cmd.Model = "next"
				}
				payload, err := json.Marshal(turncontrol.Input{Command: &cmd})
				if err != nil {
					t.Fatal(err)
				}
				control := store.TurnControl{MessageID: "control", ExpectedTurnClock: parked.TurnClock, Payload: string(payload)}
				if queued, admitErr := turns.AdmitControl(ctx, key, "", control); admitErr != nil || !queued {
					t.Fatalf("admit: %t, %v", queued, admitErr)
				}
				lease, ok, err := turns.Acquire(ctx, key)
				if err != nil || !ok {
					t.Fatalf("acquire: %t, %v", ok, err)
				}
				r := New(pool, store.New(), nil, turns, nil, nil, 1)
				r.slots <- struct{}{}
				r.runTurn(ctx, lease, nil)

				page, err := turns.Read(ctx, key, control.MessageID, "")
				if err != nil || page.Result == nil || page.Result.Code == "" {
					t.Fatalf("rejection receipt: %+v, %v", page.Result, err)
				}
				if err = pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
					after, readErr := st.GetSession(ctx, r, key.TenantID, key.SessionID)
					if readErr != nil {
						return readErr
					}
					state, readErr := turncontrol.StateAtHead(ctx, st, r, after)
					if readErr != nil {
						return readErr
					}
					if after.TurnOpen || state.Stage != domain.StateStageAwaitPending || len(state.PendingCalls) != 1 || !state.PendingCalls[0].Equal(call) {
						t.Errorf("the wait changed: %+v, %+v", after, state)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
