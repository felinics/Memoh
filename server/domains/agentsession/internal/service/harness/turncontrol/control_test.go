package turncontrol

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestExecutionRequiresEligibleEffectiveTarget(t *testing.T) {
	t.Parallel()
	view := store.ProviderView{
		ID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Enabled: true,
		ConfigJSON: []byte(`{"default_model":"no-tools"}`),
		ModelsJSON: []byte(`[{"id":"no-tools","context_window":256000,"supports_tools":false},{"id":"small","context_window":128000},{"id":"unknown"},{"id":"next","context_window":256000}]`),
	}
	// Initial admission, follow-up and a patch must agree for the same effective target.
	for _, current := range []string{"no-tools", "small", "unknown", "next"} {
		saved := domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: current}
		for _, requested := range []string{"", "no-tools", "small", "unknown", "next"} {
			effective := requested
			if effective == "" {
				effective = current
			}
			target := saved
			target.Model = effective
			_, _, initial := ResolveSettingsFromView(view, effective)
			follow := CheckTargetFromView(target, view)
			patch, err := ConfigChangesFromView(saved, view, Command{Kind: CommandConfig, Model: requested})
			allowed := effective != "no-tools"
			if (initial == nil) != allowed || (follow == nil) != allowed || (err == nil) != allowed {
				t.Fatalf("%q + %q: initial=%v follow=%v patch=%v", current, requested, initial, follow, err)
			}
			if allowed && requested != "" && (patch.Model == nil || *patch.Model != requested) {
				t.Fatalf("lost explicit target %q", requested)
			}
		}
	}
	if _, _, err := ResolveSettingsFromView(view, ""); err == nil {
		t.Fatal("implicit catalog default bypassed admission")
	}
}

func TestCommandReceiptEncoding(t *testing.T) {
	t.Parallel()
	id := llm.NewProviderID()
	for _, tc := range []struct {
		action   op.Command
		admitted string
		reason   domain.WakeupReason
	}{
		{
			&op.ConfigCommand{
				ProviderID: id, Model: "next", ReasoningEffort: llm.ReasoningEffortHigh,
				ThinkingBudgetTokens: new(2048), ServiceTier: new(llm.ServiceTierDefault), Resume: new(true),
			},
			`{"command":{"kind":"config","provider_id":"` + id.String() + `","model":"next","reasoning_effort":"high","thinking_budget_tokens":2048,"service_tier":"default","resume":true}}`,
			domain.WakeupReasonSwitchLLM,
		},
		{&op.ConfigCommand{Model: "next", Resume: new(false)}, `{"command":{"kind":"config","model":"next","resume":false}}`, domain.WakeupReasonSwitchLLM},
		{&op.ConfigCommand{ServiceTier: new(llm.ServiceTierPriority), Resume: new(false)}, `{"command":{"kind":"config","service_tier":"priority","resume":false}}`, domain.WakeupReasonSwitchLLM},
		{&op.CompactCommand{Resume: new(false)}, `{"command":{"kind":"compact","resume":false}}`, domain.WakeupReasonCompact},
		{&op.ResumeCommand{}, `{"command":{"kind":"resume"}}`, domain.WakeupReasonResume},
		{&op.ProgressCommand{Text: "working"}, `{"command":{"kind":"progress","text":"working"}}`, domain.WakeupReasonSteer},
	} {
		cmd, err := NewCommand(tc.action)
		if err != nil {
			t.Fatal(err)
		}
		retry, err := json.Marshal(Input{Command: &cmd})
		if err != nil || string(retry) != tc.admitted {
			t.Fatalf("%T retry: %s, %v; want %s", tc.action, retry, err, tc.admitted)
		}
		var in Input
		if err = json.Unmarshal([]byte(tc.admitted), &in); err != nil || !reflect.DeepEqual(in.Command, &cmd) {
			t.Fatalf("%T decode: %+v, %v", tc.action, in, err)
		}
		if reason, err := WakeupReason(*in.Command); err != nil || reason != tc.reason {
			t.Fatalf("%T dispatch: %q, %v", tc.action, reason, err)
		}
	}
}

func TestAuthoredProgressNeverBecomesASystemNotice(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"step", "History reverted.", "History reverted. ", "History reverted"} {
		note, err := ProgressNote(text)
		if err != nil || note.Message != text || note.ExcludedFromTrim() || (note.SystemNotice == domain.NoticeNormal) != (text == "History reverted.") {
			t.Fatalf("authored %q became %+v: %v", text, note, err)
		}
	}
}

func TestRecoveredAskEnvelope(t *testing.T) {
	t.Parallel()
	answer := &op.AnswerCommand{AskID: 1, ExpectedTurnClock: 4, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"q": {Skipped: true}}}}
	create := &op.CreateAskCommand{Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Continue?"}}}}
	cmd := &Command{Kind: CommandCreateAsk, CreateAsk: create}
	decode := func(input Input) (Input, error) {
		t.Helper()
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := DecodeTurnControl(store.TurnControl{ExpectedTurnClock: 4, Payload: string(data)})
		return out, err
	}
	if in, err := decode(Input{Answer: answer}); err != nil || !in.IsInput() || in.IsFollowUp() {
		t.Fatalf("recovered opening answer: %v", err)
	}
	if in, err := decode(Input{Answer: answer, Predecessor: "owner"}); err != nil || !in.IsFollowUp() || !in.Answer.Response.Answers["q"].Skipped {
		t.Fatalf("recovered follow-up: %v", err)
	}
	if in, err := decode(Input{Command: cmd}); err != nil || in.IsInput() || !reflect.DeepEqual(in.Command, cmd) {
		t.Fatalf("recovered creation: %v", err)
	}
	for i, input := range []Input{
		{Answer: &op.AnswerCommand{ExpectedTurnClock: 4}},
		{Answer: &op.AnswerCommand{AskID: 1, ExpectedTurnClock: 3, Response: answer.Response}},
		{Answer: answer, Text: "also text"},
		{Answer: answer, Text: " "},
		{Answer: answer, Attachments: []op.Attachment{{Kind: "file", Name: "note.txt", StorageKey: "chat/note"}}},
		{Answer: answer, Command: cmd},
		{Answer: answer, Actor: uuid.NewV7()},
		{Answer: answer, Conversation: uuid.NewV7()},
		{Answer: answer, Settings: &domain.LlmSettingsSnapshotPayload{}},
		{Command: cmd, Predecessor: "owner"},
		{Command: cmd, Text: "also text"},
		{Command: &Command{Kind: CommandCreateAsk}},
		{Command: &Command{Kind: CommandResume, CreateAsk: create}},
	} {
		if _, err := decode(input); err == nil {
			t.Errorf("accepted invalid queue envelope %d", i)
		}
	}
}

func TestWakePreservesTighterDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}

		// 1. Existing tighter deadline is preserved verbatim (never reset to 5s).
		tightCtx, tightCancel := context.WithTimeout(t.Context(), 1200*time.Millisecond)
		defer tightCancel()
		wantDL, _ := tightCtx.Deadline()
		var gotDL time.Time
		if err := Wake(tightCtx, func(dCtx context.Context, _ domain.WakeupRequest) error {
			gotDL, _ = dCtx.Deadline()
			return nil
		}, key, domain.WakeupReasonHandoff); err != nil {
			t.Fatalf("Wake(tightCtx): %v", err)
		}
		if !gotDL.Equal(wantDL) {
			t.Fatalf("Wake reset deadline: got %v, want %v", gotDL, wantDL)
		}

		// 2. Expired deadline returns immediately without invoking enqueue.
		time.Sleep(1500 * time.Millisecond)
		called := false
		if err := Wake(tightCtx, func(context.Context, domain.WakeupRequest) error {
			called = true
			return nil
		}, key, domain.WakeupReasonHandoff); !errors.Is(err, context.DeadlineExceeded) || called {
			t.Fatalf("Wake(expired) = %v (called=%t), want DeadlineExceeded without enqueue", err, called)
		}

		// 3. Canceled caller with future deadline detaches cancel while preserving <= 5s bound.
		canceledCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		cancel()
		var detachedRemaining time.Duration
		if err := Wake(canceledCtx, func(dCtx context.Context, _ domain.WakeupRequest) error {
			if dCtx.Err() != nil {
				t.Fatalf("expected detached context, got err=%v", dCtx.Err())
			}
			dl, ok := dCtx.Deadline()
			if !ok {
				t.Fatal("missing deadline on detached wake")
			}
			detachedRemaining = time.Until(dl)
			return nil
		}, key, domain.WakeupReasonSteer); err != nil {
			t.Fatalf("Wake(canceledCtx): %v", err)
		}
		if detachedRemaining <= 0 || detachedRemaining > 2*time.Second {
			t.Fatalf("detached wake remaining = %v, want in (0, 2s]", detachedRemaining)
		}

		// 4. Mid-flight caller cancellation under a <= 5s deadline does not abort dispatch
		// and keeps the exact original deadline instead of resetting to 5s.
		midCtx, midCancel := context.WithTimeout(t.Context(), 1200*time.Millisecond)
		defer midCancel()
		midWantDL, _ := midCtx.Deadline()
		if err := Wake(midCtx, func(dCtx context.Context, _ domain.WakeupRequest) error {
			midCancel()
			if dCtx.Err() != nil {
				t.Fatalf("mid-flight caller cancel aborted Wake dispatch: %v", dCtx.Err())
			}
			dl, ok := dCtx.Deadline()
			if !ok || !dl.Equal(midWantDL) {
				t.Fatalf("mid-flight Wake deadline = (%v, %t), want %v", dl, ok, midWantDL)
			}
			time.Sleep(1300 * time.Millisecond)
			if !errors.Is(dCtx.Err(), context.DeadlineExceeded) {
				t.Fatalf("expected original deadline to expire after 1.3s, got %v", dCtx.Err())
			}
			return nil
		}, key, domain.WakeupReasonSteer); err != nil {
			t.Fatalf("Wake(midCtx): %v", err)
		}
	})
}

func TestQueuedCommandPreservesIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		build  func(*bool) op.Command
		prefix string
	}{
		{func(resume *bool) op.Command { return &op.ConfigCommand{Model: "next", Resume: resume} }, `{"command":{"kind":"config","model":"next"`},
		{func(resume *bool) op.Command { return &op.CompactCommand{Resume: resume} }, `{"command":{"kind":"compact"`},
	} {
		for _, intent := range []struct {
			resume *bool
			suffix string
		}{{nil, `}}`}, {new(true), `,"resume":true}}`}, {new(false), `,"resume":false}}`}} {
			cmd, err := NewCommand(tc.build(intent.resume))
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(Input{Command: &cmd})
			if err != nil || string(payload) != tc.prefix+intent.suffix {
				t.Fatalf("queued %s, %v", payload, err)
			}
			in, system, err := DecodeTurnControl(store.TurnControl{ExpectedTurnClock: 1, Payload: string(payload)})
			if err != nil || system || !reflect.DeepEqual(in.Command, &cmd) {
				t.Fatalf("decoded %s as %+v, %v", payload, in.Command, err)
			}
		}
	}
	for _, kind := range []string{CommandResume, CommandProgress} {
		if _, err := WakeupReason(Command{Kind: kind, Resume: new(false)}); err == nil {
			t.Errorf("%s accepted a resume choice", kind)
		}
	}
}
