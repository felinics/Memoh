package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestObserveRecordPreservesNoticeAndHidesSignature(t *testing.T) {
	t.Parallel()
	record := domain.CommitRecord{
		CommitIndex: 3, PartIndex: 1, CommitType: domain.CommitTypeIndexEventNoSteer,
		Payload: domain.FailureNoticePayload{Message: "Stopped", Cancelled: true},
	}
	got := observeRecord(record)
	if got == nil || got.Message == nil || got.Message.Content != op.FailureNotice("Stopped") || got.Pos != record.Pos() {
		t.Fatalf("unexpected failure notice: %+v", got)
	}
	if hidden := observeRecord(domain.CommitRecord{Payload: domain.AssistantFinalPayload{Signature: "opaque"}}); hidden != nil {
		t.Fatalf("signature-only message: %+v", hidden)
	}
	reasoning := observeRecord(domain.CommitRecord{
		CommitIndex: 4, PartIndex: 0, CommitType: domain.CommitTypeWorkReasoning,
		Payload: domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "public summary"},
	})
	if reasoning == nil || reasoning.CommitType != op.HistoryWorkReasoning || reasoning.Message != nil {
		t.Fatalf("observation exposed reasoning body: %+v", reasoning)
	}
}

func TestObservationProjectsOnlyCustomerSettingsAndUsage(t *testing.T) {
	t.Parallel()
	id := llm.NewProviderID()
	settings := observeRecord(domain.CommitRecord{
		CommitType: domain.CommitTypeSnapshotLlmSettings,
		Payload: domain.LlmSettingsSnapshotPayload{
			ProviderID: id, Protocol: llm.ProtocolMessages, Model: "model", ThinkingBudgetTokens: 2048,
			ACPConfigOverrides: map[string]string{"private": "not visible"},
		},
	})
	want := op.ObservedSettings{ProviderID: id, Protocol: llm.ProtocolMessages, Model: "model", ThinkingBudgetTokens: 2048}
	if settings.CommitType != op.HistorySnapshotLlmSettings || settings.Settings == nil || !reflect.DeepEqual(*settings.Settings, want) {
		t.Fatalf("observed settings: %+v", settings)
	}
	usage := observeRecord(domain.CommitRecord{
		CommitType: domain.CommitTypeLogProviderRequest,
		Payload: domain.ProviderRequestLogPayload{
			ProviderID: id, PrefixDigest: "hidden", EndpointDigest: "hidden", InputTokens: new(int64),
		},
	})
	if usage.CommitType != op.HistoryLogProviderRequest || usage.Usage == nil || usage.Usage.ProviderID != id ||
		usage.Usage.InputTokens == nil || *usage.Usage.InputTokens != 0 || usage.Usage.TotalTokens != nil {
		t.Fatalf("unknown and zero token counts must remain distinct: %+v", usage)
	}
}

func TestConversationLiveProjection(t *testing.T) {
	t.Parallel()
	owner, next := uuid.NewV7().String(), uuid.NewV7().String()
	live := store.TurnSnapshot{MessageID: owner, Running: true, Phase: "unknown", Pending: []store.TurnControl{
		{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"committed"}`},
		{MessageID: next, ExpectedTurnClock: 1, Payload: `{"text":"follow-up","predecessor":"` + owner + `"}`},
	}}
	var key store.TurnKey
	actor := uuid.NewV7()
	view := op.Observation{TurnClock: 2, Settings: op.ObservedSettings{Model: "saved"}}
	if err := mergeLive(&view, key, actor, live, nil); err != nil {
		t.Fatal(err)
	}
	want := []op.UserMessage{{MessageID: next, Text: "follow-up"}}
	if !view.TurnOpen || view.Phase != "running" || view.ActiveMessageID != owner || !reflect.DeepEqual(view.Pending, want) || view.Settings.Model != "saved" {
		t.Fatalf("live projection: %+v", view)
	}
	live.MessageID, live.Running = "", false
	live.Pending[0] = store.TurnControl{MessageID: next, Scope: store.ScopeSystem, Payload: `{"text":"hidden"}`}
	view = op.Observation{TurnClock: 2}
	if err := mergeLive(&view, key, actor, live, nil); err != nil {
		t.Fatal(err)
	}
	if view.ActiveMessageID != "" || view.Phase != "queued" || !reflect.DeepEqual(view.Pending, want) {
		t.Fatalf("internal queue head: %+v", view)
	}
}

func TestFailedReceiptOnlyProjectsInitializationFailureBeforeCreation(t *testing.T) {
	t.Parallel()
	live := store.TurnSnapshot{Phase: phaseFailed}
	missing := apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "not created")
	for _, failure := range []store.TurnSnapshot{live, {Phase: phaseFailed, InputRejected: true}} {
		var pending op.Observation
		if err := mergeLive(&pending, store.TurnKey{}, uuid.Nil(), failure, missing); err != nil {
			t.Fatal(err)
		}
		if pending.Initialized || pending.Phase != phaseFailed || pending.ErrorCode != "initialization_failed" {
			t.Fatalf("failed creation: %+v", pending)
		}
	}
	for _, prior := range []op.Observation{
		{},
		{Outcome: op.OutcomeSuccess},
		{Phase: "settled", ErrorCode: apperr.CodeRPCCanceled, Outcome: op.OutcomeCancelled, FailureNotice: "stopped"},
	} {
		view := prior
		if err := mergeLive(&view, store.TurnKey{}, uuid.Nil(), live, nil); err != nil {
			t.Fatal(err)
		}
		if !view.Initialized || view.Phase != prior.Phase || view.ErrorCode != prior.ErrorCode ||
			view.Outcome != prior.Outcome || view.FailureNotice != prior.FailureNotice {
			t.Fatalf("receipt changed persisted state: before=%+v after=%+v", prior, view)
		}
	}
}

func TestRejectedInputDoesNotInheritPreviousTurn(t *testing.T) {
	t.Parallel()
	live := store.TurnSnapshot{Phase: phaseFailed, InputRejected: true}
	for _, prior := range []op.Observation{
		{TurnClock: 1, Outcome: op.OutcomeSuccess},
		{TurnClock: 1, Outcome: op.OutcomeCancelled, ErrorCode: apperr.CodeRPCCanceled, FailureNotice: "stopped"},
	} {
		view := prior
		if err := mergeLive(&view, store.TurnKey{}, uuid.Nil(), live, nil); err != nil {
			t.Fatal(err)
		}
		if !view.Initialized || view.TurnOpen || view.TurnClock != prior.TurnClock || view.Phase != phaseFailed ||
			view.ErrorCode != "operation_failed" || view.Outcome != 0 || view.FailureNotice != "" {
			t.Fatalf("rejected input inherited a settled turn: before=%+v after=%+v", prior, view)
		}
	}
}

func TestConversationBeforeCreation(t *testing.T) {
	t.Parallel()
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	id, err := turncontrol.SessionID(tenant, actor, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "selected"}
	payload, err := json.Marshal(turncontrol.Input{Actor: actor, Conversation: conversation, Settings: &settings, Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	first := uuid.NewV7().String()
	live := store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: first, Payload: string(payload)}}}
	missing := apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "not created")
	var view op.Observation
	if err = mergeLive(&view, key, actor, live, missing); err != nil {
		t.Fatal(err)
	}
	if view.Initialized || !view.TurnOpen || view.CanAppend || view.ActiveMessageID != first || view.Phase != "queued" ||
		view.Settings.ProviderID != settings.ProviderID || view.Settings.Model != settings.Model {
		t.Fatalf("pending creation: %+v", view)
	}
	_ = apperrtest.RequireCode(t, mergeLive(&op.Observation{}, key, uuid.NewV7(), live, missing), public.CodeSessionNotFound)
	if err = mergeLive(&op.Observation{}, key, actor, live, context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost read error: %v", err)
	}
	live.Pending[0].Payload = "{"
	_, _, err = turncontrol.DecodeTurnControl(live.Pending[0])
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidPayload)
	next := uuid.NewV7().String()
	live.Pending = append(live.Pending, store.TurnControl{MessageID: next, Payload: `{"text":"valid"}`})
	view = op.Observation{}
	if err = mergeLive(&view, key, actor, live, nil); err != nil || !reflect.DeepEqual(view.Pending, []op.UserMessage{{MessageID: next, Text: "valid"}}) {
		t.Fatalf("damaged control blocked valid input: %+v, %v", view, err)
	}
}

func TestStopWithAcceptedFollowUp(t *testing.T) {
	t.Parallel()
	svc := Operator{store: store.New()}
	current := domain.Session{ID: public.NewSessionID(), TenantID: uuid.NewV7(), TurnOpen: true, TurnClock: 2}
	live := store.TurnSnapshot{MessageID: uuid.NewV7().String(), Pending: []store.TurnControl{{
		MessageID: uuid.NewV7().String(), ExpectedTurnClock: 2, Payload: `{"text":"next"}`,
	}}}
	r := dbtest.FakeReader()
	id := live.Pending[0].MessageID
	if err := svc.checkStopHead(t.Context(), r, current, live, id); err != nil {
		t.Fatalf("open turn with queued work: %v", err)
	}
	current.TurnOpen = false
	_ = apperrtest.RequireCode(t, svc.checkStopHead(t.Context(), r, current, live, id), public.CodeClockConflict)
	live.MessageID = ""
	current.TurnClock++
	_ = apperrtest.RequireCode(t, svc.checkStopHead(t.Context(), r, current, live, id), public.CodeClockConflict)
}

func TestStopQueuedHeadAcrossTurns(t *testing.T) {
	t.Parallel()
	const create = `{"command":{"kind":"create_ask","create_ask":{"expected_revert_clock":2,"form":{"questions":[{"id":"q","question":"Continue?"}]}}}}`
	id, next := uuid.NewV7().String(), uuid.NewV7().String()
	svc := Operator{store: store.New()}
	for _, tc := range []struct {
		name, target, payload string
		revertClock           int64
		allowed               bool
	}{
		{"same revision", id, create, 2, true},
		{"follow-up", id, `{"text":"next","predecessor":"owner"}`, 2, true},
		{"past revision", id, create, 3, false},
		{"future revision", id, create, 1, false},
		{"not the head", next, create, 2, false},
		{"other command", id, `{"command":{"kind":"progress","text":"working"}}`, 2, false},
		{"invalid form", id, `{"command":{"kind":"create_ask","create_ask":{"expected_revert_clock":2}}}`, 2, false},
		{"invalid JSON", id, `{`, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := domain.Session{TurnClock: 4, RevertClock: tc.revertClock}
			live := store.TurnSnapshot{Pending: []store.TurnControl{
				{MessageID: id, ExpectedTurnClock: 3, Payload: tc.payload},
				{MessageID: next, ExpectedTurnClock: 3, Payload: create},
			}}
			err := svc.checkStopHead(t.Context(), dbtest.FakeReader(), current, live, tc.target)
			if !tc.allowed {
				_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
			} else if err != nil {
				t.Fatalf("stop rejected: %v", err)
			}
		})
	}
}

func TestDirectoryWithoutCoordination(t *testing.T) {
	t.Parallel()
	o := observer{svc: &Operator{store: store.New()}, tenant: uuid.NewV7(), actor: uuid.NewV7()}
	items, err := o.summaries(t.Context(), dbtest.FakeReader(), nil, true, false)
	if err != nil || len(items) != 0 {
		t.Fatalf("empty directory: %+v, %v", items, err)
	}
	conversation := uuid.NewV7().String()
	ctx := customerContext(t.Context(), o.tenant, o.actor)
	_ = apperrtest.RequireError(t, o.Observe(ctx, conversation, nil), apperr.KindPrecondition, public.CodeStoreFailed)
	err = o.svc.StopTurn(ctx, o.tenant, o.actor, conversation, uuid.NewV7().String(), nil)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeStoreFailed)
}

func TestStopTurnTargetSystemOriginFenceValidation(t *testing.T) {
	t.Parallel()
	svc := Operator{store: store.New()}
	r := dbtest.FakeReader()
	origin := int64(5)
	openSystem := domain.Session{
		ID:                    public.NewSessionID(),
		TenantID:              uuid.NewV7(),
		RevertClock:           1,
		TurnClock:             6,
		TurnOpen:              true,
		SystemOriginTurnClock: &origin,
	}
	// Provide a queued pending item so checkStopOpenTurnTarget exercises fence checks without DB state reads.
	pendingView := store.TurnSnapshot{
		MessageID: "sys:owner-1",
		Pending:   []store.TurnControl{{MessageID: "sys:evt:1", ExpectedTurnClock: 5, Payload: `{}`}},
	}

	// Origin (5) and current (6) are within [5, 6] and must be accepted.
	for _, clock := range []int64{5, 6} {
		auth, err := svc.checkStopOpenTurnTarget(t.Context(), r, openSystem, op.TurnTarget{RevertClock: 1, TurnClock: clock}, pendingView)
		if err != nil {
			t.Fatalf("clock=%d within [5,6]: unexpected err %v", clock, err)
		}
		if !auth.TurnOpen || !auth.IsSystemTurn || auth.OriginTurnClock != 5 || auth.CurrentTurnClock != 6 {
			t.Fatalf("clock=%d auth = %+v", clock, auth)
		}
	}
	// Stale clock 1 (< origin 5) and future clock 7 (> current 6) must conflict.
	for _, clock := range []int64{1, 4, 7} {
		_, err := svc.checkStopOpenTurnTarget(t.Context(), r, openSystem, op.TurnTarget{RevertClock: 1, TurnClock: clock}, pendingView)
		_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	}

	// Internal owner without persisted SystemOriginTurnClock must fail closed.
	missingOrigin := openSystem
	missingOrigin.SystemOriginTurnClock = nil
	_, err := svc.checkStopOpenTurnTarget(t.Context(), r, missingOrigin, op.TurnTarget{RevertClock: 1, TurnClock: 6}, pendingView)
	_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)

	// User turn (SystemOriginTurnClock == nil, customer UUID owner) accepts only exact current clock.
	userTurn := domain.Session{
		ID:          public.NewSessionID(),
		TenantID:    uuid.NewV7(),
		RevertClock: 1,
		TurnClock:   8,
		TurnOpen:    true,
	}
	userView := store.TurnSnapshot{
		MessageID: uuid.NewV7().String(),
		Pending:   []store.TurnControl{{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 8, Payload: `{}`}},
	}
	for _, stale := range []int64{5, 6, 7, 9} {
		_, err = svc.checkStopOpenTurnTarget(t.Context(), r, userTurn, op.TurnTarget{RevertClock: 1, TurnClock: stale}, userView)
		_ = apperrtest.RequireCode(t, err, public.CodeClockConflict)
	}
	auth, err := svc.checkStopOpenTurnTarget(t.Context(), r, userTurn, op.TurnTarget{RevertClock: 1, TurnClock: 8}, userView)
	if err != nil || auth.IsSystemTurn || auth.OriginTurnClock != 8 || auth.CurrentTurnClock != 8 {
		t.Fatalf("user turn exact clock: auth=%+v err=%v", auth, err)
	}
}

func TestWorkItemContentAndAddWorkReasoning(t *testing.T) {
	t.Parallel()
	tool := domain.CompletedToolPayload{
		Call:   domain.ToolCall{InstanceID: "i1", CallID: "c1", Name: "run"},
		Result: domain.ToolResult{Output: []byte(`"ok"`), IsError: true},
	}
	if got := workItemContent(tool); !reflect.DeepEqual(got, op.Tool{InstanceID: "i1", Name: "run", Title: "run", ResultJSON: `"ok"`, IsError: true}) {
		t.Fatalf("tool content = %#v", got)
	}
	if got := workItemContent(domain.ProgressNotePayload{Message: "note"}); got != op.Progress("note") {
		t.Fatalf("progress content = %#v", got)
	}
	if got := workItemContent(domain.ProgressNotePayload{Message: "sys", SystemNotice: domain.NoticeSystem}); got != nil {
		t.Fatalf("system notice leaked: %#v", got)
	}
	if got := workItemContent(domain.ProgressNotePayload{Message: domain.LegacyRevertNoticeText, SystemNotice: domain.NoticeNormal}); got != op.Progress(domain.LegacyRevertNoticeText) {
		t.Fatalf("normal progress hidden: %#v", got)
	}
	if got := workItemContent(domain.ReasoningPayload{VisibleText: "public"}); got != op.ReasoningText("public") {
		t.Fatalf("visible reasoning content = %#v", got)
	}
	if got := workItemContent(domain.ReasoningPayload{EncryptedContent: "enc"}); got != nil {
		t.Fatalf("ciphertext-only reasoning leaked: %#v", got)
	}
	if got := workItemContent(domain.ReasoningPayload{VisibleText: "  \n", Signature: "sig"}); got != nil {
		t.Fatalf("whitespace reasoning leaked: %#v", got)
	}
	if got := workItemContent(domain.ResumePayload{}); got != nil {
		t.Fatalf("unexpected non-work payload: %#v", got)
	}

	var conv op.Conversation
	addWork(&conv, store.WorkIntervalSummary{ReasoningCount: 2})
	if len(conv.Items) != 0 {
		t.Fatalf("empty span emitted work group: %+v", conv.Items)
	}
	first := &public.CommitPos{CommitIndex: 3, PartIndex: 0}
	last := &public.CommitPos{CommitIndex: 4, PartIndex: 1}
	addWork(&conv, store.WorkIntervalSummary{FirstPos: first, LastPos: last, WorkCount: 1, ProgressNoteCount: 2, ReasoningCount: 3})
	want := op.WorkGroup{First: first, Last: last, ToolCount: 1, ProgressCount: 2, ReasoningCount: 3}
	if len(conv.Items) != 1 || conv.Items[0].Content != want {
		t.Fatalf("addWork = %#v, want %#v", conv.Items, want)
	}
}
