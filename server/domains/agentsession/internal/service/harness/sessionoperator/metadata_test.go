package sessionoperator

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type afterPageRead struct {
	db.TenantTransactor
	run func()
}

func TestConversationAppendRequiresAcknowledgedOpenTurn(t *testing.T) {
	t.Parallel()
	id := uuid.NewV4().String()
	queued := store.TurnControl{MessageID: id, Payload: `{"text":"first"}`}
	for _, tc := range []struct {
		name string
		open bool
		live store.TurnSnapshot
	}{
		{"queued", false, store.TurnSnapshot{Pending: []store.TurnControl{queued}}},
		{"committed before ack", true, store.TurnSnapshot{Running: true, Pending: []store.TurnControl{queued}}},
		{"closed before finish", false, store.TurnSnapshot{MessageID: id, Running: true}},
		{"stopping", true, store.TurnSnapshot{MessageID: id, Cancel: &store.TurnCancel{Reason: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}}},
		{"system owner with same ID", true, store.TurnSnapshot{MessageID: id, Scope: store.ScopeSystem}},
		{"internal control", true, store.TurnSnapshot{MessageID: "control:" + id}},
	} {
		session := domain.Session{TurnOpen: tc.open, TurnClock: 1}
		snap := store.TurnSnapshotResult{Session: session, OpeningInput: &domain.CommitRecord{Payload: domain.UserMessagePayload{}}}
		if canAppend(snap, tc.live) {
			t.Errorf("%s: unexpected append permission", tc.name)
		}
	}
}

func TestConversationProjectionAfterInputOrAnswer(t *testing.T) {
	t.Parallel()
	cwd := &domain.WorkspaceCwd{EnvironmentID: workspace.NewWorkspaceID().String(), Path: "."}
	live := store.TurnSnapshot{MessageID: uuid.NewV7().String(), Running: true}
	call := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), Name: "run", Arguments: []byte(`{"script":"private"}`)}
	snap := store.TurnSnapshotResult{
		Session:     domain.Session{TurnOpen: true, TurnClock: 1},
		State:       domain.AgentState{PendingCalls: []domain.PendingToolCall{call}},
		HasSettings: true,
	}
	want := op.Tool{InstanceID: call.InstanceID, Name: call.Name, Title: call.Name, ArgumentsJSON: string(call.Arguments)}
	if got := turnview.VisibleCall(snap.State.PendingCalls[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("interactive pending tool: %+v", got)
	}
	for _, binding := range []*domain.WorkspaceCwd{nil, cwd} {
		snap.Settings.Payload = domain.LlmSettingsSnapshotPayload{Cwd: binding}
		for _, opening := range []domain.CommitPayload{domain.UserMessagePayload{}, domain.AskUserAnsweredPayload{}} {
			snap.OpeningInput = &domain.CommitRecord{Payload: opening}
			state, err := persistedStateFromSnapshot(snap, live)
			if err != nil || !state.TurnOpen || !state.CanAppend ||
				!slices.Equal(state.Tools, []op.ObservedTool{{InstanceID: call.InstanceID, Name: call.Name, Title: call.Name}}) {
				t.Fatalf("opening %T, bound=%t: %+v, %v", opening, binding != nil, state, err)
			}
		}
	}
}

func TestObservedToolRecordsOnlyExposeSummaries(t *testing.T) {
	t.Parallel()
	call := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), Name: "run", Arguments: []byte(`{"script":"private"}`)}
	for _, payload := range []domain.CommitPayload{
		domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}},
		domain.CompletedToolPayload{Call: call.ToolCall(), Result: domain.ToolResult{Output: []byte(`"private result"`), IsError: true}},
	} {
		record := observeRecord(domain.CommitRecord{CommitType: payload.CommitType(), Payload: payload})
		_, completed := payload.(domain.CompletedToolPayload)
		want := op.ObservedTool{InstanceID: call.InstanceID, Name: call.Name, Title: call.Name, IsError: completed}
		if record == nil || record.Message != nil || !slices.Equal(record.Tools, []op.ObservedTool{want}) {
			t.Fatalf("%T: expected only a tool summary, got %+v", payload, record)
		}
	}
}

func TestConversationAppendRechecksOwner(t *testing.T) {
	t.Parallel()
	owner, next := uuid.NewV7().String(), uuid.NewV7().String()
	live := store.TurnSnapshot{MessageID: owner, Version: 5, Pending: []store.TurnControl{{MessageID: next}}}
	if needsHistoryRefresh(live, live) || activeTarget(live) != owner {
		t.Fatalf("stable queue changed: %+v", live)
	}
	stopped := live
	stopped.Cancel = &store.TurnCancel{Reason: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}
	var view op.Observation
	if err := mergeLive(&view, store.TurnKey{}, uuid.NewV7(), stopped, nil); err != nil || view.Phase != "cancelling" || view.ActiveMessageID != owner || view.CanAppend {
		t.Fatalf("missed a stop at the same queue version: %+v, %v", view, err)
	}
	for _, changed := range []store.TurnSnapshot{{}, {MessageID: next}, {MessageID: owner, Scope: store.ScopeSystem, Version: 5, Pending: live.Pending}} {
		if !needsHistoryRefresh(live, changed) {
			t.Fatalf("published an unconfirmed owner: %+v", changed)
		}
	}
}

func TestConversationQueueRefresh(t *testing.T) {
	t.Parallel()
	if !needsHistoryRefresh(store.TurnSnapshot{Version: 2}, store.TurnSnapshot{Version: 4}) {
		t.Error("an entire turn can finish between idle snapshots")
	}
	first, second := store.TurnControl{MessageID: "first"}, store.TurnControl{MessageID: "second"}
	live := store.TurnSnapshot{MessageID: "opening", Pending: []store.TurnControl{first}}
	stopped := store.TurnSnapshot{MessageID: live.MessageID, Cancel: &store.TurnCancel{Reason: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}}
	if !needsHistoryRefresh(live, stopped) {
		t.Error("a joined input may have been committed after the history read")
	}
	stopped.Pending = []store.TurnControl{first, second}
	if needsHistoryRefresh(live, stopped) {
		t.Error("appending to the same queue does not invalidate history")
	}
	if !needsHistoryRefresh(stopped, live) {
		t.Error("a non-head ACK must refresh history even if the first entry is unchanged")
	}
	stopped.MessageID, stopped.Cancel = "", nil
	if !needsHistoryRefresh(live, stopped) {
		t.Error("a successor needs its own history snapshot")
	}
}

func (g afterPageRead) WithinTenantRead(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Reader) error) error {
	if err := db.WithinTenantReadOpts(ctx, g.TenantTransactor, tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, fn); err != nil {
		return err
	}
	g.run()
	return nil
}

func conversationPool(t *testing.T) *db.Pool {
	t.Helper()
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	return cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
}

func TestConversationAppendAfterJoinedInput(t *testing.T) {
	pool := conversationPool(t)
	svc := Operator{store: store.New(), pool: pool}
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	id, idErr := turncontrol.SessionID(tenant, actor, conversation.String())
	if idErr != nil {
		t.Fatal(idErr)
	}
	opening, joined, control := uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolMessages, Model: "messages", ThinkingBudgetTokens: 4096}
	call := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "run", Arguments: []byte(`{}`)}
	message := func(text string) domain.UserMessagePayload {
		return domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: text}}}
	}
	err := pool.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		if _, err := svc.store.CreateSession(ctx, tx, store.CreateSessionParams{TenantID: tenant, ID: id}); err != nil {
			return err
		}
		if err := svc.store.SetConversationOwner(ctx, tx, tenant, actor, conversation, id); err != nil {
			return err
		}
		session, err := svc.store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: id})
		if err != nil {
			return err
		}
		for _, part := range []store.CommitInput{
			{SourceEventID: "control:" + control, Payload: settings},
			{SourceEventID: opening, Payload: message("A")},
			{Payload: domain.CompletedSuccessPayload{}},
			{SourceEventID: joined, Payload: message("B")},
			{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}},
		} {
			if _, err = svc.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: id, Fence: session.Fence(), Commits: []store.CommitInput{part},
			}); err != nil {
				return err
			}
		}
		o := observer{svc: &svc, tenant: tenant, actor: actor}
		for owner, want := range map[string]bool{opening: true, control: false} {
			live := store.TurnSnapshot{MessageID: owner, Running: true, Phase: "streaming"}
			snap, err := svc.store.GetTurnSnapshot(ctx, tx, o.turnSnapshotParams(id, live))
			if err != nil {
				return err
			}
			got, err := persistedStateFromSnapshot(snap, live)
			if err != nil || got.CanAppend != want {
				t.Errorf("append C with owner %s after A completed and B joined: got %t, %v; want %t", owner, got.CanAppend, err, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	req := op.ConversationRequest{ConversationID: conversation.String(), CheckMessageIDs: []string{control}}
	otherActorPAT := patContext(t.Context(), tenant, uuid.NewV7())
	denied, err := svc.GetConversation(otherActorPAT, tenant, actor, req)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	if len(denied.Items) != 0 || len(denied.State.Tools) != 0 || denied.State.CanAppend {
		t.Fatalf("PAT received conversation data: %+v", denied)
	}
	patPage, err := svc.GetConversation(patContext(t.Context(), tenant, actor), tenant, actor, req)
	if err != nil || len(patPage.Items) != 4 {
		t.Fatalf("authorized owner PAT GetConversation failed: %+v, %v", patPage, err)
	}
	page, err := svc.GetConversation(ctx, tenant, actor, req)
	if err != nil || len(page.RecordedMessageIDs) != 0 || !page.State.TurnOpen || page.State.CanAppend ||
		page.State.Settings.ThinkingBudgetTokens != 4096 || len(page.State.Tools) != 1 || page.State.Tools[0].InstanceID != call.InstanceID {
		t.Fatalf("open turn without a queue owner: %+v, %v", page, err)
	}
	want := op.Tool{InstanceID: call.InstanceID, Name: call.Name, Title: call.Name, ArgumentsJSON: string(call.Arguments)}
	if len(page.Items) != 4 || page.Items[2].Pos == nil || !reflect.DeepEqual(page.Items[2].Content, op.UserMessage{MessageID: joined, Text: "B"}) ||
		!reflect.DeepEqual(page.Items[3], op.Item{Content: want}) {
		t.Fatalf("missing pending tool at the end of the latest page: %+v", page.Items)
	}
	req.Before, req.ExpectedRevertClock = page.Items[2].Pos, &page.State.RevertClock
	older, err := svc.GetConversation(ctx, tenant, actor, req)
	if err != nil || len(older.State.Tools) != 1 || older.State.Tools[0] != page.State.Tools[0] {
		t.Fatalf("older page lost pending state: %+v, %v", older, err)
	}
	if len(older.Items) != 2 || older.Items[0].Pos == nil || older.Items[1].Pos == nil ||
		!reflect.DeepEqual(older.Items[0].Content, op.UserMessage{MessageID: opening, Text: "A"}) || older.Items[1].Content != op.OutcomeSuccess {
		t.Fatalf("expected only the opening input and its outcome before the joined input: %+v", older.Items)
	}

	key := store.TurnKey{TenantID: tenant, SessionID: id}
	acknowledge := func(t *testing.T) (*store.TurnStore, store.TurnLease) {
		t.Helper()
		ctx := customerContext(t.Context(), tenant, actor)
		turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
		if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: opening, Payload: `{"text":"A"}`}); err != nil {
			t.Fatal(err)
		}
		lease, ok, err := turns.Acquire(ctx, key)
		if err != nil || !ok {
			t.Fatalf("acquire: %t, %v", ok, err)
		}
		if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, opening), -1); err != nil {
			t.Fatal(err)
		}
		return turns, lease
	}
	t.Run("cancel at the same head", func(t *testing.T) {
		ctx := customerContext(t.Context(), tenant, actor)
		turns, lease := acknowledge(t)
		reader := New(pool, svc.store, turns, nil, nil)
		watch, err := reader.Observer(ctx, tenant, actor)
		if err != nil {
			t.Fatal(err)
		}
		before, err := watch.State(ctx, req.ConversationID)
		if err != nil || before.HistoryHead != page.State.HistoryHead || before.ActiveMessageID != opening || !before.CanAppend {
			t.Fatalf("acknowledged opening: %+v, %v", before, err)
		}
		// The stop never existed without the preceding queued message.
		next := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: before.TurnClock, Payload: `{"text":"C"}`}
		reader.pool = afterPageRead{pool, sync.OnceFunc(func() {
			if _, admitErr := turns.AdmitControl(ctx, key, opening, next); admitErr != nil {
				t.Fatal(admitErr)
			}
			if cancelErr := turns.Cancel(ctx, key, opening, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); cancelErr != nil {
				t.Fatal(cancelErr)
			}
		})}
		after, err := reader.GetConversation(ctx, tenant, actor, op.ConversationRequest{
			ConversationID: req.ConversationID, ExpectedRevertClock: &before.RevertClock, KnownHeadCommitIndex: &before.HeadCommitIndex,
		})
		if err != nil || !after.Unchanged || len(after.Items) != 0 || after.State.HistoryHead != before.HistoryHead ||
			after.State.CanAppend || after.State.Phase != "cancelling" || after.State.ActiveMessageID != opening {
			t.Fatalf("cancelled opening: %+v, %v", after, err)
		}
		view, err := turns.Inspect(ctx, key)
		if err != nil || view.MessageID != opening || view.Cancel == nil || view.Cancel.TargetMessageID != opening ||
			view.Cancel.TargetScope != store.ScopeClient || view.Cancel.Reason.Kind != domain.FailureKindCancelled {
			t.Fatalf("recheck after stop: view=%+v err=%v", view, err)
		}
		if pending := after.State.Pending; len(pending) != 1 || pending[0].MessageID != next.MessageID {
			t.Errorf("stop projected onto an older queue: %+v", pending)
		}
		// Finish the stopped owner, then its unacknowledged successor, during separate reads.
		for _, target := range []string{opening, next.MessageID} {
			entry := store.TurnControl{MessageID: target}
			if target != opening {
				var ok bool
				lease, ok, err = turns.Acquire(ctx, key)
				if err != nil || !ok {
					t.Fatalf("acquire successor: %t, %v", ok, err)
				}
				entry = queuedClient(t, turns, lease, target)
			}
			reader.pool = afterPageRead{pool, sync.OnceFunc(func() {
				if _, finishErr := turns.Finish(ctx, lease, entry, store.TurnResult{}); finishErr != nil {
					t.Fatal(finishErr)
				}
			})}
			got, err := reader.GetConversation(ctx, tenant, actor, req)
			if err != nil || got.State.ActiveMessageID == target || got.State.Phase == "cancelling" || got.State.CanAppend {
				t.Errorf("still showing finished target %s: %+v, %v", target, got.State, err)
			}
			if target == opening && (len(got.State.Pending) != 1 || got.State.Pending[0].MessageID != next.MessageID) {
				t.Errorf("lost queued successor on finish: %+v", got.State)
			}
		}
	})

	t.Run("consecutive handovers are a transient read failure", func(t *testing.T) {
		ctx := customerContext(t.Context(), tenant, actor)
		turns, lease := acknowledge(t)
		next := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: page.State.TurnClock, Payload: `{"text":"C"}`}
		if _, admitErr := turns.AdmitControl(ctx, key, opening, next); admitErr != nil {
			t.Fatal(admitErr)
		}
		reader := New(pool, svc.store, turns, nil, nil)
		target := opening
		reader.pool = afterPageRead{pool, func() {
			entry := store.TurnControl{MessageID: target}
			if target == next.MessageID {
				successor, ok, acquireErr := turns.Acquire(ctx, key)
				if acquireErr != nil || !ok {
					t.Fatalf("acquire successor: %t, %v", ok, acquireErr)
				}
				lease = successor
				view, inspectErr := turns.Inspect(ctx, key)
				if inspectErr != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != target || view.Pending[0].Scope != store.ScopeClient {
					t.Fatalf("unexpected queued successor: %+v, %v", view, inspectErr)
				}
				entry = view.Pending[0]
			}
			if _, finishErr := turns.Finish(ctx, lease, entry, store.TurnResult{}); finishErr != nil {
				t.Fatal(finishErr)
			}
			target = next.MessageID
		}}
		_, readErr := reader.GetConversation(ctx, tenant, actor, req)
		if ae, ok := errors.AsType[*apperr.Error](readErr); !ok || ae.Kind != apperr.KindDependency || !ae.Retryable {
			t.Fatalf("expected retryable read error, got %v", readErr)
		}
		reader.pool = pool
		fresh, readErr := reader.GetConversation(ctx, tenant, actor, req)
		if readErr != nil || fresh.State.ActiveMessageID != "" || len(fresh.State.Pending) != 0 {
			t.Fatalf("stale state after resubscribing: %+v, %v", fresh.State, readErr)
		}
	})

	t.Run("join then stop after the history read", func(t *testing.T) {
		ctx := customerContext(t.Context(), tenant, actor)
		turns, lease := acknowledge(t)
		next := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: page.State.TurnClock, Payload: `{"text":"C"}`}
		if _, admitErr := turns.AdmitControl(ctx, key, opening, next); admitErr != nil {
			t.Fatal(admitErr)
		}
		reader := New(pool, svc.store, turns, nil, nil)
		reader.pool = afterPageRead{pool, sync.OnceFunc(func() {
			if writeErr := pool.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
				_, appendErr := svc.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
					TenantID: tenant, SessionID: id, Fence: domain.SessionFence{TurnClock: page.State.TurnClock, RevertClock: page.State.RevertClock},
					Commits: []store.CommitInput{{SourceEventID: next.MessageID, Payload: message("C")}},
				})
				return appendErr
			}); writeErr != nil {
				t.Fatal(writeErr)
			}
			queued, inspectErr := turns.Inspect(ctx, key)
			if inspectErr != nil || len(queued.Pending) != 1 || queued.Pending[0].MessageID != next.MessageID {
				t.Fatalf("unexpected queue before join: %+v, %v", queued, inspectErr)
			}
			if joinErr := turns.Join(ctx, lease, queued.Pending[0]); joinErr != nil {
				t.Fatal(joinErr)
			}
			if cancelErr := turns.Cancel(ctx, key, opening, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); cancelErr != nil {
				t.Fatal(cancelErr)
			}
		})}
		got, err := reader.GetConversation(ctx, tenant, actor, op.ConversationRequest{
			ConversationID: req.ConversationID, CheckMessageIDs: []string{next.MessageID},
			ExpectedRevertClock: &page.State.RevertClock, KnownHeadCommitIndex: &page.State.HeadCommitIndex,
		})
		if err != nil || got.State.ActiveMessageID != opening || got.State.CanAppend || got.State.Phase != "cancelling" ||
			len(got.State.Pending) != 0 || got.Unchanged || !slices.Equal(got.RecordedMessageIDs, []string{next.MessageID}) ||
			!slices.ContainsFunc(got.Items, func(item op.Item) bool {
				return reflect.DeepEqual(item.Content, op.UserMessage{MessageID: next.MessageID, Text: "C"})
			}) {
			t.Fatalf("lost joined input %s at stop: %+v, %v", next.MessageID, got, err)
		}
	})
}

func TestConversationBudgetFollowsTarget(t *testing.T) {
	t.Parallel()
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolMessages, Model: "messages", ThinkingBudgetTokens: 4096,
	}
	view := observedSettings(settings)
	if view.ThinkingBudgetTokens != 4096 {
		t.Fatalf("missing thinking budget for %s", view.Model)
	}
	settings.ThinkingBudgetTokens = 0
	view = observedSettings(settings)
	if view.ThinkingBudgetTokens != 0 {
		t.Errorf("retained disabled thinking budget: %d", view.ThinkingBudgetTokens)
	}
}
