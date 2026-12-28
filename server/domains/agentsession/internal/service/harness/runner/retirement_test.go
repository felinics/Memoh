package runner

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type recordingParkTimeoutScheduler struct {
	enqueued int
}

func (s *recordingParkTimeoutScheduler) EnqueueScheduledAt(context.Context, domain.AwaitTimeoutRequest, time.Time) (kerneljobs.InsertResult, error) {
	s.enqueued++
	return kerneljobs.InsertResult{}, nil
}

func (s *recordingParkTimeoutScheduler) EnqueueTx(context.Context, db.WriteTx, domain.AwaitTimeoutRequest) (kerneljobs.InsertResult, error) {
	s.enqueued++
	return kerneljobs.InsertResult{}, nil
}

func (s *recordingParkTimeoutScheduler) EnqueueScheduledAtTx(context.Context, db.WriteTx, domain.AwaitTimeoutRequest, time.Time) (kerneljobs.InsertResult, error) {
	s.enqueued++
	return kerneljobs.InsertResult{}, nil
}

func acquireHandoffTurn(t *testing.T, pool db.TenantTransactor, st *store.Store, turns *store.TurnStore, key store.TurnKey) *turn {
	t.Helper()
	lease, ok, err := turns.Acquire(t.Context(), key)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%t err=%v", ok, err)
	}
	w := &turn{pool: pool, store: st.WithLease(lease.Token), turns: turns, lease: lease}
	if err := w.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return w
}

func admitHandoffControl(ctx context.Context, t *testing.T, turns *store.TurnStore, key store.TurnKey, ctrl turncontrol.SystemControl) store.TurnControl {
	t.Helper()
	head, _, err := turncontrol.EncodeSystemControl(ctrl)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitSystemControl(ctx, key, head); err != nil {
		t.Fatal(err)
	}
	return head
}

func TestRetiredSystemDeliveryFencesLateCommit(t *testing.T) {
	for _, mode := range []string{"defer", "missing receipt", "discard", "silent"} {
		t.Run(mode, func(t *testing.T) { checkRetiredSystemDelivery(t, mode) })
	}
}

func checkRetiredSystemDelivery(t *testing.T, mode string) {
	t.Helper()
	ctx := t.Context()
	call := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "wait", Name: domain.AwaitEventToolName,
		Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: new(time.Now().UTC().Add(time.Hour)),
		Arguments: []byte(`{"events":["terminal:job:exited"],"message":"waiting","timeout":3600}`),
	}
	pool, st, key, parked := seedParkedCalls(t, []domain.PendingToolCall{call})
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	ctrl, err := turncontrol.NewEventReadyControl(call.InstanceID, "terminal:job:exited", "")
	if err != nil {
		t.Fatal(err)
	}
	head := admitHandoffControl(ctx, t, turns, key, ctrl)
	old := acquireHandoffTurn(t, pool, st, turns, key)
	baseline, session, state, err := old.loadSystemControlBaseline(ctx)
	if err != nil || len(state.PendingCalls) != 1 || !state.PendingCalls[0].Equal(call) {
		t.Fatalf("pending wait: %+v err=%v", state, err)
	}
	old.session = session
	// The outgoing worker has observed a hit for the last wait, but has
	// not entered its primary transaction yet.
	now := time.Now().UTC()
	event := domain.DynamicEvent{EventID: ctrl.EventReady.EventID, OccurredAt: &now, Payload: []byte(`{}`)}
	decisions := resolveWaitResults([]pendingWait{{call: call, meta: domain.AwaitMeta{EventIDs: []string{event.EventID}}, event: &event}}, 0, now)
	if err = turns.VerifyRunning(ctx, old.lease); err != nil {
		t.Fatal(err)
	}
	expireTurnLease(ctx, t, client, key)
	if mode == "missing receipt" || mode == "discard" {
		damageSystemReceipt(t, client, old, head.MessageID, mode == "discard")
	}
	next := acquireHandoffTurn(t, pool, st, turns, key)
	retireHandoffDelivery(t, next, mode)
	if mode == "discard" {
		// Crash immediately after Consume, before FinishIdle can run.
		expireTurnLease(ctx, t, client, key)
	}
	removeIdleRecovery(t, turns, key, parked)
	if err = old.commitSystemControlTx(ctx, baseline, state.PendingCalls, decisions); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("retired delivery still authorized a commit: %v", err)
	}
	checkParkedCall(t, old, parked, call)
}

func damageSystemReceipt(t *testing.T, client *redis.Client, w *turn, id string, replace bool) {
	t.Helper()
	ctx := t.Context()
	base, err := w.turns.StateKey(w.lease.TurnKey)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt := base + ":system-receipt:" + id
	if replace {
		err = raw.Do(ctx, raw.B().Hset().Key(receipt).FieldValue().FieldValue("delivery", uuid.NewV4().String()).Build()).Error()
	} else if n, delErr := raw.Do(ctx, raw.B().Del().Key(receipt).Build()).AsInt64(); delErr != nil || n != 1 {
		t.Fatalf("remove system receipt: %d err=%v", n, delErr)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func checkParkedCall(t *testing.T, old *turn, parked domain.Session, call domain.PendingToolCall) {
	t.Helper()
	_, after, pending, err := old.loadSystemControlBaseline(t.Context())
	if err != nil || after.TurnOpen || after.Fence() != parked.Fence() || after.HeadCommitIndex != parked.HeadCommitIndex ||
		len(pending.PendingCalls) != 1 || !pending.PendingCalls[0].Equal(call) {
		t.Fatalf("retirement changed the parked wait: %+v %+v err=%v", after, pending, err)
	}
}

func retireHandoffDelivery(t *testing.T, w *turn, mode string) {
	t.Helper()
	ctx := t.Context()
	view := w.controls()
	if len(view.Pending) != 1 || view.Pending[0].Corrupted != (mode == "discard") {
		t.Fatalf("unexpected delivery: %+v", view)
	}
	head := view.Pending[0]
	switch mode {
	case "discard":
		if _, err := w.discardDamagedEntries(ctx, view); err != nil {
			t.Fatal(err)
		}
	case "silent":
		baseline, _, _, err := w.loadSystemControlBaseline(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = w.retireSystemHead(ctx, baseline, head, false, false); err != nil {
			t.Fatal(err)
		}
	default:
		// No events pool: the successor cannot confirm the original hit.
		if started, err := w.startExecution(ctx, view); err != nil || started {
			t.Fatalf("defer: started=%t err=%v", started, err)
		}
		prior, err := w.turns.CheckAdmission(ctx, w.lease.TurnKey, head)
		if err != nil || prior.Admitted {
			t.Fatalf("delivery cannot be retried: %+v err=%v", prior, err)
		}
	}
}

func removeIdleRecovery(t *testing.T, turns *store.TurnStore, key store.TurnKey, parked domain.Session) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().Add(time.Hour)
	result, err := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: now})
	claim := result.Claim
	if err != nil || claim == nil || claim.Current != "" || len(claim.Pending) != 0 || claim.Cancel != nil {
		t.Fatalf("expected an idle recovery claim: %v", err)
	}
	applied, err := turns.ApplyRecoveryClaim(ctx, *claim, store.RecoveryDecision{
		Action: store.RecoveryActionRemove, Now: now, SettledRevertClock: parked.RevertClock, SettledTurnClock: parked.TurnClock,
	})
	if err != nil || !applied.Removed {
		t.Fatalf("retire recovery claim: %+v err=%v", applied, err)
	}
}

func TestSystemCommitBeforeRetirementSurvivesLostAck(t *testing.T) {
	ctx := t.Context()
	pool, st, key, call, parked := seedClosedAwait(t, nil)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	ctrl, err := turncontrol.NewAwaitTimeoutControl(call.InstanceID)
	if err != nil {
		t.Fatal(err)
	}
	admitHandoffControl(ctx, t, turns, key, ctrl)
	old := acquireHandoffTurn(t, pool, st, turns, key)
	old.now = func() time.Time { return *call.TimeoutAt }
	baseline, session, state, err := old.loadSystemControlBaseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old.session = session
	decisions, err := old.resolveSystemAwaits(ctx, state, ctrl)
	if err != nil || len(decisions) != 1 {
		t.Fatalf("expected one due timer: %v", err)
	}
	if err = turns.VerifyRunning(ctx, old.lease); err != nil {
		t.Fatal(err)
	}
	expireTurnLease(ctx, t, client, key)
	next := acquireHandoffTurn(t, pool, st, turns, key)
	entry := next.controls().Pending[0]
	// The old owner wins the row lock after the successor has read the
	// parked baseline. The successor must not retire this delivery.
	if err = old.commitSystemControlTx(ctx, baseline, state.PendingCalls, decisions); err != nil {
		t.Fatal(err)
	}
	checkFailedRetirement(t, next, baseline, entry)
	checkSystemAckAndFinish(t, next, parked)
	expireTurnLease(ctx, t, client, key)
	last := acquireHandoffTurn(t, pool, st, turns, key)
	if err = last.execute(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	if last.session.TurnOpen || last.session.TurnClock != next.session.TurnClock || last.session.HeadCommitIndex != parked.HeadCommitIndex+2 {
		t.Fatalf("lost Finish resurrected or settled the turn twice: %+v", last.session)
	}
}

func checkFailedRetirement(t *testing.T, next *turn, baseline store.SessionBaseline, entry store.TurnControl) {
	t.Helper()
	ctx := t.Context()
	if err := next.retireSystemHead(ctx, baseline, entry, true, true); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("stale retirement: %v", err)
	}
	if err := next.refresh(ctx); err != nil || len(next.controls().Pending) != 1 || next.controls().Pending[0] != entry {
		t.Fatalf("lost the original delivery: %+v err=%v", next.controls(), err)
	}
}

func checkSystemAckAndFinish(t *testing.T, next *turn, parked domain.Session) {
	t.Helper()
	ctx := t.Context()
	if ready, err := next.startExecution(ctx, next.controls()); err != nil || !ready {
		t.Fatalf("recover pre-ack commit: ready=%t err=%v", ready, err)
	}
	view := next.controls()
	if view.MessageID == "" || view.Scope != store.ScopeSystem || len(view.Pending) != 0 || !next.session.TurnOpen ||
		next.session.SystemOriginTurnClock == nil || *next.session.SystemOriginTurnClock != parked.TurnClock ||
		next.session.HeadCommitIndex != parked.HeadCommitIndex+1 {
		t.Fatalf("unexpected system takeover: %+v %+v", view, next.session)
	}
	if err := next.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, err := next.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(), CloseTurn: true,
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestParkedOwnerCancelSurvivesLostFinish(t *testing.T) {
	ctx := t.Context()
	pool, st, key, call, parked := seedClosedAwait(t, nil)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	const id = "m1"
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: id, Payload: `{"text":"first"}`}); err != nil {
		t.Fatal(err)
	}
	owner := acquireHandoffTurn(t, pool, st, turns, key)
	target := store.TurnTarget{RevertClock: parked.RevertClock, TurnClock: parked.TurnClock}
	if _, err := turns.AckAndInspect(ctx, owner.lease, queuedClient(t, turns, owner.lease, id), 0, target); err != nil {
		t.Fatal(err)
	}
	expireTurnLease(ctx, t, client, key)
	next := acquireHandoffTurn(t, pool, st, turns, key)
	// The initial snapshot misses the accepted stop. The primary already
	// looks parked, but no cancellation has been committed.
	if err := turns.Cancel(ctx, key, id, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	if ready, err := next.startExecution(ctx, next.controls()); err != nil || !ready || next.session.TurnOpen {
		t.Fatalf("settle parked stop: ready=%t err=%v", ready, err)
	}
	cancel := next.controls().Cancel
	if cancel == nil || next.session.HeadCommitIndex != parked.HeadCommitIndex+1 {
		t.Fatalf("lost stop: session=%+v cancel=%+v", next.session, cancel)
	}
	expireTurnLease(ctx, t, client, key)
	last := acquireHandoffTurn(t, pool, st, turns, key)
	if err := last.execute(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	checkParkedStop(t, next, call, cancel.StopID)
}

func TestTimerTakeoverParksAfterPriorExecutedTool(t *testing.T) {
	ctx := t.Context()
	ordinary := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "ordinary", Name: "lookup",
		Kind: domain.PendingCallKindTool, Arguments: []byte(`{}`),
	}
	pool, st, key, timer, _ := seedClosedAwait(t, []domain.PendingToolCall{ordinary})
	var open domain.Session
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(c context.Context, tx db.Tx) error {
		var err error
		open, err = st.BeginTurn(c, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		_, err = st.SettlePendingTools(c, tx, store.SettlePendingToolsParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence(),
			Settlements: []store.PendingToolSettlement{{
				ExpectedCall: ordinary, SettlementKind: domain.SettlementExecuted, Result: domain.ToolResult{Output: []byte(`"done"`)},
			}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "m1", Payload: `{"text":"first"}`}); err != nil {
		t.Fatal(err)
	}
	owner := acquireHandoffTurn(t, pool, st, turns, key)
	target := store.TurnTarget{RevertClock: open.RevertClock, TurnClock: open.TurnClock}
	if _, err := turns.AckAndInspect(ctx, owner.lease, queuedClient(t, turns, owner.lease, "m1"), 0, target); err != nil {
		t.Fatal(err)
	}
	expireTurnLease(ctx, t, client, key)
	next := acquireHandoffTurn(t, pool, st, turns, key)
	sched := &recordingParkTimeoutScheduler{}
	next.timeouts = sched
	if err := next.execute(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	if page, err := turns.Read(ctx, key, "m1", ""); err != nil || page.Result == nil ||
		page.Result.Code != "" || page.Result.Clock != open.TurnClock {
		t.Fatalf("timer takeover did not park cleanly: result=%+v err=%v", page.Result, err)
	}
	checkTimerParked(t, next, timer, sched.enqueued)
}

func checkTimerParked(t *testing.T, w *turn, timer domain.PendingToolCall, enqueued int) {
	t.Helper()
	if enqueued != 1 {
		t.Fatalf("enqueued timeouts = %d, want 1", enqueued)
	}
	key := w.lease.TurnKey
	if err := w.pool.WithinTenantRead(t.Context(), key.TenantID, func(ctx context.Context, r db.Reader) error {
		sess, err := w.store.GetSession(ctx, r, key.TenantID, key.SessionID)
		if err != nil {
			return err
		}
		snap, err := w.store.GetTurnSnapshot(ctx, r, store.TurnSnapshotParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if snap.Session.TurnOpen || sess.NextAwaitTimeoutAt == nil || w.session.NextAwaitTimeoutAt == nil || len(snap.State.PendingCalls) != 1 ||
			!snap.State.PendingCalls[0].Equal(timer) || snap.State.Stage != domain.StateStageAwaitPending {
			t.Fatalf("timer was not parked cleanly: sess=%+v snap=%+v", sess, snap)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func checkParkedStop(t *testing.T, w *turn, call domain.PendingToolCall, stopID string) {
	t.Helper()
	key, st := w.lease.TurnKey, w.store
	if err := w.pool.WithinTenantRead(t.Context(), key.TenantID, func(c context.Context, r db.Reader) error {
		snap, err := st.GetTurnSnapshot(c, r, store.TurnSnapshotParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		if snap.Session.TurnOpen || snap.Session.Fence() != w.session.Fence() || snap.Session.HeadCommitIndex != w.session.HeadCommitIndex ||
			snap.Session.NextAwaitTimeoutAt != nil || !snap.State.FailureCancelled || len(snap.State.PendingCalls) != 0 {
			t.Fatalf("stop replay changed the terminal head: %+v", snap)
		}
		group, err := st.GetCommitExact(c, r, store.GetCommitExactParams{TenantID: key.TenantID, SessionID: key.SessionID, CommitIndex: snap.Session.HeadCommitIndex})
		if err != nil {
			return err
		}
		checkStopGroup(t, group, call.InstanceID, stopID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func checkStopGroup(t *testing.T, group []domain.CommitRecord, instanceID, stopID string) {
	t.Helper()
	if len(group) != 3 {
		t.Fatalf("expected one cancellation group: %+v", group)
	}
	tool, settled := group[0].Payload.(domain.CompletedToolPayload)
	left, snapshot := group[1].Payload.(domain.PendingToolsSnapshotPayload)
	failure, failed := group[2].Payload.(domain.CompletedFailurePayload)
	if !settled || tool.Call.InstanceID != instanceID || tool.SettlementKind != domain.SettlementCancelled ||
		!snapshot || len(left.Calls) != 0 || !failed || failure.CancelID != stopID || failure.StopCommandID != stopID {
		t.Fatalf("wrong stop or wait identity: %+v", group)
	}
}

func TestParkedOwnerRequiresMatchingStopEvidence(t *testing.T) {
	t.Parallel()
	closed := domain.Session{RevertClock: 2, TurnClock: 7}
	active := &store.InternalTurnTarget{RevertClock: 2, OriginTurnClock: 5, TurnClock: 7}
	cancel := &store.TurnCancel{StopID: "stop", TargetScope: store.ScopeClient, TargetMessageID: "owner"}
	view := store.TurnSnapshot{Scope: store.ScopeClient, MessageID: "owner", Cancel: cancel, ActiveTarget: active}
	if !matchesParkedOwner(closed, view) {
		t.Fatal("matching client stop rejected")
	}
	for _, change := range []func(*store.TurnSnapshot){
		func(v *store.TurnSnapshot) { v.MessageID = "" },
		func(v *store.TurnSnapshot) { v.MessageID = "other" },
		func(v *store.TurnSnapshot) { v.Scope = store.ScopeSystem },
		func(v *store.TurnSnapshot) { v.ActiveTarget = nil },
		func(v *store.TurnSnapshot) { v.ActiveTarget.RevertClock-- },
		func(v *store.TurnSnapshot) { v.ActiveTarget.TurnClock-- },
		func(v *store.TurnSnapshot) { v.Cancel.StopID = "" },
		func(v *store.TurnSnapshot) { v.Cancel.CommandID = "control:other" },
	} {
		other := view
		other.ActiveTarget, other.Cancel = new(*active), new(*cancel)
		change(&other)
		if matchesParkedOwner(closed, other) {
			t.Fatalf("accepted mismatched evidence: %+v %+v %+v", other, other.ActiveTarget, other.Cancel)
		}
	}
	view.Scope = store.ScopeSystem
	view.Cancel = &store.TurnCancel{StopID: "system stop", TargetScope: store.ScopeSystem}
	for _, clock := range []int64{4, 5, 6, 7, 8} {
		view.Cancel.Target = &store.TurnTarget{RevertClock: 2, TurnClock: clock}
		if matchesParkedOwner(closed, view) != (clock >= 5 && clock <= 7) {
			t.Fatalf("unexpected system stop at %d", clock)
		}
	}
	view.ActiveTarget.OriginTurnClock = 0
	view.Cancel.Target.TurnClock = 7
	if matchesParkedOwner(closed, view) {
		t.Fatal("inferred missing system origin")
	}
}
