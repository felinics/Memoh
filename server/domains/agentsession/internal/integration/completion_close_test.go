package integration_test

import (
	"context"
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func seedParentAndChildSessions(
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	tenantID uuid.UUID,
	now time.Time,
) (public.SessionID, public.SessionID) {
	t.Helper()
	parentID, childID, _ := seedParentAndChildWithActor(t, pool, st, tenantID, now)
	return parentID, childID
}

func seedParentAndChildWithActor(
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	tenantID uuid.UUID,
	now time.Time,
) (public.SessionID, public.SessionID, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	parentID := public.NewSessionID()
	childID := public.NewSessionID()
	parentConv := uuid.NewV7()
	childConv := uuid.NewV7()
	actorID := uuid.NewV7()
	if err := pool.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{
			ID: parentID, TenantID: tenantID, ActorID: &actorID, ConversationID: &parentConv, Now: now,
		}); err != nil {
			return err
		}
		_, err := st.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          tenantID,
			ActorID:           actorID,
			ParentSessionID:   parentID,
			RootSessionID:     parentID,
			ChildSessionID:    childID,
			ChildConversation: childConv,
			ChildName:         "child-worker",
			Role:              "worker",
			Prompt:            "run task",
			Settings:          domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "mock"},
			SourceEventID:     "subagent_created:" + childID.String(),
			Now:               now,
		})
		return err
	}); err != nil {
		t.Fatalf("seedParentAndChildSessions: %v", err)
	}
	return parentID, childID, actorID
}

func TestOpenTerminalDefersPublicationUntilCloseAndSupersedesOnFollowUp(t *testing.T) {
	ctx := t.Context()
	_, pools, baseStore := openTestEnv(t)
	enabled := baseStore.WithCompletionIntentsEnabled(true)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	parentID, childID := seedParentAndChildSessions(t, pools.Worker, enabled, tenantID, now)

	// 1. Open turn appends Completed.Success (X) with CloseTurn=false, then follow-up (Y)
	// arrives and ends in Completed.Failure with CloseTurn=true. Only Y may publish.
	var (
		open    domain.Session
		xTermID domain.CommitID
		yTermID domain.CommitID
	)
	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var err error
		open, err = enabled.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now})
		if err != nil {
			return err
		}
		if _, err = enabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "u-x", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "task X"}}}},
			},
		}); err != nil {
			return err
		}
		resX, err := enabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: false, Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "x-done", Payload: domain.CompletedSuccessPayload{}},
			},
		})
		if err != nil {
			return err
		}
		xTermID = resX.Records[0].ID
		if len(resX.CompletionIntents) != 0 {
			t.Fatalf("open terminal X published intents prematurely: %+v", resX.CompletionIntents)
		}
		sessAfterX, err := enabled.GetSession(txCtx, tx, tenantID, childID)
		if err != nil {
			return err
		}
		if sessAfterX.CompletionSeq != 0 || !sessAfterX.CompletionResetPending {
			t.Fatalf("expected seq=0 pending=true after open terminal X, got seq=%d pending=%t", sessAfterX.CompletionSeq, sessAfterX.CompletionResetPending)
		}
		xNotifID, ok := store.SubagentNotificationSourceIDFromCompletion("completion:" + childID.String() + ":0:" + xTermID.String())
		if !ok {
			t.Fatal("failed to derive X notification ID")
		}
		if _, found, findErr := enabled.GetSubagentNotification(txCtx, tx, tenantID, parentID, xNotifID); findErr != nil || found {
			t.Fatalf("open terminal X notified parent prematurely: found=%t err=%v", found, findErr)
		}

		// Follow-up Y supersedes X before turn close.
		if _, err = enabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "u-y", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "follow-up Y"}}}},
			},
		}); err != nil {
			return err
		}
		resY, err := enabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: true, Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "y-fail", Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "Y failed"}},
			},
		})
		if err != nil {
			return err
		}
		yTermID = resY.Records[0].ID
		if len(resY.CompletionIntents) != 1 || resY.CompletionIntents[0].Seq != 1 || resY.CompletionIntents[0].Operation != domain.CompletionOpComplete {
			t.Fatalf("expected single Complete(1) for Y, got %+v", resY.CompletionIntents)
		}
		if _, found, findErr := enabled.GetSubagentNotification(txCtx, tx, tenantID, parentID, xNotifID); findErr != nil || found {
			t.Fatalf("superseded X notification appeared after Y closed: found=%t err=%v", found, findErr)
		}
		yNotifID, ok := store.SubagentNotificationSourceIDFromCompletion("completion:" + childID.String() + ":0:" + yTermID.String())
		if !ok {
			t.Fatal("failed to derive Y notification ID")
		}
		notif, found, err := enabled.GetSubagentNotification(txCtx, tx, tenantID, parentID, yNotifID)
		if err != nil || !found {
			t.Fatalf("missing parent notification for Y: found=%t err=%v", found, err)
		}
		payload, err := domain.UnmarshalCommitPayload(domain.CommitTypeIndexEventSteerSubagentCompleted, notif.Payload)
		if err != nil {
			return err
		}
		comp, ok := payload.(domain.SubagentCompletedPayload)
		if !ok {
			t.Fatalf("unexpected notification payload type %T", payload)
		}
		if comp.Outcome != domain.CompletionOutcomeFailure {
			t.Fatalf("parent saw outcome %q, want failure", comp.Outcome)
		}
		meta, ok := comp.ParseCompletionOccurrenceMeta()
		if !ok || meta.CompletionSourceID != "completion:"+childID.String()+":0:"+yTermID.String() {
			t.Fatalf("unexpected completion occurrence metadata: %+v ok=%t", meta, ok)
		}
		return nil
	}); err != nil {
		t.Fatalf("open terminal supersede test failed: %v", err)
	}
}

func TestFirstCompletionDisabledEventsNotifiesParentAndReconcilesOnReenable(t *testing.T) {
	ctx := t.Context()
	_, pools, disabled := openTestEnv(t)
	enabled := disabled.WithCompletionIntentsEnabled(true)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	parentID, childID := seedParentAndChildSessions(t, pools.Worker, disabled, tenantID, now)

	var termID domain.CommitID
	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, err := disabled.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now})
		if err != nil {
			return err
		}
		if _, err = disabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "u-1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "run offline"}}}},
			},
		}); err != nil {
			return err
		}
		res, err := disabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: true, Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "done-offline", Payload: domain.CompletedSuccessPayload{}},
			},
		})
		if err != nil {
			return err
		}
		termID = res.Records[0].ID
		if len(res.CompletionIntents) != 0 {
			t.Fatalf("disabled store emitted intents: %+v", res.CompletionIntents)
		}
		notifID, _ := store.SubagentNotificationSourceIDFromCompletion("completion:" + childID.String() + ":0:" + termID.String())
		if _, found, findErr := disabled.GetSubagentNotification(txCtx, tx, tenantID, parentID, notifID); findErr != nil || !found {
			t.Fatalf("disabled events DB must still notify parent on close: found=%t err=%v", found, findErr)
		}
		// Delete parent notification to prove re-enable reconciliation does not recreate history.
		if delErr := disabled.DeleteSubagentNotification(txCtx, tx, tenantID, parentID, notifID); delErr != nil {
			return delErr
		}
		seq, reconciled, err := enabled.ReconcilePendingCompletionReset(txCtx, tx, tenantID, childID, now)
		if err != nil || seq != 1 || !reconciled {
			t.Fatalf("ReconcilePendingCompletionReset = (seq=%d, reconciled=%t, err=%v), want (1, true, nil)", seq, reconciled, err)
		}
		if _, found, err := enabled.GetSubagentNotification(txCtx, tx, tenantID, parentID, notifID); err != nil || found {
			t.Fatalf("reconcile recreated deleted parent notification: found=%t err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("offline first completion test failed: %v", err)
	}
}

func TestFirstCompletionReopenParkRevertRestoresPendingReset(t *testing.T) {
	ctx := t.Context()
	_, pools, disabled := openTestEnv(t)
	enabled := disabled.WithCompletionIntentsEnabled(true)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	parentID, childID := seedParentAndChildSessions(t, pools.Worker, disabled, tenantID, now)

	var (
		termX     domain.CommitID
		xCommitAt int64
		notifX    string
	)
	// 1. First completion while events database is disabled leaves seq=0 and pending=true.
	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, err := disabled.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now})
		if err != nil {
			return err
		}
		if _, err = disabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "u-x", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "first task"}}}},
			},
		}); err != nil {
			return err
		}
		res, err := disabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: true, Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "done-x", Payload: domain.CompletedSuccessPayload{}},
			},
		})
		if err != nil {
			return err
		}
		termX = res.Records[0].ID
		xCommitAt = res.Records[0].CommitIndex
		notifX, _ = store.SubagentNotificationSourceIDFromCompletion(fmt.Sprintf("completion:%s:0:%s", childID.String(), termX.String()))
		sess, err := disabled.GetSession(txCtx, tx, tenantID, childID)
		if err != nil {
			return err
		}
		if sess.TurnOpen || sess.CompletionSeq != 0 || !sess.CompletionResetPending {
			t.Fatalf("after offline first completion: %+v, want closed seq=0 pending=true", sess)
		}
		if _, found, findErr := disabled.GetSubagentNotification(txCtx, tx, tenantID, parentID, notifX); findErr != nil || !found {
			t.Fatalf("missing parent notification %q: found=%t err=%v", notifX, found, findErr)
		}

		// 2. New input Y clears pending reset and parks the child with TurnOpen=false.
		reopened, err := disabled.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now.Add(time.Second)})
		if err != nil {
			return err
		}
		if _, err = disabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: reopened.Fence(), Now: now.Add(time.Second),
			Commits: []store.CommitInput{
				{SourceEventID: "u-y", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "follow-up Y"}}}},
			},
		}); err != nil {
			return err
		}
		timer := domain.PendingToolCall{
			InstanceID: domain.NewToolInstanceID(),
			CallID:     "timer",
			Name:       domain.AwaitEventToolName,
			Kind:       domain.PendingCallKindAwaitEvent,
			TimeoutAt:  new(now.Add(time.Hour)),
			Arguments:  []byte(`{"message":"park","timeout":3600}`),
		}
		if _, err = disabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: reopened.Fence(), CloseTurn: true, Now: now.Add(time.Second),
			Commits: []store.CommitInput{
				{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{timer}}},
			},
		}); err != nil {
			return err
		}
		parked, err := disabled.GetSession(txCtx, tx, tenantID, childID)
		if err != nil {
			return err
		}
		if parked.TurnOpen || parked.CompletionSeq != 0 || parked.CompletionResetPending {
			t.Fatalf("after reopen and park: %+v, want closed seq=0 pending=false", parked)
		}

		// 3. Reverting back to X must restore CompletionResetPending=true even with seq=0.
		reverted, err := disabled.RevertTo(txCtx, tx, store.RevertToParams{
			TenantID:          tenantID,
			SessionID:         childID,
			Fence:             parked.Fence(),
			TargetCommitIndex: xCommitAt,
			AllowClosedTurn:   true,
			Now:               now.Add(2 * time.Second),
		})
		if err != nil {
			return err
		}
		if reverted.TurnOpen || reverted.RevertClock != 1 || reverted.CompletionSeq != 0 || !reverted.CompletionResetPending {
			t.Fatalf("after revert to X: %+v, want closed rev=1 seq=0 pending=true", reverted)
		}

		// 4. Re-enabling events DB reconciles Complete(1) without duplicating parent completion notifications.
		seq, reconciled, err := enabled.ReconcilePendingCompletionReset(txCtx, tx, tenantID, childID, now.Add(3*time.Second))
		if err != nil || seq != 1 || !reconciled {
			t.Fatalf("ReconcilePendingCompletionReset = (seq=%d, reconciled=%t, err=%v), want (1, true, nil)", seq, reconciled, err)
		}
		intent, found, err := enabled.GetEarliestCompletionIntent(txCtx, tx, tenantID, childID)
		wantSrc := fmt.Sprintf("completion:%s:1:%s", childID.String(), termX.String())
		if err != nil || !found || intent.Seq != 1 || intent.Operation != domain.CompletionOpComplete || intent.SourceEventID != wantSrc {
			t.Fatalf("reconciled intent = (%+v, found=%t, err=%v), want Complete(1) %q", intent, found, err, wantSrc)
		}
		rev1Notif, _ := store.SubagentNotificationSourceIDFromCompletion(wantSrc)
		if _, found, findErr := enabled.GetSubagentNotification(txCtx, tx, tenantID, parentID, rev1Notif); findErr != nil || found {
			t.Fatalf("reconcile created unexpected revision-1 parent notification %q: found=%t err=%v", rev1Notif, found, findErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("offline first completion revert test failed: %v", err)
	}
	var count int
	if err := withRawTenantTx(ctx, pools.Worker, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.agent_session_subagent_notifications
			WHERE child_session_id = $1 AND kind = $2`, childID.UUID(), string(domain.SubagentNotificationKindCompleted)).Scan(&count)
	}); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("subagent_completed notification count = %d, want 1", count)
	}
}

func TestWatchdogLeavesPendingCompletionOpenAndFailExecutionWaitClosesAtNewHead(t *testing.T) {
	ctx := t.Context()
	_, pools, baseStore := openTestEnv(t)
	enabled := baseStore.WithCompletionIntentsEnabled(true)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	parentID, childID, actorID := seedParentAndChildWithActor(t, pools.Worker, enabled, tenantID, now)

	// 1. Open turn with deferred Completed.Success must NOT be closed by watchdog.
	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, err := enabled.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now})
		if err != nil {
			return err
		}
		if _, err = enabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: false, Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "pending-done", Payload: domain.CompletedSuccessPayload{}},
			},
		}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenantID, SessionID: childID}
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, now)
	woken := 0
	wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(_ context.Context, _ domain.WakeupRequest) error {
		woken++
		return nil
	}, watchdog.Config{Now: func() time.Time { return now }})
	rep, err := wd.Sweep(ctx)
	if err != nil || rep.Woken != 1 || woken != 1 {
		t.Fatalf("watchdog sweep = (%+v, woken=%d, err=%v), want 1 wake", rep, woken, err)
	}
	// The initial child settings occupy clock one; BeginTurn opens clock two.
	checkRecoveryHead(t, pools.Worker, enabled, key, 2, 2, true)

	// 2. Execution wait failure closing the last pending call must settle and notify parent at new head.
	waitChild := public.NewSessionID()
	waitConv := uuid.NewV7()
	waitCall := orphanCall(now.Add(time.Minute))
	waitCall.AwaitMeta = store.ExecutionWaitAnchor(uuid.NewV7().String())
	var locked store.LockedSession
	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := enabled.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          tenantID,
			ActorID:           actorID,
			ParentSessionID:   parentID,
			RootSessionID:     parentID,
			ChildSessionID:    waitChild,
			ChildConversation: waitConv,
			ChildName:         "wait-child",
			Role:              "worker",
			Prompt:            "wait task",
			Settings:          domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "mock"},
			SourceEventID:     "subagent_created:" + waitChild.String(),
			Now:               now,
		}); err != nil {
			return err
		}
		open, err := enabled.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: waitChild, Now: now})
		if err != nil {
			return err
		}
		if _, err = enabled.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: waitChild, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{waitCall}}},
			},
		}); err != nil {
			return err
		}
		locked, err = enabled.LockTurnState(txCtx, tx, store.StopTurnParams{TenantID: tenantID, SessionID: waitChild, Fence: open.Fence()})
		if err != nil {
			return err
		}
		_, _, err = agentcore.RecoverExecutionWaitTx(txCtx, tx, enabled, locked, waitCall)
		return err
	}); err != nil {
		t.Fatalf("RecoverExecutionWaitTx failed: %v", err)
	}
	if err := pools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		sess, err := enabled.GetSession(rCtx, r, tenantID, waitChild)
		if err != nil {
			return err
		}
		if sess.TurnOpen || sess.CompletionSeq != 1 || sess.CompletionResetPending {
			t.Fatalf("expected closed turn with Complete(1), got %+v", sess)
		}
		intent, found, err := enabled.GetEarliestCompletionIntent(rCtx, r, tenantID, waitChild)
		if err != nil || !found || intent.Operation != domain.CompletionOpComplete {
			t.Fatalf("missing failure intent: %+v, %v", intent, err)
		}
		id, ok := store.SubagentNotificationSourceIDFromCompletion(intent.SourceEventID)
		if !ok {
			t.Fatal("invalid completion source")
		}
		note, found, err := enabled.GetSubagentNotification(rCtx, r, tenantID, parentID, id)
		if err != nil || !found || note.ChildSessionID != waitChild {
			t.Fatalf("missing matching parent notification: %+v, %v", note, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
