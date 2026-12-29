package integration_test

import (
	"context"
	"encoding/json/jsontext"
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
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestApplyPatchStopDistinguishesUnsentSibling(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tenant := uuid.NewV7()
	lease, message := openWorkspaceSession(ctx, t, pools.Worker, turns, tenant, uuid.NewV7(), "edit twice", false)
	ackOpeningControl(ctx, t, turns, lease, message)
	owned := st.WithLease(lease.Token)
	first := domain.PendingToolCall{
		Kind: domain.PendingCallKindApplyPatch, Name: "apply_patch", CallID: "first", InstanceID: domain.NewToolInstanceID(),
		Arguments: []byte(`{"name":"Add local file","patch":"*** Begin Patch\n*** Add File: local.txt\n+private marker\n*** End Patch"}`),
	}
	sibling := first
	sibling.CallID, sibling.InstanceID = "second", domain.NewToolInstanceID()
	bound := first
	bound.WorkspaceID, bound.DispatchID = waitWorkspace, uuid.NewV7().String()
	session := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey).Session
	if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := owned.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: lease.SessionID, Fence: session.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{first, sibling}}}},
		})
		if err != nil {
			return err
		}
		_, err = owned.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: tenant, SessionID: lease.SessionID, Fence: session.Fence(), ExpectedCall: first, NewCall: bound,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey)
	calls := before.State.PendingCalls
	if len(calls) != 2 || !calls[0].Equal(bound) || !calls[1].Equal(sibling) {
		t.Fatal("expected one bound patch and one unsent sibling")
	}
	if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := statemachine.StopTx(ctx, tx, owned, before.Session, before.State, domain.StopRequest{
			Failure: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, StopCommandID: message},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey)
	if after.Session.HeadCommitIndex != before.Session.HeadCommitIndex+1 || !after.State.FailureCancelled ||
		len(after.State.PendingCalls) != 0 || len(after.StateGroup) != 4 {
		t.Fatal("stop did not settle both patches and clear pending calls in one group")
	}
	for i, want := range []struct{ status, message string }{
		{"unknown", "Do not retry"},
		{"rejected", "cancelled before dispatch"},
	} {
		completed, ok := after.StateGroup[i].Payload.(domain.CompletedToolPayload)
		if !ok || !domain.ToolCallMatchesPending(completed.Call, calls[i]) {
			t.Fatalf("stop did not settle patch instance %d in order", i)
		}
		requireEmptyPatchResult(t, completed.Result, want.status, want.message)
	}
}

func TestApplyPatchWorkerTakeover(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	resolver := authority.New(pools.App, st, turns)
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	const patch = "*** Begin Patch\n*** Add File: local.txt\n+private marker\n*** End Patch"
	for _, tc := range []struct {
		name    string
		claimed bool
	}{
		{"after binding", false},
		{"after send claim but before settlement", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			lease, message := openWorkspaceSession(ctx, t, pools.Worker, turns, tenant, actor, "edit", false)
			ackOpeningControl(ctx, t, turns, lease, message)
			call := domain.PendingToolCall{
				Kind: domain.PendingCallKindApplyPatch, Name: "apply_patch", CallID: "reused", InstanceID: domain.NewToolInstanceID(),
				Arguments: []byte(fmt.Sprintf(`{"name":"Update file","patch":%q}`, patch)),
			}
			after := appendOriginCall(ctx, t, pools.Worker, lease, call)
			bound := call
			bound.WorkspaceID, bound.DispatchID = waitWorkspace, uuid.NewV7().String()
			session := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey).Session
			if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
				_, err := st.WithLease(lease.Token).ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
					TenantID: tenant, SessionID: lease.SessionID, Fence: session.Fence(), ExpectedCall: call, NewCall: bound,
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			pending := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey).State.PendingCalls
			if len(pending) != 1 || !pending[0].Equal(bound) || pending[0].IsAwaitCall() {
				t.Fatal("patch dispatch changed the invocation or registered a process wait")
			}
			inv := invocationFor(t, lease, bound)
			intent, check, err := resolver.ResolvePatch(ctx, inv)
			if err != nil || intent != (public.PatchIntent{ActorID: actor, Directory: "project", Patch: patch}) || check == nil || check(ctx) != nil {
				t.Fatalf("could not resolve the original actor, directory and patch: %v", err)
			}
			if tc.claimed {
				checkSinglePatchClaim(ctx, t, resolver, authority.New(pools.App, store.New(), turns), inv)
				if err = check(ctx); err != nil {
					t.Fatalf("the claim invalidated the delivery check: %v", err)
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
			assertOriginDenied(ctx, t, resolver.ResolvePatch, inv)
			if check(ctx) == nil || resolver.ClaimDispatch(ctx, inv) == nil {
				t.Fatal("expired lease still authorized patch delivery or dispatch")
			}
			denied := newDeniedConnector(t)
			worker := orphanWorker(ctx, t, pools.Worker, cache, denied)
			job := agentjobs.WakeupJobArgs{TenantID: tenant.String(), SessionID: lease.SessionID.String(), Reason: domain.WakeupReasonHandoff}
			if err = worker.Execute(ctx, job, jobs.ExecMeta{}); err != nil {
				t.Fatal(err)
			}
			result := waitForExecutionResult(ctx, t, pools.Worker, lease.TurnKey, call, changes, after)
			requireEmptyPatchResult(t, result, "unknown", "Do not retry")
			if len(denied.seen) != 0 {
				t.Fatal("replacement worker replayed or inspected the patch")
			}
			var waiting bool
			tx := executionWaitTx(t, pools.Worker, tenant)
			err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.agent_session_execution_waits
				WHERE tenant_id = $1 AND agent_session_id = $2)`, tenant, lease.SessionID.UUID()).Scan(&waiting)
			if err != nil || waiting {
				t.Fatalf("patch recorded an execution wait: %t, %v", waiting, err)
			}
		})
	}
}

func requireEmptyPatchResult(t *testing.T, result domain.ToolResult, status, message string) {
	t.Helper()
	var report struct {
		Changes []jsontext.Value `json:"changes"`
		Status  string           `json:"status"`
		Error   string           `json:"error"`
	}
	if !result.IsError || json.Unmarshal(result.Output, &report, json.RejectUnknownMembers(true)) != nil ||
		report.Status != status || report.Changes == nil || len(report.Changes) != 0 || !strings.Contains(report.Error, message) ||
		strings.Contains(report.Error, "private marker") || strings.Contains(report.Error, "local.txt") {
		t.Fatalf("expected %s without execution or file evidence", status)
	}
}

func checkSinglePatchClaim(ctx context.Context, t *testing.T, first, second *authority.Resolver, inv public.Invocation) {
	t.Helper()
	foreign := inv
	foreign.TenantID = uuid.NewV7()
	assertOriginDenied(ctx, t, first.ResolvePatch, foreign)
	if ae, ok := errors.AsType[*apperr.Error](first.ClaimDispatch(ctx, foreign)); !ok || ae.Kind != apperr.KindPermissionDenied {
		t.Fatal("another tenant could claim the patch dispatch")
	}
	// Independent holders may recheck the same dispatch, but only one may send.
	claims := make(chan error, 2)
	for _, holder := range []*authority.Resolver{first, second} {
		go func() { claims <- holder.ClaimDispatch(ctx, inv) }()
	}
	var accepted int
	for range 2 {
		if err := <-claims; err == nil {
			accepted++
		} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied {
			t.Fatalf("unexpected patch claim failure: %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d claims for one patch", accepted)
	}
}
