package authority

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func checkStartResolution(t *testing.T, resolver *Resolver, req public.ExecutionRequest, want public.StartIntent) func(context.Context) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	got, recheck, err := resolver.ResolveStart(ctx, req)
	cancel()
	if startIntentEqual(want, public.StartIntent{}) {
		requireDenied(t, err)
		if !startIntentEqual(got, public.StartIntent{}) || recheck != nil {
			t.Fatal("denied start returned intent or a delivery check")
		}
		return nil
	}
	if err != nil || !startIntentEqual(got, want) || recheck == nil {
		t.Fatalf("expected start intent and delivery check: got=%+v want=%+v err=%v", got, want, err)
	}
	for range 2 {
		if checkErr := recheck(t.Context()); checkErr != nil {
			t.Fatalf("live start delivery check: %v", checkErr)
		}
	}
	return recheck
}

func checkInputResolution(t *testing.T, resolver *Resolver, req public.ExecutionRequest, want public.InputIntent) func(context.Context) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	got, recheck, err := resolver.ResolveInput(ctx, req)
	cancel()
	if want.ActorID == uuid.Nil() {
		requireDenied(t, err)
		if got.ActorID != uuid.Nil() || len(got.Data) != 0 || recheck != nil {
			t.Fatal("denied input returned intent or a delivery check")
		}
		return nil
	}
	if err != nil || got.ActorID != want.ActorID || !bytes.Equal(got.Data, want.Data) || recheck == nil {
		t.Fatalf("expected input intent and delivery check: got=%+v want=%+v err=%v", got, want, err)
	}
	for range 2 {
		if checkErr := recheck(t.Context()); checkErr != nil {
			t.Fatalf("live input delivery check: %v", checkErr)
		}
	}
	return recheck
}

func checkResolution[Request any, Result comparable](t *testing.T, resolve func(context.Context, Request) (Result, func(context.Context) error, error), req Request, want Result) func(context.Context) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	got, recheck, err := resolve(ctx, req)
	cancel()
	var zero Result
	if want == zero {
		requireNoIntent(t, got, err)
		if recheck != nil {
			t.Fatal("denied request returned a delivery check")
		}
		return nil
	}
	if err != nil || got != want || recheck == nil {
		t.Fatalf("expected %T and a delivery check: %v", want, err)
	}
	for range 2 {
		if checkErr := recheck(t.Context()); checkErr != nil {
			t.Fatalf("live delivery check: %v", checkErr)
		}
	}
	return recheck
}

func TestWorkspaceOperationAuthorityTurnFences(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	st := store.New()
	resolver := New(pool, st, turns)
	for _, scenario := range []string{"unproven binding", "lost reply", "new lease", "directory changed", "stop requested"} {
		t.Run("patch/"+scenario, func(t *testing.T) {
			checkPatchDispatch(t, pool, turns, scenario)
		})
	}
	for _, change := range []string{
		"unbound enrollment",
		"stop requested", "turn closed", "revert", "lease replaced", "start directory changed",
		"same pending at later revision", "unproven explicit wait", "unproven explicit read", "unproven stop",
	} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			e, owner, snapshot := startRequest(t)
			if change == "unbound enrollment" {
				settings, ok := snapshot.Settings.Payload.(domain.LlmSettingsSnapshotPayload)
				if !ok {
					t.Fatal("missing settings")
				}
				settings.Cwd = nil
				snapshot.Settings.Payload = settings
			}
			key := store.TurnKey{TenantID: e.TenantID, SessionID: e.SessionID}
			message := uuid.NewV7().String()
			if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: message, Payload: `{}`}); err != nil {
				t.Fatal(err)
			}
			lease, ok, err := turns.Acquire(ctx, key)
			if err != nil || !ok {
				t.Fatalf("acquire: %v, %v", ok, err)
			}
			worker := st.WithLease(lease.Token)
			e.WorkerFence = lease.WorkerFence()
			call := snapshot.State.PendingCalls[0]
			var fence domain.SessionFence
			err = pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
				session, _, createErr := worker.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
					ID: e.SessionID, TenantID: e.TenantID, ActorID: &owner.ActorID, ConversationID: &owner.ConversationID,
				}, []store.CommitInput{{Payload: snapshot.Settings.Payload}})
				if createErr != nil {
					return createErr
				}
				fence = session.Fence()
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			view, inspectErr := turns.Inspect(ctx, lease.TurnKey)
			if inspectErr != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != message {
				t.Fatalf("inspect opening: %+v, %v", view, inspectErr)
			}
			if _, err = turns.AckAndInspect(ctx, lease, view.Pending[0], -1); err != nil {
				t.Fatal(err)
			}
			if change == "unbound enrollment" {
				connectCall := domain.PendingToolCall{
					InstanceID: e.InstanceID, CallID: "enroll", Kind: domain.PendingCallKindTool,
					Name: domain.WorkspaceConnectToolName, Arguments: []byte(`{"name":"device","workdir":"/project"}`),
				}
				err = pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
					_, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
						TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence,
						Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{connectCall}}}},
					})
					return appendErr
				})
				if err != nil {
					t.Fatal(err)
				}
				req := public.WorkspaceConnectRequest{TenantID: e.TenantID, SessionID: e.SessionID, InstanceID: e.InstanceID, WorkerFence: e.WorkerFence}
				want := req
				want.ActorID, want.Name, want.Workdir = owner.ActorID, "device", "/project"
				verify := checkResolution(t, resolver.ResolveConnect, req, want)
				req.WorkerFence = store.TurnLease{Token: uuid.NewV7().String()}.WorkerFence()
				checkResolution(t, resolver.ResolveConnect, req, public.WorkspaceConnectRequest{})
				if _, err = turns.Relinquish(ctx, lease, true); err != nil {
					t.Fatal(err)
				}
				requireDenied(t, verify(ctx))
				return
			}
			binding := bindingFor(e.Invocation)
			intent := public.BindingIntent{ActorID: owner.ActorID, Directory: "project"}
			beforeTools := checkResolution(t, resolver.ResolveBinding, binding, intent)
			wrong := binding
			wrong.WorkspaceID = workspace.NewWorkspaceID()
			checkResolution(t, resolver.ResolveBinding, wrong, public.BindingIntent{})
			checkStartResolution(t, resolver, e, public.StartIntent{})
			initial := call
			unproven := strings.HasPrefix(change, "unproven ")
			if !unproven {
				initial.WorkspaceID, initial.ExecutionID, initial.DispatchID = "", "", ""
			}
			err = pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
				_, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
					TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence,
					Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{initial}}}},
				})
				return appendErr
			})
			if err != nil {
				t.Fatal(err)
			}
			requireDenied(t, beforeTools(ctx))
			replace := func(expected, next domain.PendingToolCall) error {
				return pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
					_, replaceErr := worker.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
						TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: expected, NewCall: next,
					})
					return replaceErr
				})
			}
			if err = replace(initial, call); err != nil {
				t.Fatal(err)
			}
			other := e
			other.TenantID = uuid.NewV7()
			checkStartResolution(t, resolver, other, public.StartIntent{})
			other = e
			other.WorkerFence = ""
			checkStartResolution(t, resolver, other, public.StartIntent{})
			other = e
			other.ExecutionID = workspace.NewExecutionID()
			checkStartResolution(t, resolver, other, public.StartIntent{})
			checkResolution(t, resolver.ResolveOutput, other, public.OutputIntent{})
			checkResolution(t, resolver.ResolvePatch, e.Invocation, public.PatchIntent{})
			wantStart := public.StartIntent{ActorID: owner.ActorID, Script: "pwd", Env: map[string]string{"FOO": "bar"}, Directory: "project", DisplayName: "location"}
			if unproven {
				wantStart = public.StartIntent{}
				requireDenied(t, resolver.ClaimDispatch(ctx, e.Invocation))
			}
			checkStart := checkStartResolution(t, resolver, e, wantStart)
			checkStartRead := checkResolution(t, resolver.ResolveOutput, e, public.OutputIntent{ActorID: wantStart.ActorID})
			if !unproven {
				// Claiming consumes send eligibility once without invalidating the holder's recheck.
				if claimErr := resolver.ClaimDispatch(ctx, e.Invocation); claimErr != nil {
					t.Fatalf("claim proven start: %v", claimErr)
				}
				if checkErr := checkStart(ctx); checkErr != nil {
					t.Fatalf("recheck after start claim: %v", checkErr)
				}
				checkStartResolution(t, resolver, e, wantStart)
				requireDenied(t, resolver.ClaimDispatch(ctx, e.Invocation))
			}
			if change == "start directory changed" {
				changeDirectory(t, pool, worker, e.Invocation, fence, snapshot)
				requireDenied(t, checkStart(ctx))
				requireDenied(t, checkStartRead(ctx))
				checkResolution(t, resolver.ResolveBinding, binding, public.BindingIntent{ActorID: owner.ActorID, Directory: "other"})
				checkStartResolution(t, resolver, e, public.StartIntent{})
				return
			}
			wait := call
			wait.Kind = domain.PendingCallKindAwaitExecution
			if err = replace(call, wait); err != nil {
				t.Fatal(err)
			}
			if !unproven {
				requireDenied(t, checkStart(ctx))
				requireDenied(t, checkStartRead(ctx))
			}
			checkStartResolution(t, resolver, e, public.StartIntent{})
			checkInspect := checkResolution(t, resolver.ResolveInspect, e, owner.ActorID)
			checkRead := checkResolution(t, resolver.ResolveOutput, e, public.OutputIntent{ActorID: owner.ActorID})
			checkBinding := checkResolution(t, resolver.ResolveBinding, binding, intent)

			var wantFreshInspect uuid.UUID
			switch change {
			case "stop requested":
				err = turns.Cancel(ctx, key, message, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
			case "turn closed":
				err = pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
					_, stopErr := worker.StopTurn(ctx, tx, store.StopTurnParams{TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence})
					return stopErr
				})
			case "revert":
				err = pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
					_, revertErr := worker.RevertTo(ctx, tx, store.RevertToParams{
						TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, TargetCommitIndex: 2,
					})
					return revertErr
				})
			case "lease replaced":
				if _, err = turns.Relinquish(ctx, lease, true); err != nil {
					t.Fatal(err)
				}
				next, acquired, acquireErr := turns.Acquire(ctx, key)
				if acquireErr != nil || !acquired {
					t.Fatalf("successor lease: %v", acquireErr)
				}
				// Neither owner may inspect while the stores disagree.
				successor := e
				successor.WorkerFence = next.WorkerFence()
				requireDenied(t, checkInspect(ctx))
				checkResolution(t, resolver.ResolveInspect, e, uuid.Nil())
				checkResolution(t, resolver.ResolveInspect, successor, uuid.Nil())
				requireDenied(t, checkBinding(ctx))
				checkResolution(t, resolver.ResolveBinding, binding, public.BindingIntent{})
				checkResolution(t, resolver.ResolveBinding, bindingFor(successor.Invocation), public.BindingIntent{})
				err = pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
					leased := st.WithLease(next.Token)
					baseline, bErr := leased.GetSessionBaseline(ctx, tx, e.TenantID, e.SessionID)
					if bErr != nil {
						return bErr
					}
					locked, lErr := leased.LockSessionStateMatchingBaseline(ctx, tx, e.TenantID, e.SessionID, baseline)
					if lErr != nil {
						return lErr
					}
					_, claimErr := leased.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
					return claimErr
				})
				if err != nil {
					t.Fatal(err)
				}
				checkResolution(t, resolver.ResolveInspect, successor, owner.ActorID)
				checkResolution(t, resolver.ResolveBinding, bindingFor(successor.Invocation), intent)
			case "same pending at later revision":
				wantFreshInspect = owner.ActorID
				err = replace(wait, wait)
			case "unproven explicit wait", "unproven explicit read", "unproven stop":
				// The initial snapshot was already bound, not an original reservation.
				explicit := wait
				explicit.InstanceID, explicit.DispatchID = domain.NewToolInstanceID(), uuid.NewV7().String()
				e.InstanceID, e.DispatchID = explicit.InstanceID, explicit.DispatchID
				switch change {
				case "unproven explicit wait":
					deadline := time.Now().UTC().Add(time.Minute)
					explicit.Kind, explicit.Name = domain.PendingCallKindAwaitEvent, "await_event"
					explicit.Arguments = []byte(`{"execution_id":"` + executionID + `","yield_time_ms":60000}`)
					explicit.TimeoutAt = &deadline
				case "unproven explicit read":
					explicit.Kind, explicit.Name = domain.PendingCallKindReadOutput, "read_output"
					explicit.Arguments = []byte(`{"execution_id":"` + executionID + `","offset":4}`)
				case "unproven stop":
					explicit.Kind, explicit.Name = domain.PendingCallKindStopExecution, "stop_execution"
					explicit.Arguments = []byte(`{"execution_id":"` + executionID + `"}`)
					explicit.WorkspaceID, explicit.ExecutionID, explicit.DispatchID = "", "", ""
				}
				err = pool.WithinTenantTx(ctx, e.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
					if _, settleErr := worker.CompleteToolCall(ctx, tx, store.CompleteToolCallParams{
						TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: wait,
						Result: domain.ToolResult{Output: []byte(`{"phase":"running"}`)},
					}); settleErr != nil {
						return settleErr
					}
					_, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
						TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence,
						Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{explicit}}}},
					})
					return appendErr
				})
				if err == nil && change == "unproven stop" {
					// Even a real stop reservation cannot substitute for the missing start.
					bound := explicit
					bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = e.WorkspaceID.String(), e.ExecutionID.String(), e.DispatchID
					err = replace(explicit, bound)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			requireDenied(t, checkInspect(ctx))
			requireDenied(t, checkRead(ctx))
			requireDenied(t, checkBinding(ctx))
			switch change {
			case "stop requested", "turn closed", "lease replaced":
				checkResolution(t, resolver.ResolveBinding, binding, public.BindingIntent{})
			default:
				// A new revision can retain the binding without authorizing the old invocation.
				checkResolution(t, resolver.ResolveBinding, binding, intent)
			}
			checkResolution(t, resolver.ResolveInspect, e, wantFreshInspect)
			checkResolution(t, resolver.ResolveOutput, e, public.OutputIntent{ActorID: wantFreshInspect})
			checkResolution(t, resolver.ResolveStop, e, uuid.Nil())
			checkStartResolution(t, resolver, e, public.StartIntent{})
		})
	}
}

func checkPatchDispatch(t *testing.T, pool db.TenantTransactor, turns *store.TurnStore, scenario string) {
	t.Helper()
	ctx := t.Context()
	req, owner, snapshot := startRequest(t)
	e := req.Invocation
	key := store.TurnKey{TenantID: e.TenantID, SessionID: e.SessionID}
	message := uuid.NewV7().String()
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: message, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %v, %v", ok, err)
	}
	view, inspectErr := turns.Inspect(ctx, lease.TurnKey)
	if inspectErr != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != message {
		t.Fatalf("inspect opening: %+v, %v", view, inspectErr)
	}
	if _, err = turns.AckAndInspect(ctx, lease, view.Pending[0], -1); err != nil {
		t.Fatal(err)
	}
	e.WorkerFence = lease.WorkerFence()
	call := domain.PendingToolCall{
		InstanceID: e.InstanceID, CallID: "c1", Name: "apply_patch", Kind: domain.PendingCallKindApplyPatch,
		Arguments: []byte(`{"name":"Update file","patch":"original\n"}`),
	}
	bound := call
	bound.WorkspaceID, bound.DispatchID = e.WorkspaceID.String(), e.DispatchID
	if scenario == "unproven binding" {
		call = bound
	}
	worker := store.New().WithLease(lease.Token)
	resolver := New(pool, store.New(), turns)
	var fence domain.SessionFence
	write := func(fn func(context.Context, db.Tx) error) {
		t.Helper()
		if writeErr := pool.WithinTenantTx(ctx, e.TenantID, nil, fn); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	write(func(ctx context.Context, tx db.Tx) error {
		session, _, createErr := worker.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			ID: e.SessionID, TenantID: e.TenantID, ActorID: &owner.ActorID, ConversationID: &owner.ConversationID,
		}, []store.CommitInput{{Payload: snapshot.Settings.Payload}})
		if createErr != nil {
			return createErr
		}
		fence = session.Fence()
		_, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence,
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
		})
		return appendErr
	})
	replace := func(expected domain.PendingToolCall) {
		t.Helper()
		write(func(ctx context.Context, tx db.Tx) error {
			_, replaceErr := worker.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
				TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: expected, NewCall: bound,
			})
			return replaceErr
		})
	}
	replace(call)
	if scenario != "unproven binding" {
		intent, check, resolveErr := resolver.ResolvePatch(ctx, e)
		if resolveErr != nil || check == nil || intent != (public.PatchIntent{ActorID: owner.ActorID, Directory: "project", Patch: "original\n"}) {
			t.Fatalf("original patch unavailable: %v", resolveErr)
		}
		req.Invocation = e
		checkStartResolution(t, resolver, req, public.StartIntent{})
		checkResolution(t, resolver.ResolveInspect, req, uuid.Nil())
		checkResolution(t, resolver.ResolveOutput, req, public.OutputIntent{})
		checkResolution(t, resolver.ResolveStop, req, uuid.Nil())
		switch scenario {
		case "stop requested":
			if err = turns.Cancel(ctx, key, message, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
				t.Fatal(err)
			}
		case "lost reply":
			if err = resolver.ClaimDispatch(ctx, e); err != nil || check(ctx) != nil {
				t.Fatalf("claim or delivery failed: %v", err)
			}
			requireDenied(t, resolver.ClaimDispatch(ctx, e))
			replace(bound)
			resolver = New(pool, store.New(), turns)
			checkResolution(t, resolver.ResolvePatch, e, intent)
		case "new lease":
			if _, err = turns.Relinquish(ctx, lease, true); err != nil {
				t.Fatal(err)
			}
			next, acquired, acquireErr := turns.Acquire(ctx, key)
			if acquireErr != nil || !acquired {
				t.Fatalf("successor lease: %v", acquireErr)
			}
			worker = store.New().WithLease(next.Token)
			write(func(ctx context.Context, tx db.Tx) error {
				baseline, bErr := worker.GetSessionBaseline(ctx, tx, e.TenantID, e.SessionID)
				if bErr != nil {
					return bErr
				}
				locked, lErr := worker.LockSessionStateMatchingBaseline(ctx, tx, e.TenantID, e.SessionID, baseline)
				if lErr != nil {
					return lErr
				}
				_, claimErr := worker.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
				return claimErr
			})
			requireDenied(t, resolver.ClaimDispatch(ctx, e))
			e.WorkerFence = next.WorkerFence()
			replace(bound)
		case "directory changed":
			changeDirectory(t, pool, worker, e, fence, snapshot)
		}
		requireDenied(t, check(ctx))
	}
	if scenario != "lost reply" {
		checkResolution(t, resolver.ResolvePatch, e, public.PatchIntent{})
	}
	requireDenied(t, resolver.ClaimDispatch(ctx, e))
}

func TestDispatchSlotClaimAndClear(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	st := store.New()
	resolver := New(pool, st, turns)

	ctx := t.Context()
	e, owner, snapshot := startRequest(t)
	key := store.TurnKey{TenantID: e.TenantID, SessionID: e.SessionID}
	message := uuid.NewV7().String()
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: message, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %v, %v", ok, err)
	}
	view, inspectErr := turns.Inspect(ctx, lease.TurnKey)
	if inspectErr != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != message {
		t.Fatalf("inspect opening: %+v, %v", view, inspectErr)
	}
	if _, err = turns.AckAndInspect(ctx, lease, view.Pending[0], -1); err != nil {
		t.Fatal(err)
	}
	worker := st.WithLease(lease.Token)
	e.WorkerFence = lease.WorkerFence()
	startCall := snapshot.State.PendingCalls[0]
	startUnbound := startCall
	startUnbound.WorkspaceID, startUnbound.ExecutionID, startUnbound.DispatchID = "", "", ""
	var fence domain.SessionFence
	write := func(fn func(context.Context, db.Tx) error) {
		t.Helper()
		if writeErr := pool.WithinTenantTx(ctx, e.TenantID, nil, fn); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	write(func(ctx context.Context, tx db.Tx) error {
		session, _, createErr := worker.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			ID: e.SessionID, TenantID: e.TenantID, ActorID: &owner.ActorID, ConversationID: &owner.ConversationID,
		}, []store.CommitInput{{Payload: snapshot.Settings.Payload}})
		if createErr != nil {
			return createErr
		}
		fence = session.Fence()
		_, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence,
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{startUnbound}}}},
		})
		return appendErr
	})
	// Bind and immediately settle spawn_script without claiming; settlement must clear the slot.
	write(func(ctx context.Context, tx db.Tx) error {
		if _, replaceErr := worker.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: startUnbound, NewCall: startCall,
		}); replaceErr != nil {
			return replaceErr
		}
		_, completeErr := worker.CompleteToolCall(ctx, tx, store.CompleteToolCallParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: startCall,
			Result: domain.ToolResult{Output: []byte(`{"phase":"running"}`)},
		})
		return completeErr
	})
	readSlot := func() *string {
		t.Helper()
		tx, beginErr := pool.RawPool().Begin(ctx)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		if _, setErr := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, e.TenantID.String()); setErr != nil {
			t.Fatal(setErr)
		}
		var got *string
		if scanErr := tx.QueryRow(ctx, `SELECT pending_dispatch_source FROM public.agent_sessions WHERE tenant_id = $1 AND id = $2`, e.TenantID, e.SessionID.UUID()).Scan(&got); scanErr != nil {
			t.Fatal(scanErr)
		}
		return got
	}
	if slot := readSlot(); slot != nil {
		t.Fatalf("settling bound start left pending_dispatch_source=%q", *slot)
	}

	// Sequential write_stdin + unbound sibling: claim leaves commit_seq unchanged and keeps recheck valid.
	writeCall := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "w1", Name: "write_stdin", Kind: domain.PendingCallKindWriteStdin,
		Arguments: []byte(`{"execution_id":"` + executionID + `","name":"Confirm prompt","data":"yes\n"}`),
	}
	sibling := writeCall
	sibling.InstanceID, sibling.CallID = domain.NewToolInstanceID(), "w2"
	boundWrite := writeCall
	boundWrite.WorkspaceID, boundWrite.ExecutionID, boundWrite.DispatchID = workspaceID, executionID, uuid.NewV7().String()
	write(func(ctx context.Context, tx db.Tx) error {
		if _, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence,
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{writeCall, sibling}}}},
		}); appendErr != nil {
			return appendErr
		}
		_, replaceErr := worker.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: writeCall, NewCall: boundWrite,
		})
		return replaceErr
	})
	writeReq := e
	writeReq.InstanceID, writeReq.DispatchID = boundWrite.InstanceID, boundWrite.DispatchID
	wantInput := public.InputIntent{ActorID: owner.ActorID, Data: []byte("yes\n")}
	checkInput := checkInputResolution(t, resolver, writeReq, wantInput)
	var before, after store.SessionBaseline
	if err = pool.WithinTenantRead(ctx, e.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		before, readErr = st.GetSessionBaseline(ctx, r, e.TenantID, e.SessionID)
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	if err = resolver.ClaimDispatch(ctx, writeReq.Invocation); err != nil {
		t.Fatalf("claim write_stdin: %v", err)
	}
	if slot := readSlot(); slot != nil {
		t.Fatalf("claim did not clear pending_dispatch_source: %q", *slot)
	}
	if err = pool.WithinTenantRead(ctx, e.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		after, readErr = st.GetSessionBaseline(ctx, r, e.TenantID, e.SessionID)
		return readErr
	}); err != nil || after.CommitSeq != before.CommitSeq {
		t.Fatalf("claim altered commit_seq: before=%d after=%d err=%v", before.CommitSeq, after.CommitSeq, err)
	}
	if err = checkInput(ctx); err != nil {
		t.Fatalf("holder recheck failed after claim: %v", err)
	}
	checkInputResolution(t, resolver, writeReq, wantInput)
	requireDenied(t, resolver.ClaimDispatch(ctx, writeReq.Invocation))

	// Settling bound write_stdin preserves the unbound sibling so it can bind and claim next.
	write(func(ctx context.Context, tx db.Tx) error {
		_, completeErr := worker.CompleteToolCall(ctx, tx, store.CompleteToolCallParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: boundWrite,
			Result: domain.ToolResult{Output: []byte(`{"execution_id":"` + executionID + `","outcome":"ok"}`)},
		})
		return completeErr
	})
	boundSibling := sibling
	boundSibling.WorkspaceID, boundSibling.ExecutionID, boundSibling.DispatchID = workspaceID, executionID, uuid.NewV7().String()
	write(func(ctx context.Context, tx db.Tx) error {
		_, replaceErr := worker.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: sibling, NewCall: boundSibling,
		})
		return replaceErr
	})
	siblingReq := e
	siblingReq.InstanceID, siblingReq.DispatchID = boundSibling.InstanceID, boundSibling.DispatchID
	checkInputResolution(t, resolver, siblingReq, wantInput)
	if err = resolver.ClaimDispatch(ctx, siblingReq.Invocation); err != nil {
		t.Fatalf("claim sibling write_stdin: %v", err)
	}
	requireDenied(t, resolver.ClaimDispatch(ctx, siblingReq.Invocation))

	// stop_execution shares the same one-shot claim and clears when settled unclaimed.
	stopCall := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "s1", Name: "stop_execution", Kind: domain.PendingCallKindStopExecution,
		Arguments: []byte(`{"execution_id":"` + executionID + `","name":"Stop script"}`),
	}
	boundStop := stopCall
	boundStop.WorkspaceID, boundStop.ExecutionID, boundStop.DispatchID = workspaceID, executionID, uuid.NewV7().String()
	write(func(ctx context.Context, tx db.Tx) error {
		if _, completeErr := worker.CompleteToolCall(ctx, tx, store.CompleteToolCallParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: boundSibling,
			Result: domain.ToolResult{Output: []byte(`{"execution_id":"` + executionID + `","outcome":"ok"}`)},
		}); completeErr != nil {
			return completeErr
		}
		if _, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence,
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{stopCall}}}},
		}); appendErr != nil {
			return appendErr
		}
		_, replaceErr := worker.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: e.TenantID, SessionID: e.SessionID, Fence: fence, ExpectedCall: stopCall, NewCall: boundStop,
		})
		return replaceErr
	})
	stopReq := e
	stopReq.InstanceID, stopReq.DispatchID = boundStop.InstanceID, boundStop.DispatchID
	checkStop := checkResolution(t, resolver.ResolveStop, stopReq, owner.ActorID)
	if err = resolver.ClaimDispatch(ctx, stopReq.Invocation); err != nil {
		t.Fatalf("claim stop: %v", err)
	}
	if err = checkStop(ctx); err != nil {
		t.Fatalf("stop recheck failed after claim: %v", err)
	}
	checkResolution(t, resolver.ResolveStop, stopReq, owner.ActorID)
	requireDenied(t, resolver.ClaimDispatch(ctx, stopReq.Invocation))
}

func changeDirectory(t *testing.T, pool db.TenantTransactor, worker *store.Store, inv public.Invocation, fence domain.SessionFence, snapshot store.TurnSnapshotResult) {
	t.Helper()
	settings, ok := snapshot.Settings.Payload.(domain.LlmSettingsSnapshotPayload)
	if !ok {
		t.Fatalf("expected LLM settings snapshot, got %T", snapshot.Settings.Payload)
	}
	settings.Cwd = &domain.WorkspaceCwd{EnvironmentID: inv.WorkspaceID.String(), Path: "other"}
	if err := pool.WithinTenantTx(t.Context(), inv.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, appendErr := worker.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: inv.TenantID, SessionID: inv.SessionID, Fence: fence, Commits: []store.CommitInput{{Payload: settings}},
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
}
