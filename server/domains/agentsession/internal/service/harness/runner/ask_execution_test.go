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
)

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
	admit := func() {
		t.Helper()
		ok, err := s.turns.AdmitControl(ctx, s.key, first.messageID, store.TurnControl{
			MessageID: id, ExpectedTurnClock: first.session.TurnClock, SessionScoped: true, Payload: string(payload),
		})
		if err != nil || !ok {
			t.Fatalf("admit creation: %t, %v", ok, err)
		}
	}
	var wait domain.PendingToolCall
	s.turns.SetWaitScheduler(func(c context.Context, key store.TurnKey, calls []domain.PendingToolCall) error {
		if key != s.key || len(calls) != 1 || calls[0].InstanceID != call.InstanceID || calls[0].TimeoutAt == nil ||
			!domain.JSONValuesEqualLossless(calls[0].AwaitMeta, store.ExecutionWaitAnchor(first.messageID)) {
			t.Fatalf("wrong execution wait: %+v", calls)
		}
		if wait.TimeoutAt == nil {
			wait = calls[0]
			if beforeRelease {
				// Admit after Park's queue read but before its atomic release.
				// A concurrent wake loses the lease race and will not try again.
				admit()
				if _, acquired, err := s.turns.Acquire(c, key); err != nil || acquired {
					t.Fatalf("creation wake acquired the active lease: %v", err)
				}
			}
		} else if !calls[0].Equal(wait) {
			t.Fatal("creation changed the execution wait or its absolute deadline")
		}
		return nil
	})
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
