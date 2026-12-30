package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// Lose the response after the test has checked the live stop reservation.
type lostStopReply struct {
	*orphanConnector
	stops executionCalls[public.ExecutionResult]
}

func (c lostStopReply) StopExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	if _, err := c.stops.send(ctx, req); err != nil {
		return public.ExecutionResult{}, err
	}
	return public.ExecutionResult{}, errors.New("stop reply lost")
}

func openWorkspaceSession(ctx context.Context, t *testing.T, pool *db.Pool, turns *store.TurnStore, tenant, actor uuid.UUID, task string, origin bool) (store.TurnLease, string) {
	t.Helper()
	conversation := uuid.NewV7()
	id, err := turncontrol.SessionID(tenant, actor, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	input := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: fmt.Sprintf(`{"text":%q}`, task)}
	if _, err = turns.AdmitControl(ctx, key, "", input); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire workspace turn: %t, %v", ok, err)
	}
	owned := store.New().WithLease(lease.Token)
	params := store.CreateSessionParams{TenantID: tenant, ID: id, ActorID: &actor, ConversationID: &conversation}
	commits := statemachine.InputCommits(input.MessageID, task, "", nil, &domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "local",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: waitWorkspace, Path: "project"},
	})
	if err = pool.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		session, _, createErr := owned.CreateSessionAndOpenTurn(ctx, tx, params, commits)
		if createErr != nil || !origin {
			return createErr
		}
		return reserveOrigin(ctx, tx, owned, session)
	}); err != nil {
		t.Fatal(err)
	}
	return lease, input.MessageID
}

func pendingStop() domain.PendingToolCall {
	return domain.PendingToolCall{
		Kind: domain.PendingCallKindStopExecution, Name: "stop_execution", CallID: "reused", InstanceID: domain.NewToolInstanceID(),
		Arguments: []byte(`{"execution_id":"` + waitExecution + `","name":"Stop script"}`),
	}
}

func TestStopExecutionDispatch(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	resolver := authority.New(pools.App, st, turns)
	tenant, actor := uuid.NewV7(), uuid.NewV7()

	t.Run("unregistered stop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		lease, message := openWorkspaceSession(ctx, t, pools.Worker, turns, tenant, actor, "stop", true)
		ackOpeningControl(ctx, t, turns, lease, message)
		// A real start and a matching snapshot cannot substitute for the stop reservation.
		call := pendingStop()
		call.ExecutionID, call.WorkspaceID, call.DispatchID = waitExecution, waitWorkspace, uuid.NewV7().String()
		appendOriginCall(ctx, t, pools.Worker, lease, call)
		assertOriginDenied(ctx, t, resolver.ResolveStop, executionRequestFor(t, lease, call))
	})

	// The actor, workspace, execution and provider call ID are identical.
	// Only the session that reserved the start may request or inspect a stop.
	for _, tc := range []struct {
		name          string
		origin, bound bool
	}{
		{"lost reply", true, false},
		{"another session", false, false},
		{"forged reservation", false, true},
		{"worker handoff", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			lease, message := openWorkspaceSession(ctx, t, pools.Worker, turns, tenant, actor, "stop", tc.origin)
			call := pendingStop()
			after := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey).Session.HeadCommitIndex
			if tc.bound {
				after = appendOriginCall(ctx, t, pools.Worker, lease, call)
				// Hand off after the original worker reserves the stop but before it sends.
				ackOpeningControl(ctx, t, turns, lease, message)
				unbound := call
				call.ExecutionID, call.WorkspaceID, call.DispatchID = waitExecution, waitWorkspace, uuid.NewV7().String()
				session := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey).Session
				if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
					_, err := st.WithLease(lease.Token).ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
						TenantID: tenant, SessionID: lease.SessionID, Fence: session.Fence(), ExpectedCall: unbound, NewCall: call,
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			bound := call
			bound.ExecutionID, bound.WorkspaceID = waitExecution, waitWorkspace
			req := executionRequestFor(t, lease, bound)
			if tc.bound {
				if tc.origin {
					requireStopIntent(ctx, t, resolver, resolver.ResolveStop, req, actor, true)
					requireStopIntent(ctx, t, resolver, resolver.ResolveInspect, req, actor, false)
				} else {
					assertOriginDenied(ctx, t, resolver.ResolveStop, req)
					assertOriginDenied(ctx, t, resolver.ResolveInspect, req)
				}
			}
			changes, err := turns.SubscribeState(ctx, lease.TurnKey)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = changes.Close() }()
			if ok, releaseErr := turns.Relinquish(ctx, lease, true); releaseErr != nil || !ok {
				t.Fatalf("handoff: %t, %v", ok, releaseErr)
			}
			seen := lostStopReply{newOrphanConnector(t), make(executionCalls[public.ExecutionResult], 1)}
			denied := seen.deniedConnector
			var connector public.WorkspaceOperations = seen
			if !tc.origin {
				connector = denied
			}
			if tc.bound {
				worker := orphanWorker(ctx, t, pools.Worker, cache, connector)
				job := agentjobs.WakeupJobArgs{TenantID: tenant.String(), SessionID: lease.SessionID.String(), Reason: domain.WakeupReasonHandoff}
				if err = worker.Execute(ctx, job, jobs.ExecMeta{}); err != nil {
					t.Fatal(err)
				}
			} else {
				models := &hookedModelResolver{profile: defaultTestProfile(), onCall: func(_ context.Context, idx int, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
					if idx == 0 {
						if emitErr := emit(llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: call.CallID, Name: call.Name, Arguments: call.Arguments}}); emitErr != nil {
							return llm.StreamResult{}, emitErr
						}
						return llm.StreamResult{Model: "local", FinishReason: llm.FinishReasonToolCalls}, nil
					}
					return llm.StreamResult{Model: "local", FinishReason: llm.FinishReasonStop}, nil
				}}
				r := runner.New(pools.Worker, st, models, turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil, 2, runner.WithWorkspaceOperations(capabilityConnector{connector}))
				if err = r.Start(ctx); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = r.Stop(context.WithoutCancel(ctx)) })
				if err = r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: lease.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.origin {
				if tc.bound {
					assertDeniedWait(ctx, t, pools.Worker, lease.TurnKey, call, changes, after)
				} else {
					var record domain.CommitRecord
					for {
						var found bool
						if err = pools.Worker.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
							var rErr error
							record, found, rErr = st.GetLatestCommitByType(rCtx, r, store.GetLatestCommitByTypeParams{
								TenantID: tenant, SessionID: lease.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
							})
							return rErr
						}); err != nil {
							t.Fatal(err)
						}
						if found && record.CommitIndex > after {
							break
						}
						if _, err = changes.Next(ctx); err != nil {
							t.Fatal(err)
						}
					}
					completed, ok := record.Payload.(domain.CompletedToolPayload)
					var result map[string]string
					if !ok || completed.Call.CallID != call.CallID || completed.Call.Name != call.Name ||
						!completed.Result.IsError || json.Unmarshal(completed.Result.Output, &result) != nil ||
						len(result) != 1 || result["error"] == "" || strings.Contains(result["error"], "revoked at connector") {
						t.Fatalf("expected only a sanitized error, got %+v", record.Payload)
					}
				}
				if len(denied.seen) != 0 {
					t.Fatal("a foreign stop reached the connector")
				}
				return
			}
			calls, resolve := seen.stops, resolver.ResolveStop
			if tc.bound {
				calls, resolve = seen.inspections, resolver.ResolveInspect
			}
			check := calls.next(ctx, t, "stop handoff")
			if check.request.WorkerFence == lease.WorkerFence() || !check.request.HasWellFormedWorkerFence() {
				t.Fatal("the successor must hold a new worker lease")
			}
			if tc.bound {
				assertOriginDenied(ctx, t, resolver.ResolveStop, req)
			} else {
				view := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey)
				if len(view.State.PendingCalls) != 1 {
					t.Fatalf("expected one committed stop call, got %+v", view.State.PendingCalls)
				}
				bound = view.State.PendingCalls[0]
				call.InstanceID = bound.InstanceID
				req.InstanceID = bound.InstanceID
				req.DispatchID = bound.DispatchID
			}
			assertOriginDenied(ctx, t, resolve, req)
			req.WorkerFence = check.request.WorkerFence
			if check.request != req {
				t.Fatal("the worker changed or replayed the stop dispatch")
			}
			requireStopIntent(ctx, t, resolver, resolve, req, actor, !tc.bound)
			if tc.bound {
				assertOriginDenied(ctx, t, resolver.ResolveStop, req)
			}
			view := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey)
			if len(view.State.PendingCalls) != 1 || !view.State.PendingCalls[0].Equal(bound) || bound.IsAwaitCall() {
				t.Fatal("stop must persist its exact dispatch without a deadline")
			}
			requireNoExecutionWait(ctx, t, pools.Worker, tenant, bound)
			if !tc.bound {
				close(check.reply)
				check = seen.inspections.next(ctx, t, "inspection after lost stop reply")
				if check.request != req {
					t.Fatal("a lost stop reply must only inspect the same dispatch")
				}
				requireStopIntent(ctx, t, resolver, resolver.ResolveInspect, req, actor, false)
			}
			check.reply <- public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
			result := waitForExecutionResult(ctx, t, pools.Worker, lease.TurnKey, call, changes, after)
			want := `{"execution_id":"` + waitExecution + `","phase":"running","error":"Stop request unconfirmed. Do not retry the stop request."}`
			if !result.IsError || !domain.JSONValuesEqualLossless(result.Output, []byte(want)) ||
				len(seen.stops) != 0 || seen.hasPendingCalls() {
				t.Fatal("stop replayed, read output or misreported the observed evidence")
			}
			assertOriginDenied(ctx, t, resolver.ResolveInspect, req)
		})
	}
}

func requireStopIntent(ctx context.Context, t *testing.T, resolver *authority.Resolver,
	resolve func(context.Context, public.ExecutionRequest) (uuid.UUID, func(context.Context) error, error), req public.ExecutionRequest, actor uuid.UUID, allowClaim bool,
) {
	t.Helper()
	resolved, check, err := resolve(ctx, req)
	if err != nil || resolved != actor || check == nil || check(ctx) != nil {
		t.Fatalf("stop dispatch must resolve only the original actor: %v", err)
	}
	wrong := req
	wrong.DispatchID = uuid.NewV7().String()
	assertOriginDenied(ctx, t, resolve, wrong)
	wrong = req
	wrong.InstanceID = domain.NewToolInstanceID()
	assertOriginDenied(ctx, t, resolve, wrong)
	wrong = req
	wrong.ExecutionID = workspace.ExecutionID{}
	assertOriginDenied(ctx, t, resolve, wrong)
	wrong.ExecutionID = workspace.NewExecutionID()
	assertOriginDenied(ctx, t, resolve, wrong)
	if start, _, startErr := resolver.ResolveStart(ctx, req); start.ActorID != uuid.Nil() || startErr == nil {
		t.Fatalf("stop authorized ResolveStart: %+v, %v", start, startErr)
	}
	assertOriginDenied(ctx, t, resolver.ResolveOutput, req)
	assertOriginDenied(ctx, t, resolver.ResolvePatch, req.Invocation)
	if allowClaim {
		if claimErr := resolver.ClaimDispatch(ctx, req.Invocation); claimErr != nil {
			t.Fatalf("first stop claim failed: %v", claimErr)
		}
		if checkErr := check(ctx); checkErr != nil {
			t.Fatalf("stop recheck failed after claim: %v", checkErr)
		}
	}
	if ae, ok := errors.AsType[*apperr.Error](resolver.ClaimDispatch(ctx, req.Invocation)); !ok || ae.Kind != apperr.KindPermissionDenied {
		t.Fatal("a claimed stop dispatch must not be claimable again")
	}
}
