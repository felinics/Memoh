package sessionoperator

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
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
		{"stopping", true, store.TurnSnapshot{MessageID: id, Stop: &domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}},
		{"internal control", true, store.TurnSnapshot{MessageID: "control:" + id}},
	} {
		session := domain.Session{TurnOpen: tc.open, TurnClock: 1}
		canAppend, err := new(Operator).canAppend(t.Context(), nil, session, tc.live)
		if err != nil || canAppend {
			t.Errorf("%s: canAppend = %v, err = %v", tc.name, canAppend, err)
		}
	}
}

func TestConversationAppendRechecksOwner(t *testing.T) {
	t.Parallel()
	owner, next := uuid.NewV7().String(), uuid.NewV7().String()
	live := store.TurnSnapshot{MessageID: owner, Version: "before", Pending: []store.TurnControl{{MessageID: next}}}
	if got, ok := confirmOwner(live, owner, nil); !ok || len(got.Pending) != 1 || got.Pending[0].MessageID != next || got.Version != live.Version {
		t.Fatalf("a join replaced the queue sampled before the PG read: %+v", got)
	}
	stop := &domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}
	if got, ok := confirmOwner(live, owner, stop); ok || got.Stop != stop || got.MessageID != owner {
		t.Fatalf("missed a stop at the same queue version: %+v", got)
	}
	for _, id := range []string{"", next} {
		if got, ok := confirmOwner(live, id, nil); ok || got.Active() {
			t.Fatalf("published an unconfirmed owner: %+v", got)
		}
	}
}

func TestConversationQueueRefresh(t *testing.T) {
	t.Parallel()
	first, second := store.TurnControl{MessageID: "first"}, store.TurnControl{MessageID: "second"}
	live := store.TurnSnapshot{MessageID: "opening", Pending: []store.TurnControl{first}}
	stopped := store.TurnSnapshot{MessageID: live.MessageID, Stop: &domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}}
	if !needsHistoryRefresh(live, stopped) {
		t.Error("a joined input may have been committed after the history read")
	}
	stopped.Pending = []store.TurnControl{first, second}
	if needsHistoryRefresh(live, stopped) {
		t.Error("appending to the same queue does not invalidate history")
	}
	stopped.MessageID, stopped.Stop = "", nil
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
		session, err = svc.store.GetSession(ctx, tx, tenant, id)
		if err != nil {
			return err
		}
		for owner, want := range map[string]bool{opening: true, control: false} {
			live := store.TurnSnapshot{MessageID: owner, Running: true, Phase: "streaming"}
			got, err := svc.canAppend(ctx, tx, session, live)
			if err != nil || got != want {
				t.Errorf("append C with owner %s after A completed and B joined: got %t, %v; want %t", owner, got, err, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	req := op.ConversationRequest{ConversationID: conversation.String(), CheckMessageIDs: []string{control}}
	page, err := svc.GetConversation(ctx, tenant, actor, req)
	if err != nil || len(page.RecordedMessageIDs) != 0 || !page.State.TurnOpen || page.State.CanAppend ||
		page.State.Settings.ThinkingBudgetTokens != 4096 || len(page.State.Tools) != 1 || page.State.Tools[0].InstanceID != call.InstanceID {
		t.Fatalf("open turn without a queue owner: %+v, %v", page, err)
	}
	want := op.Tool{InstanceID: call.InstanceID, Name: call.Name, ArgumentsJSON: string(call.Arguments)}
	if len(page.Items) != 4 || page.Items[2].Pos == nil || page.Items[2].Content != (op.UserMessage{MessageID: joined, Text: "B"}) ||
		page.Items[3] != (op.Item{Content: want}) {
		t.Fatalf("missing pending tool at the end of the latest page: %+v", page.Items)
	}
	req.Before, req.ExpectedRevertClock = page.Items[2].Pos, &page.State.RevertClock
	older, err := svc.GetConversation(ctx, tenant, actor, req)
	if err != nil || len(older.State.Tools) != 1 || older.State.Tools[0] != page.State.Tools[0] {
		t.Fatalf("older page lost pending state: %+v, %v", older, err)
	}
	if len(older.Items) != 2 || older.Items[0].Pos == nil || older.Items[1].Pos == nil ||
		older.Items[0].Content != (op.UserMessage{MessageID: opening, Text: "A"}) || older.Items[1].Content != op.OutcomeSuccess {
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
		if err = turns.Ack(ctx, lease, opening); err != nil {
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
		owner, stop, err := turns.Target(ctx, key)
		if err != nil || owner != opening || stop == nil || stop.Kind != domain.FailureKindCancelled {
			t.Fatalf("recheck after stop: owner=%q stop=%+v err=%v", owner, stop, err)
		}
		if pending := after.State.Pending; len(pending) != 1 || pending[0].MessageID != next.MessageID {
			t.Errorf("stop projected onto an older queue: %+v", pending)
		}
		// Finish the stopped owner, then its unacknowledged successor, during separate reads.
		for _, target := range []string{opening, next.MessageID} {
			if target != opening {
				var ok bool
				lease, ok, err = turns.Acquire(ctx, key)
				if err != nil || !ok {
					t.Fatalf("acquire successor: %t, %v", ok, err)
				}
			}
			reader.pool = afterPageRead{pool, sync.OnceFunc(func() {
				if _, finishErr := turns.Finish(ctx, lease, target, store.TurnResult{}); finishErr != nil {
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
			if target == next.MessageID {
				successor, ok, acquireErr := turns.Acquire(ctx, key)
				if acquireErr != nil || !ok {
					t.Fatalf("acquire successor: %t, %v", ok, acquireErr)
				}
				lease = successor
			}
			if _, finishErr := turns.Finish(ctx, lease, target, store.TurnResult{}); finishErr != nil {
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
			if joinErr := turns.Join(ctx, lease, next.MessageID); joinErr != nil {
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
			!slices.ContainsFunc(got.Items, func(item op.Item) bool { return item.Content == (op.UserMessage{MessageID: next.MessageID, Text: "C"}) }) {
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
