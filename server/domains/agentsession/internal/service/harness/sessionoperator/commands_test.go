package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func queuedClient(t *testing.T, turns *store.TurnStore, lease store.TurnLease, id string) store.TurnControl {
	t.Helper()
	view, err := turns.Inspect(t.Context(), lease.TurnKey)
	if err != nil || len(view.Pending) == 0 || view.Pending[0].MessageID != id || view.Pending[0].Scope != store.ScopeClient {
		t.Fatalf("expected queued client %q: %+v, %v", id, view, err)
	}
	return view.Pending[0]
}

func TestSettlementRequiresSuccessfulReceipt(t *testing.T) {
	t.Parallel()
	id := uuid.NewV7().String()
	for _, tc := range []struct {
		result store.TurnResult
		code   string
	}{
		{store.TurnResult{Clock: -1}, public.CodeInvalidPayload},
		{store.TurnResult{Clock: 5, Code: apperr.CodeRPCCanceled, Notice: "stopped"}, apperr.CodeRPCCanceled},
		{store.TurnResult{Code: public.CodeClockConflict}, public.CodeClockConflict},
	} {
		var notice op.FailureNotice
		settled, err := emitResult(id, tc.result, func(event op.Event) error {
			notice, _ = event.Content.(op.FailureNotice)
			return nil
		})
		failure := apperrtest.RequireCode(t, err, tc.code)
		if (failure.Fields["settled_message_id"] == id) != (tc.result.Code != "") {
			t.Fatalf("incorrect failure receipt for %+v: %v", tc.result, failure.Fields)
		}
		if settled.CompletedTurnClock != nil || string(notice) != tc.result.Notice {
			t.Fatalf("unexpected completion or notice for %+v: %+v %q", tc.result, settled, notice)
		}
	}
}

func TestFirstInputBindsOnlyTheSelectedWorkspace(t *testing.T) {
	t.Parallel()
	actor, conversation := uuid.NewV7(), uuid.NewV7()
	view := store.ProviderView{ID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Enabled: true}
	id := workspace.NewWorkspaceID().String()
	limit := strings.Repeat("a", 4096)
	for _, tc := range []struct {
		name    string
		id, dir *string
		want    *domain.WorkspaceCwd
	}{
		{"unbound", nil, nil, nil},
		{"default directory", &id, nil, &domain.WorkspaceCwd{EnvironmentID: id, Path: "."}},
		{"exact path", &id, new("./project dir "), &domain.WorkspaceCwd{EnvironmentID: id, Path: "./project dir "}},
		{"byte limit", &id, &limit, &domain.WorkspaceCwd{EnvironmentID: id, Path: limit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &op.InputCommand{Text: "start", ProviderID: view.ID, Model: "selected", WorkspaceID: tc.id, WorkingDirectory: tc.dir}
			cmd, err := newSubmission(uuid.NewV7().String(), 0, input)
			if err != nil {
				t.Fatal(err)
			}
			if err := new(Operator).prepareFirstFromView(view, actor, conversation, &cmd); err != nil {
				t.Fatal(err)
			}
			var queued turncontrol.Input
			if err := json.Unmarshal([]byte(cmd.control.Payload), &queued); err != nil {
				t.Fatal(err)
			}
			if queued.Actor != actor || queued.Conversation != conversation || queued.Settings == nil || queued.Settings.ProviderID != view.ID {
				t.Fatalf("unexpected queued input: %+v", queued)
			}
			if err := queued.Settings.Validate(); err != nil {
				t.Fatal(err)
			}
			if !agentcore.SameCwd(queued.Settings.Cwd, tc.want) {
				t.Fatalf("queued workspace: got %+v, want %+v", queued.Settings.Cwd, tc.want)
			}
		})
	}
}

func TestRejectInvalidOrLateWorkspaceBinding(t *testing.T) {
	t.Parallel()
	id := workspace.NewWorkspaceID().String()
	for _, tc := range []struct {
		name             string
		clock            int64
		id, dir          *string
		field, violation string
	}{
		{"directory only", 0, nil, new("."), "workspace_id", apperr.ViolationRequired},
		{"empty id", 0, new(""), nil, "workspace_id", apperr.ViolationInvalidFormat},
		{"wrong type", 0, new(llm.NewProviderID().String()), nil, "workspace_id", apperr.ViolationInvalidFormat},
		{"zero id", 0, new("wks_00000000000000000000000000"), nil, "workspace_id", apperr.ViolationInvalidFormat},
		{"blank directory", 0, &id, new("  "), "working_directory", apperr.ViolationInvalidFormat},
		{"nul", 0, &id, new("project\x00other"), "working_directory", apperr.ViolationInvalidFormat},
		{"invalid UTF-8", 0, &id, new("\xff"), "working_directory", apperr.ViolationInvalidFormat},
		{"byte overflow", 0, &id, new(strings.Repeat("a", 4095) + "\u00e9"), "working_directory", apperr.ViolationMaxLength},
		{"late workspace", 1, &id, nil, "expected_turn_clock", apperr.ViolationConflict},
		{"late directory", 1, nil, new("subdir"), "expected_turn_clock", apperr.ViolationConflict},
		{"late reset", 1, new(""), new(""), "expected_turn_clock", apperr.ViolationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &op.InputCommand{Text: "start", WorkspaceID: tc.id, WorkingDirectory: tc.dir}
			if tc.clock == 0 {
				input.ProviderID = llm.NewProviderID()
			}
			_, err := newSubmission(uuid.NewV7().String(), tc.clock, input)
			_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
			_ = apperrtest.RequireViolation(t, err, tc.field, tc.violation)
		})
	}
}

func TestRetryUsesOriginalInputBeforeResolvingTarget(t *testing.T) {
	t.Parallel()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ctx := customerContext(t.Context(), tenant, actor)
	pool := dbtest.NewFakeTransactor()
	pool.InjectError = errors.New("original provider unavailable")
	wakeErr := errors.New("wakeup unavailable")
	wakes := 0
	svc := New(pool, store.New(), turns, func(_ context.Context, wake domain.WakeupRequest) error {
		wakes++
		if wake.Reason != domain.WakeupReasonSteer {
			t.Fatalf("unexpected wakeup: %+v", wake)
		}
		return wakeErr
	}, nil)
	input := &op.InputCommand{Text: "start", ProviderID: llm.NewProviderID()}
	req := op.Submission{TenantID: tenant, ActorID: actor, ConversationID: conversation.String(), MessageID: uuid.NewV7().String(), Action: input}
	key, id, err := svc.target(ctx, tenant, actor, req.ConversationID, req.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	first, err := newSubmission(id, 0, input)
	if err != nil {
		t.Fatal(err)
	}
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: input.ProviderID, Protocol: llm.ProtocolResponses, Model: "default-at-admission"}
	if err = first.encodeInput(turncontrol.Input{Actor: actor, Conversation: conversation, Text: input.Text, Settings: &settings}); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, key, "", first.control); err != nil {
		t.Fatal(err)
	}
	want := op.Admission{ConversationID: req.ConversationID, MessageID: id}
	if got, wakeFailure := svc.SubmitControl(ctx, req); !errors.Is(wakeFailure, wakeErr) || got != want || wakes != 1 {
		t.Fatalf("queued input lost its receipt after failed wake: %+v, %v, wakes=%d", got, wakeFailure, wakes)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, id), -1); err != nil {
		t.Fatal(err)
	}
	if got, retryErr := svc.SubmitControl(ctx, req); retryErr != nil || got != want || wakes != 1 {
		t.Fatalf("retry after ack: %+v, %v, wakes=%d", got, retryErr, wakes)
	}
	if more, err := turns.Finish(ctx, lease, store.TurnControl{MessageID: id}, store.TurnResult{Clock: 1}); err != nil || more {
		t.Fatalf("duplicate queued: more=%t, err=%v", more, err)
	}
	// A concurrent retry can reach the final CAS with a pre-admission version.
	if wake, retryErr := turns.AdmitControl(ctx, key, "", first.control); retryErr != nil || wake {
		t.Fatalf("late duplicate: wake=%t, %v", wake, retryErr)
	}
	if got, err := svc.SubmitControl(ctx, req); err != nil || got != want {
		t.Fatalf("retry after finish: %+v, %v", got, err)
	}
	for _, action := range []op.Command{
		&op.InputCommand{Text: "different", ProviderID: input.ProviderID},
		&op.InputCommand{Text: input.Text, ProviderID: input.ProviderID, Model: settings.Model},
		&op.InputCommand{Text: input.Text, ProviderID: input.ProviderID, ServiceTier: new(llm.ServiceTierDefault)},
		&op.InputCommand{Text: input.Text, ProviderID: input.ProviderID, WorkspaceID: new(workspace.NewWorkspaceID().String())},
		&op.ProgressCommand{Text: input.Text},
	} {
		req.Action = action
		got, err := svc.SubmitControl(ctx, req)
		_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
		if got != (op.Admission{}) {
			t.Fatalf("different payload accepted: %+v", got)
		}
	}
	if wakes != 1 || len(pool.ReadCalls)+len(pool.WriteCalls) != 0 {
		t.Fatal("retry after finish dispatched work or used the new target")
	}
	req.MessageID, req.Action = uuid.NewV7().String(), input
	if got, failed := svc.SubmitControl(ctx, req); !errors.Is(failed, pool.InjectError) || got != (op.Admission{}) || wakes != 1 {
		t.Fatalf("unadmitted input: %+v, %v, wakes=%d", got, failed, wakes)
	}
}

func TestWatchTurnDistinguishesJoinedAndIndependentCommands(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	conversation, owner := uuid.NewV7().String(), uuid.NewV7().String()
	ctx, cancel := context.WithTimeout(customerContext(t.Context(), tenant, actor), 5*time.Second)
	defer cancel()
	// A reader needs no write pool or wakeup handler.
	reader := New(nil, nil, turns, nil, nil)
	key, _, err := reader.target(ctx, tenant, actor, conversation, owner)
	if err != nil {
		t.Fatal(err)
	}
	checkPage := func(id, stream string, frames int, settled bool) {
		t.Helper()
		page, readErr := turns.Read(ctx, key, id, "")
		if stream == "" {
			_ = apperrtest.RequireCode(t, readErr, public.CodeSessionNotFound)
			return
		}
		if readErr != nil || page.StreamID != stream || (page.Result != nil) != settled {
			t.Fatalf("read %s: %+v, %v; want stream %q, settled=%t", id, page, readErr, stream, settled)
		}
		if len(page.Frames) != frames {
			t.Fatalf("output for %s: %+v, want %d frames", id, page.Frames, frames)
		}
	}
	checkPage(owner, "", 0, false)
	if _, err = turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: owner, Payload: `{"text":"first"}`}); err != nil {
		t.Fatal(err)
	}
	checkPage(owner, owner, 0, false)
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, owner), -1); err != nil {
		t.Fatal(err)
	}
	if err = turns.Append(ctx, lease, owner, `{"request":1,"text":"reply"}`); err != nil {
		t.Fatal(err)
	}
	checkPage(owner, owner, 1, false)
	push := func(action op.Command) store.TurnControl {
		t.Helper()
		cmd, buildErr := newSubmission(uuid.NewV7().String(), 1, action)
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		state, checkErr := turns.CheckAdmission(ctx, key, cmd.control)
		if checkErr != nil || state.Current != owner || state.Admitted {
			t.Fatalf("unbound input: %+v, %v", state, checkErr)
		}
		if cmd.input != nil {
			if encodeErr := cmd.encodeInput(turncontrol.Input{Text: cmd.input.Text, Predecessor: state.Current}); encodeErr != nil {
				t.Fatal(encodeErr)
			}
		}
		if _, queueErr := turns.AdmitControl(ctx, key, state.Current, cmd.control); queueErr != nil {
			t.Fatal(queueErr)
		}
		return cmd.control
	}
	input := &op.InputCommand{Text: "follow up"}
	joined := push(input)
	second := push(&op.InputCommand{Text: "another"})
	note := push(&op.ProgressCommand{Text: input.Text})
	for _, id := range []string{joined.MessageID, second.MessageID} {
		checkPage(id, id, 0, false)
		if err = turns.Join(ctx, lease, queuedClient(t, turns, lease, id)); err != nil {
			t.Fatal(err)
		}
		checkPage(id, owner, 1, false)
	}
	if err = turns.Consume(ctx, lease, queuedClient(t, turns, lease, note.MessageID), store.TurnResult{}); err != nil {
		t.Fatal(err)
	}
	checkPage(note.MessageID, note.MessageID, 0, true)
	noOutput := func(op.Event) error { return errors.New("unexpected output") }
	independent, err := reader.WatchTurn(ctx, tenant, actor, conversation, note.MessageID, "", noOutput)
	if err != nil || independent.CompletedTurnClock != nil {
		t.Fatalf("independent command: %+v, %v", independent, err)
	}
	if more, finishErr := turns.Finish(ctx, lease, store.TurnControl{MessageID: owner}, store.TurnResult{Clock: 1}); finishErr != nil || more {
		t.Fatalf("finish: more=%t, err=%v", more, finishErr)
	}
	checkPage(joined.MessageID, owner, 1, true)
	var offset string
	closed, err := reader.WatchTurn(ctx, tenant, actor, conversation, joined.MessageID, "", func(event op.Event) error {
		if event.Content != (op.TextDelta{Text: "reply"}) || offset != "" {
			t.Fatalf("wrong stream or duplicate: %+v", event)
		}
		offset = event.Offset
		return nil
	})
	if err != nil || offset == "" || closed.CompletedTurnClock == nil || *closed.CompletedTurnClock != 1 {
		t.Fatalf("joined turn: %+v, %v", closed, err)
	}
	for _, id := range []string{owner, joined.MessageID, second.MessageID} {
		replay, replayErr := reader.WatchTurn(ctx, tenant, actor, conversation, id, offset, noOutput)
		if replayErr != nil || replay.CompletedTurnClock == nil || *replay.CompletedTurnClock != 1 {
			t.Fatalf("resume %s: %+v, %v", id, replay, replayErr)
		}
	}
	writer := New(dbtest.NewFakeTransactor(), store.New(), turns, func(context.Context, domain.WakeupRequest) error {
		return errors.New("already consumed input must not wake another turn")
	}, nil)
	req := op.Submission{TenantID: tenant, ActorID: actor, ConversationID: conversation, MessageID: joined.MessageID, ExpectedTurnClock: 1, Action: input}
	if got, retryErr := writer.SubmitControl(ctx, req); retryErr != nil || got.MessageID != joined.MessageID {
		t.Fatalf("lost predecessor after finish: %+v, %v", got, retryErr)
	}
	req.ExpectedTurnClock++
	_, err = writer.SubmitControl(ctx, req)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)

	// The owner's output and result expire together, earlier than its aliases.
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Del().Key(base+":receipt:"+owner, base+":stream:"+owner).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	checkPage(owner, "", 0, false)
	if state, checkErr := turns.CheckAdmission(ctx, key, joined); checkErr != nil || !state.Admitted || !state.Consumed {
		t.Fatalf("joined receipt must outlive its stream: %+v, %v", state, checkErr)
	}
	_, err = reader.WatchTurn(ctx, tenant, actor, conversation, joined.MessageID, offset, noOutput)
	failure := apperrtest.RequireCode(t, err, public.CodeSessionNotFound)
	if _, settled := failure.Fields["settled_message_id"]; settled {
		t.Fatal("an expired stream cannot settle a joined command")
	}
}

func TestWatchTurnDrainsJoinedFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	owner, joined := uuid.NewV7().String(), uuid.NewV7().String()
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: owner, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, owner), -1); err != nil {
		t.Fatal(err)
	}
	control := store.TurnControl{MessageID: joined, ExpectedTurnClock: 1, Payload: `{}`}
	state, err := turns.CheckAdmission(ctx, key, control)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, key, state.Current, control); err != nil {
		t.Fatal(err)
	}
	if err = turns.Join(ctx, lease, queuedClient(t, turns, lease, joined)); err != nil {
		t.Fatal(err)
	}
	// Finish before subscribing. The last frame cannot fit in the first page.
	const count = 129
	for i := range count {
		if err = turns.Append(ctx, lease, owner, `{"request":1,"text":"`+strconv.Itoa(i)+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = turns.Finish(ctx, lease, store.TurnControl{MessageID: owner}, store.TurnResult{Clock: 1, Code: apperr.CodeRPCCanceled}); err != nil {
		t.Fatal(err)
	}
	reader := New(nil, nil, turns, nil, nil)
	delivered := 0
	_, err = reader.watch(ctx, key, joined, "", func(event op.Event) error {
		if event.Offset == "" || event.Content != (op.TextDelta{Text: strconv.Itoa(delivered)}) {
			t.Fatalf("frame %d: %+v", delivered, event)
		}
		delivered++
		return nil
	})
	failure := apperrtest.RequireCode(t, err, apperr.CodeRPCCanceled)
	if delivered != count || failure.Fields["settled_message_id"] != joined {
		t.Fatalf("joined failure after %d frames: %v", delivered, failure.Fields)
	}
}

func TestWatchTurnExpiresDuringDelivery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	id := uuid.NewV7().String()
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: id, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, queuedClient(t, turns, lease, id), -1); err != nil {
		t.Fatal(err)
	}
	if err = turns.Append(ctx, lease, id, `{"request":1,"text":"last"}`); err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reader := New(nil, nil, turns, nil, nil)
	delivered := false
	_, err = reader.watch(ctx, key, id, "", func(event op.Event) error {
		if delivered || event.Offset == "" {
			t.Fatalf("unexpected delivery: %+v", event)
		}
		delivered = true
		if _, finishErr := turns.Finish(ctx, lease, store.TurnControl{MessageID: id}, store.TurnResult{Clock: 1}); finishErr != nil {
			return finishErr
		}
		// Simulate the retention window elapsing while the consumer holds this frame.
		base, keyErr := turns.StateKey(key)
		if keyErr != nil {
			return keyErr
		}
		return raw.Do(ctx, raw.B().Del().Key(base+":receipt:"+id, base+":stream:"+id).Build()).Error()
	})
	if !delivered || ctx.Err() != nil {
		t.Fatalf("watch did not detect expired result: delivered=%t, err=%v", delivered, err)
	}
	failure := apperrtest.RequireCode(t, err, public.CodeSessionNotFound)
	if _, settled := failure.Fields["settled_message_id"]; settled {
		t.Fatal("expiry during delivery is not a settlement")
	}
}

func TestStopFencesAdmissionWithoutChangingVersion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	first := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"first"}`}
	if _, err := turns.AdmitControl(ctx, key, "", first); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	firstEntry := queuedClient(t, turns, lease, first.MessageID)
	if _, err = turns.AckAndInspect(ctx, lease, firstEntry, -1); err != nil {
		t.Fatal(err)
	}
	late := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"late"}`}
	state, err := turns.CheckAdmission(ctx, key, late)
	if err != nil {
		t.Fatal(err)
	}
	if err = turns.Cancel(ctx, key, first.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, key, state.Current, late); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("late input admitted during cancellation: %v", err)
	}
	if wake, retryErr := turns.AdmitControl(ctx, key, state.Current, first); retryErr != nil || wake {
		t.Fatalf("original receipt obscured by cancellation: wake=%t, %v", wake, retryErr)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || view.Cancel == nil || len(view.Pending) != 0 || view.MessageID != first.MessageID || view.Version != firstEntry.Version+1 {
		t.Fatalf("stop target changed: %+v, %v", view, err)
	}
	if _, err = turns.Finish(ctx, lease, first, store.TurnResult{Code: apperr.CodeRPCCanceled}); err != nil {
		t.Fatal(err)
	}
	state, err = turns.CheckAdmission(ctx, key, late)
	if err != nil || state.Admitted {
		t.Fatalf("unexpected receipt for rejected command: %+v, %v", state, err)
	}
	if _, err = turns.AdmitControl(ctx, key, state.Current, late); err != nil {
		t.Fatal(err)
	}
	if err = turns.Cancel(ctx, key, first.MessageID, view.Cancel.Reason); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("late stop matched the next input: %v", err)
	}
	view, err = turns.Inspect(ctx, key)
	if err != nil || view.Cancel != nil || len(view.Pending) != 1 || view.Pending[0].Raw == "" {
		t.Fatalf("next input snapshot: %+v, %v", view, err)
	}
	late.Scope, late.Raw, late.Version = store.ScopeClient, view.Pending[0].Raw, view.Version
	if view.Pending[0] != late {
		t.Fatalf("next input disturbed: %+v, %v", view, err)
	}
}
