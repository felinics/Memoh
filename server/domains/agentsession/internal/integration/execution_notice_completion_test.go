package integration_test

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// A script can exit while the final answer is streaming. The running turn takes
// the notice before it closes. A successor closes the answered turn first and
// then opens another one for the notice.
func TestExecutionNoticeCompletionFollowsClose(t *testing.T) {
	t.Parallel()
	const complete, reset = domain.CompletionOpComplete, domain.CompletionOpReset
	for _, tc := range []struct {
		name                     string
		takeover, forgot, system bool
		want                     []domain.CompletionOperation
	}{
		{name: "running turn", want: []domain.CompletionOperation{reset, reset, complete}},
		{name: "after takeover", takeover: true, want: []domain.CompletionOperation{reset, reset, complete, reset, complete}},
		{name: "after losing the owner", takeover: true, forgot: true, want: []domain.CompletionOperation{reset, reset, complete, reset, complete}},
		{name: "after losing the system owner", takeover: true, forgot: true, system: true, want: []domain.CompletionOperation{reset, reset, complete, reset, complete}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			answer, entered, release := pausedOutput(t, stepFinalText("answered"))
			models := newScriptedModelResolver(
				stepOutput(llm.FinishReasonToolCalls, toolCallEvent("script", "spawn_script", `{"script":"work","name":"work","yield_time_ms":0}`)),
				stepFinalText("started"), answer, stepFinalText("script handled"),
			)
			h := newTestAwaitHarness(t, models, nil)
			h.operator = operator.New(h.env.PrimaryPools.App, h.env.Store, h.turns, h.dispatch, nil).
				WithWorkspaceBindingCheck(func(context.Context, workspace.WorkspaceID) error { return nil })
			policy := &pauseAfterCommit{TenantTransactor: h.runnerTx}
			h.runnerTx = policy
			var started atomic.Pointer[public.ExecutionRequest]
			connector := &claimingExecutionConnector{
				onStart: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
					started.Store(&req)
					return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
				},
				onInspect: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
					return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(0))}, nil
				},
			}
			start := func() { h.startRunnerWithTestClock(ctx, models, runner.WithWorkspaceOperations(connector)) }
			start()

			workspaceID, directory := workspace.NewWorkspaceID().String(), "project"
			if _, err := h.operator.SubmitControl(h.customerCtx, op.Submission{
				TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv, MessageID: uuid.NewV7().String(),
				Action: &op.InputCommand{
					Text: "start background work", ProviderID: h.providerID, Model: "mock-model",
					WorkspaceID: &workspaceID, WorkingDirectory: &directory,
				},
			}); err != nil {
				t.Fatal(err)
			}
			first, _ := h.waitClosed(conv, "script started", domain.StateStageCompletedSuccess)
			h.waitRedisIdle(conv, "script started")
			worker, key := h.env.PrimaryPools.Worker, store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
			if ops, _ := drainCompletionIntents(t, worker, h.env.Store, key.TenantID, key.SessionID); !slices.Equal(ops, []domain.CompletionOperation{complete}) {
				t.Fatalf("first turn published %v", ops)
			}

			if tc.system {
				h.fireSchedule(conv)
			} else {
				h.submitUser(conv, first.TurnClock, "meanwhile")
			}
			awaitBarrier(t, entered)
			sent := started.Load()
			if err := h.delivery.DeliverExecutionUpdated(ctx, key, turncontrol.ExecutionUpdatedControl{
				InstanceID: sent.InstanceID, DispatchID: sent.DispatchID, WorkspaceID: sent.WorkspaceID.String(),
				ExecutionID: sent.ExecutionID.String(), EventID: uuid.NewV7().String(), Name: "work",
			}); err != nil {
				t.Fatal(err)
			}
			if tc.takeover {
				committed, resume := pauseRunnerCommit(policy)
				defer resume()
				release()
				awaitBarrier(t, committed)
				h.dropRedis(key, ":lease")
				if tc.forgot {
					h.dropRedis(key, "")
				}
				resume()
				start()
				if err := h.dispatch(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
					t.Fatal(err)
				}
			}
			release()

			var notice domain.CommitRecord
			closed, _ := h.waitState(conv, "script handled", func(s domain.Session, state domain.AgentState) bool {
				if s.TurnOpen || state.Stage != domain.StateStageCompletedSuccess {
					return false
				}
				for _, notice = range h.recordsOfType(conv, domain.CommitTypeWorkEventExecutionUpdated) {
					return notice.CommitIndex < s.HeadCommitIndex
				}
				return false
			})
			h.waitRedisIdle(conv, "script handled")
			ops, last := drainCompletionIntents(t, worker, h.env.Store, key.TenantID, key.SessionID)
			if !slices.Equal(ops, tc.want) || last.CommitIndex != closed.HeadCommitIndex || notice.SourceEventID != domain.ExecutionExitSourceID(sent.ExecutionID.String()) {
				t.Fatalf("published %v ending at %+v, want %v ending at head %d after notice %d", ops, last, tc.want, closed.HeadCommitIndex, notice.CommitIndex)
			}
		})
	}
}

// The exit notice is queued but not recorded, so the wait must return the turn that handles it.
func TestCompletionWaitSeesQueuedExecutionNotice(t *testing.T) {
	t.Parallel()
	c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{
		stepOutput(llm.FinishReasonToolCalls, toolCallEvent("script", "spawn_script", `{"script":"work","name":"work","yield_time_ms":0}`)),
		stepFinalText("started"), stepFinalText("script handled"),
	})
	h, ctx := c.h, t.Context()
	h.operator = operator.New(h.env.PrimaryPools.App, h.env.Store, h.turns, h.dispatch, nil).
		WithWorkspaceBindingCheck(func(context.Context, workspace.WorkspaceID) error { return nil })
	var started atomic.Pointer[public.ExecutionRequest]
	connector := &claimingExecutionConnector{
		onStart: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			started.Store(&req)
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		onInspect: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(0))}, nil
		},
	}
	h.startRunnerWithTestClock(ctx, c.models, runner.WithAwaitAuthorizer(c.authorizer), runner.WithWorkspaceOperations(connector))
	workspaceID, directory := workspace.NewWorkspaceID().String(), "project"
	c.submit(1, &op.ConfigCommand{WorkspaceID: &workspaceID, WorkingDirectory: &directory})
	h.waitRedisIdle(c.b, "workspace bound")
	h.submitUser(c.b, c.session(c.b).TurnClock, "start background work")
	before, _ := h.waitState(c.b, "script started", func(s domain.Session, state domain.AgentState) bool {
		return !s.TurnOpen && state.Stage == domain.StateStageCompletedSuccess && started.Load() != nil
	})
	h.waitRedisIdle(c.b, "script started")
	c.old = before.HeadCommitIndex

	sent := started.Load()
	wake := c.holdWork(func() {
		if err := h.delivery.DeliverExecutionUpdated(ctx, c.key(), turncontrol.ExecutionUpdatedControl{
			InstanceID: sent.InstanceID, DispatchID: sent.DispatchID, WorkspaceID: sent.WorkspaceID.String(),
			ExecutionID: sent.ExecutionID.String(), EventID: uuid.NewV7().String(), Name: "work",
		}); err != nil {
			t.Fatal(err)
		}
	})
	c.startWaiter()
	c.waitWaiterParked("queued exit notice")
	wake()
	got := c.waitResult()
	if notice := c.commitOf(domain.CommitTypeWorkEventExecutionUpdated, domain.ExecutionExitSourceID(sent.ExecutionID.String())); got.CommitIndex <= notice || notice <= c.old {
		t.Fatalf("wait returned %+v, want the answer after notice %d", got, notice)
	}
}
