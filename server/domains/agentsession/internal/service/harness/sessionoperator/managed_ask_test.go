package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestManagedAskStatusWindow(t *testing.T) {
	t.Parallel()
	sessionID := public.NewSessionID()
	entries := make([]domain.AskUserEntry, 35)
	for i := range entries {
		entries[i] = domain.AskUserEntry{
			AskID: int64(35 - i), Status: domain.AskUserStatusPending,
			Source: domain.AskUserSourceBuiltin, DeliveryMode: domain.AskUserDeliverySteerTurn,
		}
	}
	entries[0].Status = domain.AskUserStatusAnswered
	entries[1].Source = domain.AskUserSourceACPNative
	entries[2].DeliveryMode = domain.AskUserDeliverySynchronousCLI
	first, err := managedAskPage(sessionID, entries, 7, 0, 0)
	if err != nil || first.RevertClock != 7 || first.NextAfter != 32 || len(first.Items) != 32 || entries[0].AskID != 35 {
		t.Fatalf("first page or snapshot order: %+v, %v", first, err)
	}
	for i, item := range first.Items {
		wantEv, _ := eventbuspub.AskAnsweredAt(sessionID, 7, int64(i+1))
		if item.AskID != int64(i+1) || item.Status != "pending" || item.ResolvedEventID != wantEv.String() {
			t.Fatalf("item %d: %+v", i, item)
		}
	}
	last, err := managedAskPage(sessionID, entries, 7, 0, first.NextAfter)
	wantEv35, _ := eventbuspub.AskAnsweredAt(sessionID, 7, 35)
	want := []op.ManagedAskItem{{AskID: 35, Status: "answered", ResolvedEventID: wantEv35.String()}}
	if err != nil || last.NextAfter != 0 || !slices.Equal(last.Items, want) {
		t.Fatalf("last page: %+v, %v", last, err)
	}
	for _, id := range []int64{33, 34, 36} {
		if got, readErr := managedAskPage(sessionID, entries, 7, id, 0); readErr == nil || len(got.Items) != 0 {
			t.Fatalf("exposed unavailable form %d", id)
		}
	}
}

func TestManagedAskProjectsFormAndRedactsSecretAnswers(t *testing.T) {
	t.Parallel()
	form := op.AskForm{Questions: []op.AskQuestion{
		{ID: "pub", Question: "Public?"},
		{ID: "sec", Question: "Secret?", IsSecret: true},
		{ID: "skip", Question: "Skip secret?", IsSecret: true},
	}}
	qRaw, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	ans := op.AskResponse{Answers: map[string]op.QuestionAnswer{
		"pub":  {UserNote: new("visible-answer")},
		"sec":  {UserNote: new("top-secret-value")},
		"skip": {Skipped: true},
	}}
	aRaw, err := json.Marshal(ans)
	if err != nil {
		t.Fatal(err)
	}
	entries := []domain.AskUserEntry{{
		AskID: 1, Status: domain.AskUserStatusAnswered,
		Source: domain.AskUserSourceBuiltin, DeliveryMode: domain.AskUserDeliverySteerTurn,
		Questions: qRaw,
		Answer:    &domain.AskUserAnswer{Response: aRaw, AnsweredAt: time.Now().UTC(), ResolvedEpoch: 0},
	}}
	sessionID := public.NewSessionID()
	got, err := managedAskPage(sessionID, entries, 2, 1, 0)
	if err != nil || len(got.Items) != 1 || got.Items[0].Form == nil || got.Items[0].Response == nil {
		t.Fatalf("expected projected form and response: %+v, %v", got, err)
	}
	wantAnsweredEv, _ := eventbuspub.AskAnsweredAt(sessionID, 0, 1)
	if got.Items[0].ResolvedEventID != wantAnsweredEv.String() {
		t.Fatalf("answered item resolved_event_id = %q, want %q (resolved epoch 0)", got.Items[0].ResolvedEventID, wantAnsweredEv.String())
	}
	resp := got.Items[0].Response.Answers
	if resp["pub"].UserNote == nil || *resp["pub"].UserNote != "visible-answer" {
		t.Fatalf("public answer lost: %+v", resp["pub"])
	}
	if resp["sec"].UserNote != nil || len(resp["sec"].Answers) != 0 || resp["sec"].Skipped {
		t.Fatalf("secret answer was not redacted: %+v", resp["sec"])
	}
	if !resp["skip"].Skipped {
		t.Fatalf("skipped secret flag lost: %+v", resp["skip"])
	}
}

func TestManagedAskBudgetsLeaveTimeForConfirmationAndDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, remaining := range []time.Duration{80 * time.Millisecond, 5 * time.Second, time.Minute} {
			ctx, cancel := context.WithTimeout(t.Context(), remaining)
			wait, confirm := managedAskDeadlines(ctx)
			cancel()
			if !wait.After(time.Now()) || !wait.Before(confirm) || !confirm.Before(time.Now().Add(min(remaining, 5*time.Second))) {
				t.Fatalf("remaining=%v wait=%v confirm=%v", remaining, time.Until(wait), time.Until(confirm))
			}
		}
	})
}

func TestManagedAskRejectsInvalidScopeAndActionsBeforeStorage(t *testing.T) {
	t.Parallel()
	caller := op.ManagedAskCaller{
		TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), SessionID: public.NewSessionID().String(),
		WorkspaceID: workspace.NewWorkspaceID().String(), ExecutionID: workspace.NewExecutionID().String(),
	}
	var svc *Operator
	_ = apperrtest.RequireCode(t, svc.CheckManagedAsk(t.Context(), caller), public.CodeStoreFailed)
	for _, mutate := range []func(*op.ManagedAskCaller){
		func(c *op.ManagedAskCaller) { c.ActorID = uuid.Nil() },
		func(c *op.ManagedAskCaller) { c.TenantID = uuid.Nil() },
		func(c *op.ManagedAskCaller) { c.SessionID = uuid.NewV7().String() },
		func(c *op.ManagedAskCaller) { c.ExecutionID = c.WorkspaceID },
		func(c *op.ManagedAskCaller) { c.WorkspaceID = c.ExecutionID },
	} {
		bad := caller
		mutate(&bad)
		_ = apperrtest.RequireCode(t, svc.CheckManagedAsk(t.Context(), bad), authctx.CodeForbidden)
	}
	for _, req := range []op.ManagedAskRequest{
		{Action: "answer", AskID: 1},
		{Action: "get"},
		{Action: "get", AskID: 1, After: 1},
		{Action: "list", After: -1},
		{Action: "list", AskID: 1},
		{Action: "create", MessageID: uuid.NewV7().String()},
		{Action: "create", Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Ask?"}}}},
	} {
		_, err := svc.ManagedAsk(t.Context(), caller, req)
		_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	}
}

func TestManagedAskNeedsTheOriginalDurableCreation(t *testing.T) {
	t.Parallel()
	pool := conversationPool(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	wakes := 0
	svc := New(pool, store.New(), turns, func(context.Context, domain.WakeupRequest) error {
		wakes++
		return errors.New("wakeup delivery unknown")
	}, nil).WithCursorSealer(paginationtest.NewSealer())
	execution := workspace.NewExecutionID()
	caller := op.ManagedAskCaller{
		TenantID: uuid.NewV7(), ActorID: uuid.NewV7(),
		WorkspaceID: workspace.NewWorkspaceID().String(), ExecutionID: execution.String(),
	}
	conversation := uuid.NewV7()
	id, err := turncontrol.SessionID(caller.TenantID, caller.ActorID, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	caller.SessionID = id.String()
	req := op.ManagedAskRequest{
		Action: "create", MessageID: uuid.NewV7().String(),
		Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Which?"}}},
	}
	err = pool.WithinTenantTx(t.Context(), caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return seedManagedAsks(ctx, tx, caller, id, conversation, req)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.CheckManagedAsk(t.Context(), caller); err != nil {
		t.Fatal(err)
	}
	// ToolService authenticates this execution, not the customer who started it.
	tool := authctxtest.Machine(execution.UUID(), caller.TenantID, authctx.CredentialMachine, workspace.PermTool)
	tool.CredentialID = "tool:" + caller.ExecutionID
	t.Run("managed commands remain bound to the originating conversation", func(t *testing.T) {
		checkManagedCommandScope(authctx.WithContext(t.Context(), tool), t, svc, caller, conversation)
	})
	for _, mutate := range []func(*op.ManagedAskCaller){
		func(c *op.ManagedAskCaller) { c.ActorID = uuid.NewV7() },
		func(c *op.ManagedAskCaller) { c.TenantID = uuid.NewV7() },
		func(c *op.ManagedAskCaller) { c.SessionID = public.NewSessionID().String() },
		func(c *op.ManagedAskCaller) { c.WorkspaceID = workspace.NewWorkspaceID().String() },
		func(c *op.ManagedAskCaller) { c.ExecutionID = workspace.NewExecutionID().String() },
	} {
		bad := caller
		mutate(&bad)
		_, denied := svc.ManagedAsk(t.Context(), bad, req)
		_ = apperrtest.RequireCode(t, denied, authctx.CodeForbidden)
	}
	// No Redis receipt exists. A later identical form must not supply the ID.
	got, err := svc.ManagedAsk(t.Context(), caller, req)
	if err != nil || len(got.Items) != 1 || got.Items[0].AskID != 1 || got.Items[0].Status != "pending" ||
		got.Items[0].Form == nil || len(got.Items[0].Form.Questions) != 1 || wakes != 0 {
		t.Fatalf("durable retry: %+v, %v, wakes=%d", got, err, wakes)
	}
	t.Run("lost wakeup reply after commit", func(t *testing.T) {
		fresh := req
		fresh.MessageID = uuid.NewV7().String()
		key := store.TurnKey{TenantID: caller.TenantID, SessionID: id}
		var (
			lease  store.TurnLease
			head   store.TurnControl
			before domain.Session
		)
		deliveries := 0
		operator := New(pool, store.New(), turns, func(ctx context.Context, wake domain.WakeupRequest) error {
			deliveries++
			if deliveries != 1 || wake.TenantID != key.TenantID || wake.SessionID != id || wake.Reason != domain.WakeupReasonSteer {
				t.Fatal("unexpected wakeup")
			}
			acquired, ok, acquireErr := turns.Acquire(ctx, key)
			if acquireErr != nil || !ok {
				t.Fatalf("acquire: %t, %v", ok, acquireErr)
			}
			lease = acquired
			view, sealed, sealErr := turns.SealStandaloneWrite(ctx, lease)
			if sealErr != nil || !sealed || view.MessageID != "" || len(view.Pending) != 1 || view.Pending[0].MessageID != fresh.MessageID {
				t.Fatalf("expected the new command alone at the queue head: %v", sealErr)
			}
			head = view.Pending[0]
			in, system, decodeErr := turncontrol.DecodeTurnControl(head)
			if decodeErr != nil || system || in.Command == nil || in.Command.Kind != turncontrol.CommandCreateAsk {
				t.Fatal("expected a queued form creation")
			}
			st := store.New().WithLease(lease.Token)
			writeErr := pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
				baseline, readErr := st.GetSessionBaseline(ctx, tx, key.TenantID, id)
				if readErr != nil {
					return readErr
				}
				locked, lockErr := st.LockSessionMatchingBaseline(ctx, tx, key.TenantID, id, baseline)
				if lockErr != nil {
					return lockErr
				}
				current, claimErr := st.ClaimSessionLeaseLocked(ctx, tx, locked)
				if claimErr != nil {
					return claimErr
				}
				before = current
				return st.CreateAskLocked(ctx, tx, current, head.MessageID, in.Command.CreateAsk)
			})
			if writeErr != nil {
				t.Fatal(writeErr)
			}
			// Lose the wakeup reply and withhold the Redis settlement until after both reads.
			return errors.New("wakeup reply lost after commit")
		}, nil)
		toolCtx := authctx.WithContext(t.Context(), tool)
		direct, directErr := operator.SubmitControl(toolCtx, op.Submission{
			TenantID: caller.TenantID, ActorID: caller.ActorID, ConversationID: conversation.String(),
			MessageID: fresh.MessageID, Action: &op.CreateAskCommand{Form: fresh.Form},
		})
		_ = apperrtest.RequireError(t, directErr, apperr.KindPermissionDenied, authctx.CodeForbidden)
		if direct != (op.Admission{}) || deliveries != 0 {
			t.Fatal("the tool credential admitted a customer control")
		}
		for attempt := range 2 {
			result, submitErr := operator.ManagedAsk(toolCtx, caller, fresh)
			if submitErr != nil || deliveries != 1 || result.RevertClock != before.RevertClock ||
				len(result.Items) != 1 || result.Items[0].AskID != 3 || result.Items[0].Status != "pending" || result.Items[0].Form == nil {
				t.Fatalf("attempt %d: %+v, %v, wakes=%d", attempt, result, submitErr, deliveries)
			}
		}
		readErr := pool.WithinTenantRead(t.Context(), key.TenantID, func(ctx context.Context, r db.Reader) error {
			after, loadErr := operator.store.GetSession(ctx, r, key.TenantID, id)
			if loadErr != nil {
				return loadErr
			}
			if after.TurnOpen || after.TurnClock != before.TurnClock || after.MainTrackCommitIndex != before.MainTrackCommitIndex ||
				after.HeadCommitIndex != before.HeadCommitIndex+1 {
				return errors.New("creation must append only one snapshot without opening a turn")
			}
			usage, usageErr := operator.store.SumConversationUsage(ctx, r, key.TenantID, id, before.HeadCommitIndex, after.HeadCommitIndex)
			if usageErr == nil && usage.RequestCount != 0 {
				return errors.New("creation triggered inference")
			}
			return usageErr
		})
		if readErr != nil {
			t.Fatal(readErr)
		}
		if more, finishErr := turns.Finish(t.Context(), lease, head, store.TurnResult{RevertClock: before.RevertClock}); finishErr != nil || more {
			t.Fatalf("unexpected queued work after retry: more=%t, %v", more, finishErr)
		}
	})
	req.Form.Questions[0].Question = "Different?"
	_, err = svc.ManagedAsk(t.Context(), caller, req)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	req.MessageID = uuid.NewV7().String()
	got, err = svc.ManagedAsk(t.Context(), caller, req)
	failure := apperrtest.RequireError(t, err, apperr.KindDependency, op.CodeManagedAskOutcomeUnknown)
	if len(got.Items) != 0 || wakes != 1 || failure.Retryable || len(failure.Fields) != 0 {
		t.Fatal("unconfirmed admission returned evidence or was replayed")
	}
}

func TestManagedAskWaitUnblocksWhenAnswered(t *testing.T) {
	t.Parallel()
	pool := conversationPool(t)
	rc := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(rc)
	svc := New(pool, store.New(), turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil)
	execution := workspace.NewExecutionID()
	caller := op.ManagedAskCaller{
		TenantID: uuid.NewV7(), ActorID: uuid.NewV7(),
		WorkspaceID: workspace.NewWorkspaceID().String(), ExecutionID: execution.String(),
	}
	conversation := uuid.NewV7()
	id, err := turncontrol.SessionID(caller.TenantID, caller.ActorID, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	caller.SessionID = id.String()
	form := op.AskForm{Questions: []op.AskQuestion{
		{ID: "pub", Question: "Name?"},
		{ID: "sec", Question: "Token?", IsSecret: true},
	}}
	seedReq := op.ManagedAskRequest{Action: "create", MessageID: uuid.NewV7().String(), Form: form}
	err = pool.WithinTenantTx(t.Context(), caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return seedManagedAsks(ctx, tx, caller, id, conversation, seedReq)
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct {
		res op.ManagedAskResult
		err error
	}, 1)
	go func() {
		res, waitErr := svc.ManagedAsk(t.Context(), caller, op.ManagedAskRequest{Action: "wait", AskID: 1})
		done <- struct {
			res op.ManagedAskResult
			err error
		}{res, waitErr}
	}()

	time.Sleep(50 * time.Millisecond)
	answerCmd := &op.AnswerCommand{
		AskID: 1, ExpectedRevertClock: 0, ExpectedTurnClock: 1,
		Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
			"pub": {UserNote: new("alice")},
			"sec": {UserNote: new("secret-tok")},
		}},
	}
	err = pool.WithinTenantTx(t.Context(), caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		st := store.New().WithLease(uuid.NewV7().String())
		baseline, readErr := st.GetSessionBaseline(ctx, tx, caller.TenantID, id)
		if readErr != nil {
			return readErr
		}
		locked, lockErr := st.LockSessionMatchingBaseline(ctx, tx, caller.TenantID, id, baseline)
		if lockErr != nil {
			return lockErr
		}
		current, claimErr := st.ClaimSessionLeaseLocked(ctx, tx, locked)
		if claimErr != nil {
			return claimErr
		}
		commits, buildErr := st.AnswerCommits(ctx, tx, current, uuid.NewV7().String(), answerCmd)
		if buildErr != nil {
			return buildErr
		}
		_, appendErr := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: caller.TenantID, SessionID: id, Fence: current.Fence(), AllowClosedTurn: true, Commits: commits,
		})
		return appendErr
	})
	if err != nil {
		t.Fatal(err)
	}
	stateKey, err := turns.StateKey(store.TurnKey{TenantID: caller.TenantID, SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if pubErr := rc.Publish(t.Context(), stateKey+":state", "1"); pubErr != nil {
		t.Fatal(pubErr)
	}

	select {
	case out := <-done:
		if out.err != nil || len(out.res.Items) != 1 || out.res.Items[0].Status != "answered" || out.res.Items[0].Response == nil {
			t.Fatalf("wait failed: %+v, %v", out.res, out.err)
		}
		ans := out.res.Items[0].Response.Answers
		if ans["pub"].UserNote == nil || *ans["pub"].UserNote != "alice" || ans["sec"].UserNote != nil {
			t.Fatalf("unexpected wait answers: %+v", ans)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waitManagedAsk timed out waiting for answer")
	}
}

func seedManagedAsks(ctx context.Context, tx db.Tx, caller op.ManagedAskCaller, id public.SessionID, conversation uuid.UUID, req op.ManagedAskRequest) error {
	st := store.New().WithLease(uuid.NewV7().String())
	tenant := caller.TenantID
	current, err := seedManagedOrigin(ctx, tx, st, caller, id, conversation, domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "model",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: caller.WorkspaceID, Path: "."},
	})
	if err != nil {
		return err
	}
	for _, message := range []string{req.MessageID, uuid.NewV7().String()} {
		current, err = st.GetSession(ctx, tx, tenant, id)
		if err != nil {
			return err
		}
		if err = st.CreateAskLocked(ctx, tx, current, message, &op.CreateAskCommand{Form: req.Form}); err != nil {
			return err
		}
	}
	_, err = st.StopTurn(ctx, tx, store.StopTurnParams{TenantID: tenant, SessionID: id, Fence: current.Fence()})
	return err
}

// seedManagedOrigin leaves an open turn whose stored dispatch proves that it started the caller's execution.
func seedManagedOrigin(
	ctx context.Context, tx db.Tx, st *store.Store, caller op.ManagedAskCaller,
	id public.SessionID, conversation uuid.UUID, settings domain.LlmSettingsSnapshotPayload,
) (domain.Session, error) {
	start := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "start", Name: "spawn_script",
		Kind: domain.PendingCallKindStartExecution, Arguments: []byte(`{"script":"pwd","yield_time_ms":0}`),
	}
	current, _, err := st.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
		ID: id, TenantID: caller.TenantID, ActorID: &caller.ActorID, ConversationID: &conversation,
	}, []store.CommitInput{{Payload: settings}, {Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{start}}}})
	if err != nil {
		return domain.Session{}, err
	}
	bound := start
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = caller.WorkspaceID, caller.ExecutionID, domain.NewToolInstanceID()
	_, err = st.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
		TenantID: caller.TenantID, SessionID: id, Fence: current.Fence(), ExpectedCall: start, NewCall: bound,
	})
	return current, err
}
