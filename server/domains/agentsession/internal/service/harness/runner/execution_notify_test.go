package runner

import (
	"context"
	"encoding/json/v2"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestBackgroundExecutionNotifyWakesClosedOwner(t *testing.T) {
	s := newWorkspaceSession(t)
	ctx := t.Context()

	var sent public.ExecutionRequest
	phase := workspace.ExecutionPhaseRunning
	var exitCode *int32
	connector := executionConnector{
		start: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			intent, verify, err := s.resolver.ResolveStart(c, req)
			if err != nil || verify == nil || verify(c) != nil || intent.ActorID != s.actor || intent.DisplayName != "Build project" {
				t.Fatalf("resolve start: intent=%+v err=%v", intent, err)
			}
			sent = req
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		read: func(c context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
			_, verify, err := s.resolver.ResolveOutput(c, req)
			if err != nil || verify == nil || verify(c) != nil {
				t.Fatalf("resolve output: %v", err)
			}
			return public.OutputResult{
				Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning},
				Output:    public.ClientOutput{Stdout: public.ClientOutputRange{Offset: 0, NextOffset: 0}},
			}, nil
		},
		inspect: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			actor, verify, err := s.resolver.ResolveInspect(c, req)
			if err != nil || verify == nil || verify(c) != nil || actor != s.actor {
				t.Fatalf("resolve inspect for background exit: actor=%s err=%v", actor, err)
			}
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: phase, ExitCode: exitCode}, nil
		},
	}

	first, machine := s.open(t, connector)
	startCall := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"make build","name":"Build project","yield_time_ms":0}`)
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{startCall}}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.prepareExecution(ctx, machine, startCall); err != nil || sent.ExecutionID.IsZero() {
		t.Fatalf("prepareExecution: err=%v sent=%+v", err, sent)
	}
	// Complete and close the initial turn while the background script is still running.
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		if _, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{
				{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Started build in background."}}}},
				{Payload: domain.CompletedSuccessPayload{}},
			},
		}); err != nil {
			return err
		}
		_, err := first.store.StopTurnLocked(c, tx, current, time.Time{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.turns.Finish(ctx, first.lease, store.TurnControl{MessageID: first.messageID}, store.TurnResult{}); err != nil {
		t.Fatalf("finish initial turn: %v", err)
	}

	// Background execution finishes later.
	phase = workspace.ExecutionPhaseFinished
	exitCode = new(int32(0))

	var owner store.ExecutionOwner
	var found bool
	if err := s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		var readErr error
		owner, found, readErr = s.st.FindExecutionOwner(c, r, s.key.TenantID, testWorkspace, sent.ExecutionID.String())
		return readErr
	}); err != nil || !found || !owner.NotifyOnExit || owner.SessionID != s.key.SessionID || owner.Name != "Build project" {
		t.Fatalf("FindExecutionOwner = (%+v, %t, %v)", owner, found, err)
	}

	var woke int
	deliverer := turncontrol.NewSystemDeliverer(s.turns, func(context.Context, domain.WakeupRequest) error {
		woke++
		return nil
	})
	ctrl := turncontrol.ExecutionUpdatedControl{
		InstanceID:  owner.InstanceID,
		DispatchID:  owner.DispatchID,
		WorkspaceID: owner.WorkspaceID,
		ExecutionID: owner.ExecutionID,
		EventID:     uuid.NewV7().String(),
		Name:        owner.Name,
	}
	if err := deliverer.DeliverExecutionUpdated(ctx, s.key, ctrl); err != nil || woke != 1 {
		t.Fatalf("DeliverExecutionUpdated: err=%v woke=%d", err, woke)
	}

	// Worker acquires lease for the closed owner and opens a system turn with Work.Event.ExecutionUpdated.
	lease, ok, err := s.turns.Acquire(ctx, s.key)
	if err != nil || !ok {
		t.Fatalf("acquire for background notify: ok=%t err=%v", ok, err)
	}
	second := &turn{pool: s.pool, turns: s.turns, lease: lease, store: s.st.WithLease(lease.Token), workspaceOperations: connector}
	if refreshErr := second.refresh(ctx); refreshErr != nil {
		t.Fatal(refreshErr)
	}
	ready, err := second.startExecution(ctx, second.controls())
	if err != nil || !ready || second.scope != store.ScopeSystem || !second.session.TurnOpen {
		t.Fatalf("startExecution on background exit: ready=%t scope=%s open=%t err=%v", ready, second.scope, second.session.TurnOpen, err)
	}

	// Verify workspace binding resolution succeeds inside the woken ScopeSystem turn.
	bindingReq := public.BindingRequest{
		TenantID:    s.key.TenantID,
		SessionID:   s.key.SessionID,
		WorkspaceID: sent.WorkspaceID,
		WorkerFence: lease.WorkerFence(),
	}
	if binding, verify, bindErr := s.resolver.ResolveBinding(ctx, bindingReq); bindErr != nil || binding.ActorID != s.actor || verify == nil || verify(ctx) != nil {
		t.Fatalf("ResolveBinding in system turn: binding=%+v err=%v", binding, bindErr)
	}

	// Verify durable Work.Event.ExecutionUpdated commit and runnable UserMessage stage.
	var state domain.AgentState
	var updated domain.ExecutionUpdatedPayload
	if readErr := s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		snap, readErr := s.st.GetTurnSnapshot(c, r, store.TurnSnapshotParams{TenantID: s.key.TenantID, SessionID: s.key.SessionID})
		if readErr != nil {
			return readErr
		}
		state = snap.State
		rec, exists, findErr := s.st.FindInput(c, r, s.key.TenantID, s.key.SessionID, domain.ExecutionExitSourceID(owner.ExecutionID))
		if findErr != nil || !exists {
			t.Fatalf("missing ExecutionUpdated commit: exists=%t err=%v", exists, findErr)
		}
		updated, _ = rec.Payload.(domain.ExecutionUpdatedPayload)
		return nil
	}); readErr != nil {
		t.Fatal(readErr)
	}
	if state.Stage != domain.StateStageUserMessage || !state.CanRequestLLM() {
		t.Fatalf("state after ExecutionUpdated = %+v, want runnable UserMessage", state)
	}
	if updated.WorkspaceID != testWorkspace || updated.ExecutionID != owner.ExecutionID || updated.Name != "Build project" ||
		updated.Status != workspace.ExecutionPhaseFinished.String() || updated.ExitCode == nil || *updated.ExitCode != 0 {
		t.Fatalf("unexpected ExecutionUpdatedPayload: %+v", updated)
	}

	// Close the system turn and verify duplicate delivery is idempotently ignored.
	if closeErr := second.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		if _, appendErr := second.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{
				{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Build succeeded."}}}},
				{Payload: domain.CompletedSuccessPayload{}},
			},
		}); appendErr != nil {
			return appendErr
		}
		_, stopErr := second.store.StopTurnLocked(c, tx, current, time.Time{})
		return stopErr
	}); closeErr != nil {
		t.Fatal(closeErr)
	}
	if _, finishErr := s.turns.Finish(ctx, second.lease, store.TurnControl{Scope: store.ScopeSystem, MessageID: second.messageID}, store.TurnResult{}); finishErr != nil {
		t.Fatalf("finish system turn: %v", finishErr)
	}

	dupCtrl := ctrl
	dupCtrl.EventID = uuid.NewV7().String()
	if dupErr := deliverer.DeliverExecutionUpdated(ctx, s.key, dupCtrl); dupErr != nil {
		t.Fatalf("deliver duplicate: %v", dupErr)
	}
	lease3, ok, err := s.turns.Acquire(ctx, s.key)
	if err != nil || !ok {
		t.Fatalf("acquire for duplicate: ok=%t err=%v", ok, err)
	}
	third := &turn{pool: s.pool, turns: s.turns, lease: lease3, store: s.st.WithLease(lease3.Token), workspaceOperations: connector}
	if refreshErr := third.refresh(ctx); refreshErr != nil {
		t.Fatal(refreshErr)
	}
	if ready3, startErr := third.startExecution(ctx, third.controls()); startErr != nil || ready3 {
		t.Fatalf("duplicate background exit must retire silently: ready=%t err=%v", ready3, startErr)
	}
}

func TestBackgroundExecutionNotifyOptOutFalseDoesNotWakeOwner(t *testing.T) {
	s := newWorkspaceSession(t)
	ctx := t.Context()

	var sent public.ExecutionRequest
	connector := executionConnector{
		start: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			if _, verify, err := s.resolver.ResolveStart(c, req); err != nil || verify == nil || verify(c) != nil {
				t.Fatalf("resolve start: %v", err)
			}
			sent = req
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		read: func(_ context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
			return public.OutputResult{
				Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning},
				Output:    public.ClientOutput{Stdout: public.ClientOutputRange{}},
			}, nil
		},
		inspect: func(context.Context, public.ExecutionRequest) (public.ExecutionResult, error) {
			t.Fatal("notify_on_exit=false must never trigger background inspect")
			return public.ExecutionResult{}, nil
		},
	}

	first, machine := s.open(t, connector)
	startCall := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"./server","name":"Run dev server","yield_time_ms":0,"notify_on_exit":false}`)
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{startCall}}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.prepareExecution(ctx, machine, startCall); err != nil || sent.ExecutionID.IsZero() {
		t.Fatalf("prepareExecution: err=%v", err)
	}
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		if _, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		}); err != nil {
			return err
		}
		_, err := first.store.StopTurnLocked(c, tx, current, time.Time{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.turns.Finish(ctx, first.lease, store.TurnControl{MessageID: first.messageID}, store.TurnResult{}); err != nil {
		t.Fatal(err)
	}

	var owner store.ExecutionOwner
	var found bool
	if err := s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		var readErr error
		owner, found, readErr = s.st.FindExecutionOwner(c, r, s.key.TenantID, testWorkspace, sent.ExecutionID.String())
		return readErr
	}); err != nil || !found || owner.NotifyOnExit {
		t.Fatalf("FindExecutionOwner opt-out = (%+v, %t, %v), want NotifyOnExit=false", owner, found, err)
	}

	deliverer := turncontrol.NewSystemDeliverer(s.turns, func(context.Context, domain.WakeupRequest) error { return nil })
	if err := deliverer.DeliverExecutionUpdated(ctx, s.key, turncontrol.ExecutionUpdatedControl{
		InstanceID: owner.InstanceID, DispatchID: owner.DispatchID, WorkspaceID: owner.WorkspaceID,
		ExecutionID: owner.ExecutionID, EventID: uuid.NewV7().String(), Name: owner.Name,
	}); err != nil {
		t.Fatal(err)
	}
	lease2, ok, err := s.turns.Acquire(ctx, s.key)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%t err=%v", ok, err)
	}
	inspectReq := sent
	inspectReq.WorkerFence = lease2.WorkerFence()
	if actor, _, err := s.resolver.ResolveInspect(ctx, inspectReq); err == nil || actor != uuid.Nil() {
		t.Fatalf("ResolveInspect must deny notify_on_exit=false: actor=%s err=%v", actor, err)
	}
	second := &turn{pool: s.pool, turns: s.turns, lease: lease2, store: s.st.WithLease(lease2.Token), workspaceOperations: connector}
	if err := second.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if ready, err := second.startExecution(ctx, second.controls()); err != nil || ready {
		t.Fatalf("notify_on_exit=false control must retire silently: ready=%t err=%v", ready, err)
	}
}

func TestBackgroundExecutionNotifyActiveOwnerTurn(t *testing.T) {
	s := newWorkspaceSession(t)
	ctx := t.Context()

	var sent public.ExecutionRequest
	connector := executionConnector{
		start: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			if _, verify, err := s.resolver.ResolveStart(c, req); err != nil || verify == nil || verify(c) != nil {
				t.Fatalf("resolve start: %v", err)
			}
			sent = req
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		read: func(_ context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
			return public.OutputResult{
				Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning},
				Output:    public.ClientOutput{Stdout: public.ClientOutputRange{}},
			}, nil
		},
		inspect: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			actor, verify, err := s.resolver.ResolveInspect(c, req)
			if err != nil || verify == nil || verify(c) != nil || actor != s.actor {
				t.Fatalf("resolve inspect during active turn: actor=%s err=%v", actor, err)
			}
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(2))}, nil
		},
	}

	active, machine := s.open(t, connector)
	startCall := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"go test ./...","name":"Run tests","yield_time_ms":0}`)
	if err := active.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, err := active.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{startCall}}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := active.prepareExecution(ctx, machine, startCall); err != nil {
		t.Fatal(err)
	}

	deliverer := turncontrol.NewSystemDeliverer(s.turns, func(context.Context, domain.WakeupRequest) error { return nil })
	if err := deliverer.DeliverExecutionUpdated(ctx, s.key, turncontrol.ExecutionUpdatedControl{
		InstanceID:  sent.InstanceID,
		DispatchID:  sent.DispatchID,
		WorkspaceID: sent.WorkspaceID.String(),
		ExecutionID: sent.ExecutionID.String(),
		EventID:     uuid.NewV7().String(),
		Name:        "Run tests",
	}); err != nil {
		t.Fatal(err)
	}
	if err := active.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	view := active.controls()
	if len(view.Pending) != 1 {
		t.Fatalf("expected 1 queued system control, got %d", len(view.Pending))
	}
	// Must be deferred while ordinary tools are pending, and eligible once settled.
	if _, eligible, err := nextEligibleControl(domain.AgentState{Stage: domain.StateStageToolPending}, view.Pending); err != nil || eligible {
		t.Fatalf("ExecutionUpdated must defer during ToolPending: eligible=%t err=%v", eligible, err)
	}
	state, err := active.nextState(ctx, machine)
	if err != nil {
		t.Fatal(err)
	}
	handled, err := active.driveControlOrRecovery(ctx, machine, view, state)
	if err != nil || !handled {
		t.Fatalf("driveControlOrRecovery: handled=%t err=%v", handled, err)
	}
	nextState, err := active.nextState(ctx, machine)
	if err != nil || nextState.Stage != domain.StateStageUserMessage || !nextState.CanRequestLLM() {
		t.Fatalf("state after active-turn consume = %+v, err=%v", nextState, err)
	}
	if err := s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		rec, exists, findErr := s.st.FindInput(c, r, s.key.TenantID, s.key.SessionID, domain.ExecutionExitSourceID(sent.ExecutionID.String()))
		if findErr != nil || !exists {
			t.Fatalf("missing ExecutionUpdated commit: exists=%t err=%v", exists, findErr)
		}
		p, _ := rec.Payload.(domain.ExecutionUpdatedPayload)
		if p.ExitCode == nil || *p.ExitCode != 2 || p.Name != "Run tests" {
			t.Fatalf("unexpected payload: %+v", p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundExecutionNotifyAfterSteerInterruptPreservesExecutionID(t *testing.T) {
	s := newWorkspaceSession(t)
	ctx := t.Context()

	var sent public.ExecutionRequest
	phase := workspace.ExecutionPhaseRunning
	var exitCode *int32
	connector := executionConnector{
		start: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			if _, verify, err := s.resolver.ResolveStart(c, req); err != nil || verify == nil || verify(c) != nil {
				t.Fatalf("resolve start: %v", err)
			}
			sent = req
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		inspect: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			actor, verify, err := s.resolver.ResolveInspect(c, req)
			if err != nil || verify == nil || verify(c) != nil || actor != s.actor {
				t.Fatalf("resolve inspect: actor=%s err=%v", actor, err)
			}
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: phase, ExitCode: exitCode}, nil
		},
	}

	first, machine := s.open(t, connector)
	startCall := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"sleep 30","name":"Long compile","yield_time_ms":30000}`)
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{startCall}}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Start transitions spawn_script -> await_execution while process keeps running.
	if err := first.prepareExecution(ctx, machine, startCall); err != nil || sent.ExecutionID.IsZero() {
		t.Fatalf("prepareExecution: err=%v", err)
	}

	// User steers while execution wait is pending: settled result MUST retain execution_id (D-06).
	var settled []domain.PendingToolCall
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		var appendErr error
		settled, _, appendErr = statemachine.AppendUserTx(c, tx, first.store, current, uuid.NewV7().String(), "nevermind, check something else", nil)
		return appendErr
	}); err != nil {
		t.Fatalf("steer interrupt: %v", err)
	}
	if len(settled) != 1 || settled[0].ExecutionID != sent.ExecutionID.String() {
		t.Fatalf("expected settled execution wait with execution_id %s, got %+v", sent.ExecutionID, settled)
	}

	// Verify persisted Work.CompletedTool carries execution_id and is NOT falsely treated as terminal exit.
	if err := s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		rec, found, err := s.st.GetLatestCommitByType(c, r, store.GetLatestCommitByTypeParams{
			TenantID: s.key.TenantID, SessionID: s.key.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
		})
		if err != nil || !found {
			t.Fatalf("missing settled tool commit: found=%t err=%v", found, err)
		}
		completed, ok := rec.Payload.(domain.CompletedToolPayload)
		if !ok {
			t.Fatalf("unexpected payload type %T", rec.Payload)
		}
		var out struct {
			Status      string `json:"status"`
			ExecutionID string `json:"execution_id"`
		}
		if unmarshalErr := json.Unmarshal(completed.Result.Output, &out); unmarshalErr != nil {
			t.Fatalf("unmarshal interrupted tool result: %v (raw=%s)", unmarshalErr, completed.Result.Output)
		}
		if out.Status != "interrupted" || out.ExecutionID != sent.ExecutionID.String() {
			t.Fatalf("interrupted tool result lost execution_id: %+v", out)
		}
		snap, err := s.st.GetTurnSnapshot(c, r, store.TurnSnapshotParams{TenantID: s.key.TenantID, SessionID: s.key.SessionID})
		if err != nil {
			return err
		}
		origin, ok, err := s.st.FindSessionExecutionOrigin(c, r, snap.Session, testWorkspace, sent.ExecutionID.String())
		if err != nil || !ok {
			t.Fatalf("FindSessionExecutionOrigin: ok=%t err=%v", ok, err)
		}
		absorbed, err := s.st.IsExecutionNotifiedOrTerminal(c, r, snap.Session, origin.CommitIndex, origin.InstanceID, origin.ExecutionID)
		if err != nil || absorbed {
			t.Fatalf("steer-interrupted execution must not be absorbed: absorbed=%t err=%v", absorbed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Also verify CancelTx preserves execution_id on a bound execution wait (D-06).
	cancelCall := pendingExecution(domain.PendingCallKindAwaitExecution, `{"script":"sleep 10","name":"Cancel me"}`)
	cancelCall.Name = string(domain.PendingCallKindStartExecution)
	cancelCall.WorkspaceID = testWorkspace
	cancelCall.ExecutionID = newExecutionID()
	cancelCall.DispatchID = uuid.NewV7().String()
	cancelCall.TimeoutAt = new(time.Now().UTC().Add(time.Minute))
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		if _, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{cancelCall}}}},
		}); err != nil {
			return err
		}
		snap, err := first.store.GetTurnSnapshot(c, tx, store.TurnSnapshotParams{TenantID: current.TenantID, SessionID: current.ID})
		if err != nil {
			return err
		}
		_, err = agentcore.CancelTx(c, tx, first.store, snap.Session, []domain.PendingToolCall{cancelCall}, []store.CommitInput{{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}})
		if err != nil {
			return err
		}
		_, err = first.store.StopTurnLocked(c, tx, snap.Session, time.Time{})
		return err
	}); err != nil {
		t.Fatalf("cancel execution wait: %v", err)
	}
	if _, err := s.turns.Finish(ctx, first.lease, store.TurnControl{MessageID: first.messageID}, store.TurnResult{}); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		rec, found, err := s.st.GetLatestCommitByType(c, r, store.GetLatestCommitByTypeParams{
			TenantID: s.key.TenantID, SessionID: s.key.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
		})
		if err != nil || !found {
			t.Fatalf("missing cancelled tool commit: found=%t err=%v", found, err)
		}
		completed, ok := rec.Payload.(domain.CompletedToolPayload)
		if !ok {
			t.Fatalf("unexpected payload type %T", rec.Payload)
		}
		var out struct {
			ExecutionID string `json:"execution_id"`
			Error       string `json:"error"`
		}
		if err := json.Unmarshal(completed.Result.Output, &out); err != nil || out.ExecutionID != cancelCall.ExecutionID {
			t.Fatalf("cancelled tool result lost execution_id: %+v err=%v raw=%s", out, err, completed.Result.Output)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Now the original steer-interrupted script finishes in the background and wakes the owner!
	phase = workspace.ExecutionPhaseFinished
	exitCode = new(int32(0))
	deliverer := turncontrol.NewSystemDeliverer(s.turns, func(context.Context, domain.WakeupRequest) error { return nil })
	if err := deliverer.DeliverExecutionUpdated(ctx, s.key, turncontrol.ExecutionUpdatedControl{
		InstanceID:  sent.InstanceID,
		DispatchID:  sent.DispatchID,
		WorkspaceID: sent.WorkspaceID.String(),
		ExecutionID: sent.ExecutionID.String(),
		EventID:     uuid.NewV7().String(),
		Name:        "Long compile",
	}); err != nil {
		t.Fatal(err)
	}
	lease2, ok, err := s.turns.Acquire(ctx, s.key)
	if err != nil || !ok {
		t.Fatalf("acquire after steer-interrupted background exit: ok=%t err=%v", ok, err)
	}
	second := &turn{pool: s.pool, turns: s.turns, lease: lease2, store: s.st.WithLease(lease2.Token), workspaceOperations: connector}
	if err := second.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if ready, err := second.startExecution(ctx, second.controls()); err != nil || !ready {
		t.Fatalf("steer-interrupted background script failed to wake owner on exit: ready=%t err=%v", ready, err)
	}
	if !slices.Contains([]domain.StateStage{domain.StateStageUserMessage}, func() domain.StateStage {
		var st domain.AgentState
		_ = s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
			snap, err := s.st.GetTurnSnapshot(c, r, store.TurnSnapshotParams{TenantID: s.key.TenantID, SessionID: s.key.SessionID})
			if err == nil {
				st = snap.State
			}
			return err
		})
		return st.Stage
	}()) {
		t.Fatal("owner session did not transition to UserMessage after steer-interrupted script exited")
	}
}

// Consecutive completions need exactly one reset between them. A notice writes
// it when it reopens a completed session, not when it joins a cycle that a
// parked turn already started.
func TestBackgroundExecutionNotifyResetsCompletionOnce(t *testing.T) {
	const complete, reset = domain.CompletionOpComplete, domain.CompletionOpReset
	final := []domain.CommitPayload{
		domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Done."}}},
		domain.CompletedSuccessPayload{},
	}
	for _, tc := range []struct {
		name                     string
		parked                   bool
		before, notice, reopened []domain.CompletionOperation
	}{
		{
			name:   "completed",
			before: []domain.CompletionOperation{complete},
			notice: []domain.CompletionOperation{reset},
			// Closing a turn after a deferred terminal on an existing watermark emits a reset before complete.
			reopened: []domain.CompletionOperation{reset, complete},
		},
		// An open-turn terminal superseded by a subsequent user message before turn close emits neither complete nor reset.
		{name: "parked after completion", parked: true, reopened: []domain.CompletionOperation{complete}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newWorkspaceSession(t)
			s.st = s.st.WithCompletionIntentsEnabled(true)
			ctx := t.Context()

			var sent public.ExecutionRequest
			connector := executionConnector{
				start: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
					sent = req
					return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
				},
				read: func(_ context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
					return public.OutputResult{Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}}, nil
				},
				inspect: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
					return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(0))}, nil
				},
			}
			commit := func(worker *turn, payloads ...domain.CommitPayload) {
				t.Helper()
				inputs := make([]store.CommitInput, len(payloads))
				for i, payload := range payloads {
					inputs[i].Payload = payload
				}
				if err := worker.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
					_, err := worker.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
						TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(), Commits: inputs,
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			finish := func(worker *turn) {
				t.Helper()
				if err := worker.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
					_, err := worker.store.StopTurnLocked(c, tx, current, time.Time{})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.turns.Finish(ctx, worker.lease, store.TurnControl{Scope: worker.scope, MessageID: worker.messageID}, store.TurnResult{}); err != nil {
					t.Fatal(err)
				}
			}
			deliverer := turncontrol.NewSystemDeliverer(s.turns, func(context.Context, domain.WakeupRequest) error { return nil })
			notify := func() (*turn, bool) {
				t.Helper()
				if err := deliverer.DeliverExecutionUpdated(ctx, s.key, turncontrol.ExecutionUpdatedControl{
					InstanceID: sent.InstanceID, DispatchID: sent.DispatchID, WorkspaceID: sent.WorkspaceID.String(),
					ExecutionID: sent.ExecutionID.String(), EventID: uuid.NewV7().String(), Name: "Build project",
				}); err != nil {
					t.Fatal(err)
				}
				lease, ok, err := s.turns.Acquire(ctx, s.key)
				if err != nil || !ok {
					t.Fatalf("acquire: ok=%t err=%v", ok, err)
				}
				worker := &turn{pool: s.pool, turns: s.turns, lease: lease, store: s.st.WithLease(lease.Token), workspaceOperations: connector}
				if err = worker.refresh(ctx); err != nil {
					t.Fatal(err)
				}
				ready, err := worker.startExecution(ctx, worker.controls())
				if err != nil {
					t.Fatal(err)
				}
				return worker, ready
			}
			snapshot := func() store.TurnSnapshotResult {
				t.Helper()
				var snap store.TurnSnapshotResult
				if err := s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
					var err error
					snap, err = s.st.GetTurnSnapshot(c, r, store.TurnSnapshotParams{TenantID: s.key.TenantID, SessionID: s.key.SessionID})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return snap
			}
			// Acknowledge each batch so that the next check sees only new operations.
			requireOps := func(step string, want ...domain.CompletionOperation) {
				t.Helper()
				var got []domain.CompletionOperation
				if err := s.pool.WithinTenantTx(ctx, s.key.TenantID, nil, func(c context.Context, tx db.Tx) error {
					got = nil
					for {
						intent, found, err := s.st.GetEarliestCompletionIntent(c, tx, s.key.TenantID, s.key.SessionID)
						if err != nil || !found {
							return err
						}
						got = append(got, intent.Operation)
						if _, err = s.st.AckCompletionIntent(c, tx, s.key.TenantID, s.key.SessionID, intent.Seq); err != nil {
							return err
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s: completion operations = %v, want %v", step, got, want)
				}
			}

			first, machine := s.open(t, connector)
			start := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"make build","name":"Build project","yield_time_ms":0}`)
			commit(first, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{start}})
			if err := first.prepareExecution(ctx, machine, start); err != nil || sent.ExecutionID.IsZero() {
				t.Fatalf("prepareExecution: err=%v sent=%+v", err, sent)
			}
			commit(first, final...)
			if tc.parked {
				wait := pendingExecution(domain.PendingCallKindAwaitEvent, `{"message":"wait for timer","timeout":60}`)
				wait.TimeoutAt = new(time.Now().UTC().Add(time.Minute))
				commit(first, domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "wait a minute"}}})
				commit(first, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{wait}})
			}
			finish(first)
			requireOps("before the notice", tc.before...)

			second, ready := notify()
			opened := snapshot()
			if !ready || opened.State.Stage != domain.StateStageUserMessage || len(opened.State.PendingCalls) != 0 {
				t.Fatalf("notice did not open a runnable turn: ready=%t state=%+v", ready, opened.State)
			}
			if second.session.HeadCommitIndex != opened.Session.HeadCommitIndex || second.session.MainTrackCommitIndex != opened.Session.MainTrackCommitIndex {
				t.Fatalf("worker heads = (%d, %d), want committed (%d, %d)", second.session.HeadCommitIndex, second.session.MainTrackCommitIndex,
					opened.Session.HeadCommitIndex, opened.Session.MainTrackCommitIndex)
			}
			requireOps("after the notice", tc.notice...)
			commit(second, final...)
			finish(second)
			requireOps("after the reopened turn", tc.reopened...)

			closed := snapshot().Session
			if _, ready = notify(); ready {
				t.Fatal("duplicate notice opened another turn")
			}
			if after := snapshot().Session; after.TurnClock != closed.TurnClock || after.HeadCommitIndex != closed.HeadCommitIndex {
				t.Fatalf("duplicate notice advanced the session: %+v, want %+v", after, closed)
			}
			requireOps("after a duplicate notice")
		})
	}
}
