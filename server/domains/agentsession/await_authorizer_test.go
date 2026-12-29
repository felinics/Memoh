package agentsession

import (
	"context"
	"errors"
	"os"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

var awaitAuthorizerCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	Migrate: func(ctx context.Context, cfg db.MigrateConfig) error { return db.MigrateUp(ctx, cfg, migrations.FS) },
})

func TestMain(m *testing.M) { os.Exit(dbtest.RunMain(m, awaitAuthorizerCluster)) }

func TestDefaultAwaitAuthorizerBoundaries(t *testing.T) {
	dbtest.RequirePostgres(t)
	ctx := t.Context()
	pools := awaitAuthorizerCluster.NewDatabase(t).OpenRolePools(t)
	st := store.New()

	tenant, otherTenant := uuid.NewV7(), uuid.NewV7()
	member, otherMember := uuid.NewV7(), uuid.NewV7()

	create := func(tenantID uuid.UUID, actor *uuid.UUID) public.SessionID {
		t.Helper()
		id := public.NewSessionID()
		var conv *uuid.UUID
		if actor != nil {
			conv = new(uuid.NewV7())
		}
		if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			_, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{
				ID: id, TenantID: tenantID, ActorID: actor, ConversationID: conv,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	caller := create(tenant, &member)
	sibling := create(tenant, &member)
	foreign := create(tenant, &otherMember)
	ownerless := create(tenant, nil)
	crossTenant := create(otherTenant, &member)
	revertedCaller := create(tenant, &member)

	seedExecution := func(tenantID uuid.UUID, sessionID public.SessionID, executionID string, withSettings bool) (domain.Session, int64) {
		t.Helper()
		call := domain.PendingToolCall{
			Kind: domain.PendingCallKindStartExecution, Name: "spawn_script", CallID: "start",
			InstanceID: domain.NewToolInstanceID(), WorkspaceID: workspace.NewWorkspaceID().String(),
			ExecutionID: executionID, DispatchID: uuid.NewV7().String(),
			Arguments: []byte(`{"script":"pwd","name":"Run pwd","yield_time_ms":0}`),
		}
		var (
			after       domain.Session
			commitIndex int64
		)
		if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			session, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: sessionID})
			if err != nil {
				return err
			}
			if withSettings {
				if _, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
					TenantID: tenantID, SessionID: sessionID, Fence: session.Fence(),
					Commits: []store.CommitInput{{
						Payload: domain.LlmSettingsSnapshotPayload{
							ProviderID: llm.NewProviderID(),
							Protocol:   llm.ProtocolResponses,
							Model:      "gpt-test",
						},
					}},
				}); err != nil {
					return err
				}
			}
			snapshot := domain.PendingToolsSnapshotPayload{
				Calls: []domain.PendingToolCall{call}, DispatchProof: "proof",
				StartInstanceID: call.InstanceID, StartRevertClock: new(session.RevertClock),
			}
			res, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenantID, SessionID: sessionID, Fence: session.Fence(),
				Commits: []store.CommitInput{{
					SourceEventID: "execution:" + executionID,
					Payload:       snapshot,
				}},
			})
			if err != nil {
				return err
			}
			after, err = st.GetSession(txCtx, tx, tenantID, sessionID)
			if err != nil {
				return err
			}
			commitIndex = res.CommitIndex
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return after, commitIndex
	}

	ownExecution := workspace.NewExecutionID().String()
	siblingExecution := workspace.NewExecutionID().String()
	foreignExecution := workspace.NewExecutionID().String()
	ownerlessExecution := workspace.NewExecutionID().String()
	revertedExecution := workspace.NewExecutionID().String()

	seedExecution(tenant, caller, ownExecution, false)
	seedExecution(tenant, sibling, siblingExecution, false)
	seedExecution(tenant, foreign, foreignExecution, false)
	seedExecution(tenant, ownerless, ownerlessExecution, false)
	revertedSession, revertedCommit := seedExecution(tenant, revertedCaller, revertedExecution, true)
	if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := st.RevertTo(txCtx, tx, store.RevertToParams{
			TenantID:          tenant,
			SessionID:         revertedCaller,
			Fence:             revertedSession.Fence(),
			TargetCommitIndex: revertedCommit,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	authorize := defaultAwaitAuthorizer(pools.Worker, st)
	completed := func(id public.SessionID) eventbuspub.DynamicEventID {
		t.Helper()
		ev, err := eventbuspub.SessionCompleted(id)
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	answered := func(id public.SessionID) eventbuspub.DynamicEventID {
		t.Helper()
		ev, err := eventbuspub.AskAnswered(id, 1)
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	terminal := func(executionID string) eventbuspub.DynamicEventID {
		t.Helper()
		ev, err := eventbuspub.TerminalExited(executionID)
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}

	for _, tc := range []struct {
		name      string
		caller    public.SessionID
		events    []eventbuspub.DynamicEventID
		allowed   bool
		wantField string
	}{
		{"own session completion", caller, []eventbuspub.DynamicEventID{completed(caller)}, true, ""},
		{"own session ask answer", caller, []eventbuspub.DynamicEventID{answered(caller)}, true, ""},
		{"own session execution", caller, []eventbuspub.DynamicEventID{terminal(ownExecution)}, true, ""},
		{"same member sibling session completion", caller, []eventbuspub.DynamicEventID{completed(sibling)}, true, ""},
		{"mixed allowed batch", caller, []eventbuspub.DynamicEventID{
			completed(caller), completed(sibling), answered(caller), terminal(ownExecution),
		}, true, ""},
		{"same member sibling ask answer denied", caller, []eventbuspub.DynamicEventID{answered(sibling)}, false, "events[0]"},
		{"same member sibling execution denied", caller, []eventbuspub.DynamicEventID{terminal(siblingExecution)}, false, "events[0]"},
		{"another member session completion denied", caller, []eventbuspub.DynamicEventID{completed(foreign)}, false, "events[0]"},
		{"another member ask answer denied", caller, []eventbuspub.DynamicEventID{answered(foreign)}, false, "events[0]"},
		{"another member execution denied", caller, []eventbuspub.DynamicEventID{terminal(foreignExecution)}, false, "events[0]"},
		{"same actor different tenant completion denied", caller, []eventbuspub.DynamicEventID{completed(crossTenant)}, false, "events[0]"},
		{"unknown session completion denied", caller, []eventbuspub.DynamicEventID{completed(public.NewSessionID())}, false, "events[0]"},
		{"unknown execution denied", caller, []eventbuspub.DynamicEventID{terminal(workspace.NewExecutionID().String())}, false, "events[0]"},
		{"reverted execution denied", revertedCaller, []eventbuspub.DynamicEventID{terminal(revertedExecution)}, false, "events[0]"},
		{"ownerless target completion denied", caller, []eventbuspub.DynamicEventID{completed(ownerless)}, false, "events[0]"},
		{"ownerless caller own events allowed", ownerless, []eventbuspub.DynamicEventID{
			completed(ownerless), answered(ownerless), terminal(ownerlessExecution),
		}, true, ""},
		{"ownerless caller other session completion denied", ownerless, []eventbuspub.DynamicEventID{completed(caller)}, false, "events[0]"},
		{"missing caller completion denied", public.NewSessionID(), []eventbuspub.DynamicEventID{completed(sibling)}, false, "events[0]"},
		{"missing caller execution denied", public.NewSessionID(), []eventbuspub.DynamicEventID{terminal(ownExecution)}, false, "events[0]"},
		{"preserves unauthorized index after allowed sibling and own terminal", caller, []eventbuspub.DynamicEventID{
			completed(sibling), terminal(ownExecution), answered(sibling),
		}, false, "events[2]"},
		{"preserves unauthorized index for sibling terminal in mixed batch", caller, []eventbuspub.DynamicEventID{
			answered(caller), completed(sibling), terminal(siblingExecution),
		}, false, "events[2]"},
	} {
		err := authorize(ctx, tenant, tc.caller, tc.events)
		if tc.allowed {
			if err != nil {
				t.Errorf("%s: err=%v, want allowed", tc.name, err)
			}
			continue
		}
		ae, ok := errors.AsType[*domain.AwaitValidationError](err)
		if !ok || !errors.Is(err, domain.ErrUnauthorizedAwaitEvent) || ae.Code != domain.AwaitErrCodeEventNotAuthorized || ae.Field != tc.wantField {
			t.Errorf("%s: err=%v, want event_not_authorized at %q", tc.name, err, tc.wantField)
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, tc := range []struct {
		name   string
		events []eventbuspub.DynamicEventID
	}{
		{"canceled cross-session completion", []eventbuspub.DynamicEventID{completed(sibling)}},
		{"canceled own terminal", []eventbuspub.DynamicEventID{terminal(ownExecution)}},
		{"canceled own ask", []eventbuspub.DynamicEventID{answered(caller)}},
	} {
		err := authorize(canceled, tenant, caller, tc.events)
		if !errors.Is(err, context.Canceled) || errors.Is(err, domain.ErrUnauthorizedAwaitEvent) {
			t.Errorf("%s: err=%v, want context.Canceled (not refusal)", tc.name, err)
		}
	}

	// Verify second-query failures after a successful caller lookup propagate as
	// errors rather than being swallowed into authorization refusals.
	for _, tc := range []struct {
		name   string
		events []eventbuspub.DynamicEventID
	}{
		{"second query failure on target completion owner", []eventbuspub.DynamicEventID{completed(sibling)}},
		{"second query failure on terminal execution origin", []eventbuspub.DynamicEventID{terminal(ownExecution)}},
	} {
		err := db.SingleTenantRead(ctx, pools.Worker, tenant, func(rCtx context.Context, r db.Reader) error {
			scope := awaitAuthScope{st: st, r: r, tenantID: tenant, sessionID: caller}
			return scope.checkEvents(rCtx, tc.events)
		})
		if !errors.Is(err, db.ErrSingleQueryReadExceeded) || errors.Is(err, domain.ErrUnauthorizedAwaitEvent) {
			t.Errorf("%s: err=%v, want ErrSingleQueryReadExceeded (not refusal)", tc.name, err)
		}
	}
}
