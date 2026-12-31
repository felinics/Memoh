package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func parkSystemExecution(t *testing.T) (*turn, domain.Session, domain.PendingToolCall) {
	t.Helper()
	ctx := t.Context()
	pool, st, key, timer, parked := seedClosedAwait(t, nil)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	timeout, err := turncontrol.NewAwaitTimeoutControl(timer.InstanceID)
	if err != nil {
		t.Fatal(err)
	}
	admitHandoffControl(ctx, t, turns, key, timeout)
	first := acquireHandoffTurn(t, pool, st, turns, key)
	first.now = func() time.Time { return *timer.TimeoutAt }
	if ready, startErr := first.startExecution(ctx, first.controls()); startErr != nil || !ready || first.scope != store.ScopeSystem {
		t.Fatalf("system wake: ready=%t err=%v", ready, startErr)
	}
	form := &op.CreateAskCommand{
		ExpectedRevertClock: first.session.RevertClock,
		Form:                op.AskForm{Questions: []op.AskQuestion{{ID: "region", Question: "Which region?"}}},
	}
	if err = first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		return first.store.CreateAskLocked(c, tx, current, uuid.NewV7().String(), form)
	}); err != nil {
		t.Fatal(err)
	}
	start := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"date","name":"Check time","yield_time_ms":30000}`)
	wait, err := reserveExecutionChecked(start, time.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		t.Fatal(err)
	}
	wait.WorkspaceID, wait.Kind = testWorkspace, domain.PendingCallKindAwaitExecution
	calls := []domain.PendingToolCall{wait}
	if err = first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, appendErr := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: calls}}},
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	if ok, parkErr := turns.Park(ctx, first.lease, store.TurnControl{MessageID: first.messageID, Scope: first.scope}, calls); parkErr != nil || !ok {
		t.Fatalf("park: %t, %v", ok, parkErr)
	}
	return first, parked, wait
}

func consumeSystemFollowUp(t *testing.T, first *turn, parked domain.Session, entry store.TurnControl) *turn {
	t.Helper()
	ctx, key := t.Context(), first.lease.TurnKey
	if ok, admitErr := first.turns.AdmitControl(ctx, key, first.messageID, entry); admitErr != nil || !ok {
		t.Fatalf("admit follow-up: %t, %v", ok, admitErr)
	}
	next := acquireHandoffTurn(t, first.pool, first.store, first.turns, key)
	if ready, startErr := next.startExecution(ctx, next.controls()); startErr != nil || !ready {
		t.Fatalf("take over wait: ready=%t err=%v", ready, startErr)
	}
	view := next.controls()
	if view.Scope != store.ScopeSystem || view.MessageID != first.messageID || len(view.Pending) != 1 ||
		next.session.SystemOriginTurnClock == nil || *next.session.SystemOriginTurnClock != parked.TurnClock ||
		next.session.TurnClock != first.session.TurnClock+1 || next.knownState == nil || !turncontrol.HasExecutionWait(*next.knownState) {
		t.Fatal("lost the system owner, pending execution or takeover clock")
	}
	if err := next.consume(ctx, nil, view.Pending[0], *next.knownState); err != nil {
		t.Fatal(err)
	}
	return next
}

func TestManagedProgressDuringSystemExecutionWait(t *testing.T) {
	ctx := t.Context()
	first, parked, wait := parkSystemExecution(t)
	key := first.lease.TurnKey
	const note = "waiting for a reply"
	payload, err := json.Marshal(turncontrol.Input{
		Command:     &turncontrol.Command{Kind: turncontrol.CommandProgress, Text: note},
		Predecessor: first.messageID, ManagedRevertClock: &first.session.RevertClock,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewV7().String()
	entry := store.TurnControl{MessageID: id, ExpectedTurnClock: first.session.TurnClock, Payload: string(payload)}
	next := consumeSystemFollowUp(t, first, parked, entry)
	page, err := next.turns.Read(ctx, key, id, "")
	if err != nil || page.StreamID != id || page.Result == nil || *page.Result != (store.TurnResult{}) || len(page.Frames) != 0 {
		t.Fatalf("expected a progress receipt after takeover: %+v, %v", page.Result, err)
	}
	if err := next.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		record, found, readErr := next.store.FindInput(c, tx, key.TenantID, key.SessionID, domain.ProgressSourceID(id))
		if readErr != nil || !found || record.Payload != (domain.ProgressNotePayload{Message: note}) || current.TurnClock != next.session.TurnClock {
			t.Fatalf("missing progress after takeover: %v", readErr)
		}
		state, readErr := turncontrol.StateAtHeadLocked(c, next.store, tx, current)
		if readErr != nil || len(state.PendingCalls) != 1 || !state.PendingCalls[0].Equal(wait) {
			t.Fatalf("progress changed the pending execution: %+v, %v", state, readErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSystemExecutionWaitFollowUp(t *testing.T) {
	ctx := t.Context()
	first, parked, _ := parkSystemExecution(t)
	key, turns := first.lease.TurnKey, first.turns
	answer := &op.AnswerCommand{
		AskID: 1, ExpectedRevertClock: first.session.RevertClock, ExpectedTurnClock: first.session.TurnClock,
		Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"region": {UserNote: new("North")}}},
	}
	entry := askLimitControl(t, first.session, turncontrol.Input{Predecessor: first.messageID, Answer: answer})
	next := consumeSystemFollowUp(t, first, parked, entry)
	if err := next.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		done, checkErr := next.store.CheckAskSource(c, tx, current, entry.MessageID, answer)
		if checkErr != nil || !done || current.TurnClock != next.session.TurnClock {
			t.Fatalf("answer not committed under the takeover fence: %v", checkErr)
		}
		state, readErr := turncontrol.StateAtHeadLocked(c, next.store, tx, current)
		if readErr != nil || len(state.PendingCalls) != 0 || !state.CanRequestLLM() {
			t.Fatalf("answer did not settle the wait: %+v, %v", state, readErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	page, err := turns.Read(ctx, key, entry.MessageID, "")
	if err != nil || page.StreamID != entry.MessageID || page.Result == nil || *page.Result != (store.TurnResult{}) || len(page.Frames) != 0 {
		t.Fatalf("expected only the answer receipt: %+v, %v", page, err)
	}
}

func TestExecutionAskAcrossPark(t *testing.T) {
	t.Run("before_release", func(t *testing.T) { checkExecutionAsk(t, true, false) })
	t.Run("after_release", func(t *testing.T) { checkExecutionAsk(t, false, false) })
	t.Run("after_release_with_managed_progress", func(t *testing.T) { checkExecutionAsk(t, false, true) })
}

// Keep the process running throughout. No deadline or completion signal is
// delivered, so only the original worker or the creation wake can make progress.
func checkExecutionAsk(t *testing.T, beforeRelease, withProgress bool) {
	t.Helper()
	s := newWorkspaceSession(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	call := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"memoh ask create","name":"Ask user question","yield_time_ms":30000}`)
	id := uuid.NewV7().String()
	var sent public.ExecutionRequest
	var inspections int
	var admit func()
	connector := executionConnector{
		start: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			intent, verify, err := s.resolver.ResolveStart(c, req)
			if err != nil || verify == nil || verify(c) != nil || intent.Script != "memoh ask create" || sent.DispatchID != "" {
				t.Fatalf("unauthorized or repeated start: %v", err)
			}
			sent = req
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		inspect: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			inspections++
			want := sent
			want.WorkerFence = req.WorkerFence
			actor, verify, err := s.resolver.ResolveInspect(c, req)
			if err != nil || verify == nil || verify(c) != nil || actor != s.actor || req != want {
				t.Fatalf("inspection lost the original dispatch: %v", err)
			}
			if inspections == 1 && beforeRelease {
				// Admit after the first Inspect begins so the creation wake loses
				// the lease race before Park releases the active turn.
				admit()
				if _, acquired, acqErr := s.turns.Acquire(c, s.key); acqErr != nil || acquired {
					t.Fatalf("creation wake acquired the active lease: %v", acqErr)
				}
			}
			if inspections == 2 {
				receipt, err := s.turns.Read(c, s.key, id, "")
				if err != nil || receipt.StreamID != id || receipt.Result == nil || *receipt.Result != (store.TurnResult{}) || len(receipt.Frames) != 0 {
					t.Fatalf("creation not independently settled before reinspection: %+v, %v", receipt, err)
				}
			}
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
	}
	first, machine := s.open(t, connector)
	if state, err := first.nextState(ctx, machine); err != nil || !state.CanRequestLLM() {
		t.Fatalf("opening input: %+v, %v", state, err)
	}
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	create := &op.CreateAskCommand{
		ExpectedRevertClock: first.session.RevertClock,
		Form:                op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Which region?"}}},
	}
	payload, encodeErr := json.Marshal(turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandCreateAsk, CreateAsk: create}})
	if encodeErr != nil {
		t.Fatal(encodeErr)
	}
	admit = func() {
		t.Helper()
		ok, err := s.turns.AdmitControl(ctx, s.key, first.messageID, store.TurnControl{
			MessageID: id, ExpectedTurnClock: first.session.TurnClock, SessionScoped: true, Payload: string(payload),
		})
		if err != nil || !ok {
			t.Fatalf("admit creation: %t, %v", ok, err)
		}
	}
	var wait domain.PendingToolCall
	s.scheduleExecutionWaits = func(_ context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID, got domain.PendingToolCall) error {
		if tx == nil || tenantID != s.key.TenantID || sessionID != s.key.SessionID || got.InstanceID != call.InstanceID || got.TimeoutAt == nil ||
			!domain.JSONValuesEqualLossless(got.AwaitMeta, store.ExecutionWaitAnchor(first.messageID)) {
			t.Fatalf("wrong execution wait: %+v", got)
		}
		if wait.TimeoutAt == nil {
			wait = got
		} else if !got.Equal(wait) {
			t.Fatal("creation changed the execution wait or its absolute deadline")
		}
		return nil
	}
	park := func(worker *turn) {
		t.Helper()
		before := worker.requestIndex
		if err := worker.runOpenTurn(ctx, ctx); err != nil || !worker.parked || worker.requestIndex != before {
			t.Fatalf("expected parking without inference or settlement: parked=%t request index=%d, want %d err=%v",
				worker.parked, worker.requestIndex, before, err)
		}
	}
	park(first)
	var progress store.TurnControl
	const note = "still running"
	if !beforeRelease {
		if withProgress {
			progress = queueManaged(t, s, first.messageID, first.session.TurnClock, turncontrol.Input{
				Command:            &turncontrol.Command{Kind: turncontrol.CommandProgress, Text: note},
				Predecessor:        first.messageID,
				ManagedRevertClock: &first.session.RevertClock,
			})
		}
		admit()
		next, _ := s.open(t, connector)
		// An execution wait needs a new owner, not a recovery Resume.
		if !next.baseline.TurnOpen || !next.session.TurnOpen || next.session.TurnClock <= first.session.TurnClock ||
			next.recovering || next.knownState == nil || !turncontrol.HasExecutionWait(*next.knownState) ||
			next.messageID != first.messageID || next.lease.Token == first.lease.Token {
			t.Fatal("creation did not recover the original open turn under a fresh lease")
		}
		if withProgress {
			if leaseErr := s.turns.VerifyRunning(ctx, first.lease); !errors.Is(leaseErr, store.ErrTurnLeaseLost) {
				t.Fatalf("old lease survived takeover: %v", leaseErr)
			}
			if turncontrol.HasRunnableInput(next.controls().Pending, first.session) {
				t.Fatal("progress or form creation suppressed recovery")
			}
		}
		park(next)
		if withProgress {
			page, readErr := s.turns.Read(ctx, s.key, progress.MessageID, "")
			if readErr != nil || page.StreamID != progress.MessageID || page.Result == nil || *page.Result != (store.TurnResult{}) || len(page.Frames) != 0 {
				t.Fatalf("progress did not settle independently: %+v, %v", page.Result, readErr)
			}
		}
	}
	view, err := s.turns.Inspect(ctx, s.key)
	if err != nil || inspections != 2 || view.Running || view.MessageID != first.messageID || view.Cancel != nil || len(view.Pending) != 0 {
		t.Fatalf("original input did not remain parked: %+v, inspections=%d, %v", view, inspections, err)
	}
	if err = s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		snap, snapshotErr := s.st.GetTurnSnapshot(c, r, store.TurnSnapshotParams{TenantID: s.key.TenantID, SessionID: s.key.SessionID})
		if snapshotErr != nil {
			return snapshotErr
		}
		if !snap.Session.TurnOpen || snap.State.Stage != domain.StateStageAwaitPending || len(snap.State.PendingCalls) != 1 || !snap.State.PendingCalls[0].Equal(wait) {
			t.Fatalf("creation interrupted the process: %+v", snap.State)
		}
		if saved, sourceErr := s.st.CheckAskSource(c, r, snap.Session, id, create); sourceErr != nil || !saved {
			t.Fatalf("missing original creation: %v", sourceErr)
		}
		if withProgress {
			record, found, readErr := s.st.FindInput(c, r, s.key.TenantID, s.key.SessionID, domain.ProgressSourceID(progress.MessageID))
			if readErr != nil || !found || record.Payload != (domain.ProgressNotePayload{Message: note}) {
				t.Fatalf("missing original progress after takeover: %v", readErr)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
