package domain_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type embeddedUnregisteredPayload struct {
	domain.CompletedSuccessPayload
}

type wrappedNilEmbeddedPayload struct {
	*domain.UserMessagePayload
}

func (embeddedUnregisteredPayload) PayloadType() string { return "unregistered.custom" }

func TestCommitPayloadRoundTripAllTypes(t *testing.T) {
	subID := public.NewSessionID()
	openaiProvID := llm.NewProviderID()
	geminiProvID := llm.NewProviderID()
	acpProvID := llm.NewProviderID()
	exitZero := int32(0)
	tok100 := int64(100)
	tok50 := int64(50)
	tok20 := int64(20)
	tok150 := int64(150)
	ctxWin := int64(200000)
	lastDispatched := int64(12)
	upperBound := int64(9)
	timeoutAt := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	answeredAt := time.Date(2026, 12, 22, 10, 5, 0, 0, time.UTC)
	samplePart := domain.MessagePart{
		Type:     domain.MessagePartTypeText,
		Text:     "check timeout config",
		Metadata: jsontext.Value(`{"lang":"zh","nested":[1,true]}`),
	}
	cwd := &domain.WorkspaceCwd{EnvironmentID: "env_local", Path: "/workspace/app"}
	items := []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"hi"}}`)}

	payloads := []domain.CommitPayload{
		domain.UserMessagePayload{Parts: []domain.MessagePart{samplePart}},
		domain.AskUserAnsweredPayload{AskID: 7, Questions: jsontext.Value(`[{"id":"q1"}]`), Answer: jsontext.Value(`{"choice":"option_a"}`)},
		domain.SchedulePayload{ScheduleID: "sched_1", Message: "run daily check", Metadata: jsontext.Value(`{"tz":"UTC"}`)},
		domain.SchedulePayload{ScheduleID: "sched_2", Description: "Daily digest", Message: "summarize updates"},
		domain.ImEventPayload{Source: "slack", EventID: "ev_1", Parts: []domain.MessagePart{samplePart}},
		domain.SubagentCompletedPayload{SubagentID: subID, Outcome: domain.CompletionOutcomeSuccess, CompletionEventID: "agent:42:completed", Summary: "done"},
		domain.SubagentAskPayload{SubagentID: subID, AskID: 2, ExpectedEpoch: 3, Questions: jsontext.Value(`[{"id":"q1"}]`)},
		domain.TurnAbortedPayload{AbortReason: domain.AbortReasonCancelled, Message: "aborted by operator", RawStopReason: "stop_requested"},
		domain.ProgressNotePayload{Message: "verifying schema"},
		domain.ProgressNotePayload{Message: "History reverted.", SystemNotice: domain.NoticeSystem},
		domain.SubagentCreatedPayload{SubagentID: subID, Role: "reviewer", ChildName: "audit-worker", Prompt: "review diff"},
		domain.CompactionRejectedPayload{Reason: "unsupported by acp client"},
		domain.FailureNoticePayload{Message: "cancelled by user", Cancelled: true},
		domain.AssistantCommentaryPayload{Parts: []domain.MessagePart{samplePart}, ProviderItem: jsontext.Value(`{"opaque_id":"item_1"}`)},
		domain.AssistantFinalPayload{Parts: []domain.MessagePart{samplePart}, ProviderItem: jsontext.Value(`{"finish":"stop"}`)},
		domain.CompactionSummaryPayload{Summary: "ctx summary", RetainedItems: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"note"}}`)}},
		domain.CompactionSwitchRepairPayload{Protocol: llm.ProtocolResponses, Items: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"hi"}}`)}},
		domain.CompactionSwitchPrunePayload{Protocol: llm.ProtocolMessages, Items: items},
		domain.CompactionSwitchPrunePayload{Protocol: llm.ProtocolMessages, Items: items, UnansweredAt: new(0)},
		domain.CompactionSwitchPrunePayload{Protocol: llm.ProtocolMessages, Items: items, UnansweredAt: new(1)},
		domain.CompactionHandoffPayload{ThroughCommitIndex: 8, ThroughPartIndex: 1, Summary: "handoff", RetainedItems: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"keep"}}`)}},
		domain.ContinuationGeminiPayload{ProviderID: geminiProvID, InteractionID: "int_123", Model: "gemini-2.5-flash"},
		domain.ContinuationACPPayload{ProviderID: acpProvID, ExternalSessionID: "ext_1", Cwd: cwd, LastDispatchedCommitIndex: &lastDispatched},
		domain.ContinuationInvalidPayload{Reason: "revert", HistoryUpperBound: &upperBound},
		domain.CompletedSuccessPayload{},
		domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, AbortReason: domain.AbortReasonCancelled, Message: "stop requested", StopCommandID: "stop_1"},
		domain.ResumePayload{Reason: domain.ResumeReasonHandoff},
		domain.CompletedToolPayload{
			Call:   domain.ToolCall{InstanceID: "inst_1", CallID: "call_1", Name: "run_cmd", Arguments: jsontext.Value(`{"cmd":"ls"}`), Raw: jsontext.Value(`{"sig":"abc"}`)},
			Result: domain.ToolResult{Output: jsontext.Value(`{"stdout":"ok"}`), IsError: false},
		},
		domain.ExecutionUpdatedPayload{WorkspaceID: "ws_1", ExecutionID: "exec_9", Status: "outcome_unknown"},
		domain.ExecutionUpdatedPayload{WorkspaceID: "ws_1", ExecutionID: "exec_9", Status: "finished", ExitCode: &exitZero, Output: "done"},
		domain.DynamicEventObservedPayload{EventID: "ev_99", Payload: jsontext.Value(`{"ok":true}`)},
		domain.AwaitTimedOutPayload{CallID: "aw_1", EventIDs: []string{"ev_1"}, Message: "timed out"},
		domain.ReasoningPayload{ID: "rs_1", Protocol: llm.ProtocolGeminiInteractions, VisibleText: "thinking", Signature: "sig_abc", Raw: jsontext.Value(`{"thought_signature":"enc=="}`)},
		domain.ReasoningPayload{ID: "rs_enc", Protocol: llm.ProtocolResponses, EncryptedContent: "enc_blob_1"},
		domain.WorkUnknownPayload{Protocol: llm.ProtocolMessages, Raw: jsontext.Value(`{"type":"server_tool_use","x":42}`)},
		domain.LlmSettingsSnapshotPayload{ProviderID: openaiProvID, Protocol: llm.ProtocolResponses, Model: "gpt-5", ReasoningEffort: llm.ReasoningEffortHigh, Cwd: cwd},
		domain.LlmSettingsSnapshotPayload{ProviderID: acpProvID, Protocol: llm.ProtocolACP, Cwd: cwd, ACPConfigOverrides: map[string]string{"mode": "code"}},
		domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{}},
		domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{
			{
				InstanceID:       "inst_2",
				CallID:           "call_2",
				Name:             "spawn_script",
				Kind:             domain.PendingCallKindAwaitExecution,
				ItemID:           "fc_2",
				WorkspaceID:      "ws_1",
				ExecutionID:      "exec_2",
				DispatchID:       "dispatch_2",
				TimeoutAt:        &timeoutAt,
				ImmediateOutcome: jsontext.Value(`{"status":"outcome_unknown"}`),
				AwaitMeta:        jsontext.Value(`{"timeout_s":30}`),
			},
		}},
		domain.AskUserSnapshotPayload{Entries: []domain.AskUserEntry{}},
		domain.AskUserSnapshotPayload{Entries: []domain.AskUserEntry{
			{
				AskID:        3,
				Status:       domain.AskUserStatusPending,
				DeliveryMode: domain.AskUserDeliverySteerTurn,
				Source:       domain.AskUserSourceBuiltin,
				Questions:    jsontext.Value(`[{"id":"confirm"}]`),
			},
			{
				AskID:        4,
				Status:       domain.AskUserStatusAnswered,
				DeliveryMode: domain.AskUserDeliverySynchronousCLI,
				Source:       domain.AskUserSourceACPNative,
				Questions:    jsontext.Value(`[{"id":"q2"}]`),
				Answer:       &domain.AskUserAnswer{Response: jsontext.Value(`{"ok":true}`), AnsweredAt: answeredAt, ResolvedEpoch: 1},
			},
		}},
		domain.ProviderRequestLogPayload{ProviderID: openaiProvID, Protocol: llm.ProtocolResponses, Model: "gpt-5", InputTokens: &tok100, OutputTokens: &tok50, CachedTokens: &tok20, TotalTokens: &tok150, ContextWindowTokens: &ctxWin, DurationMS: 420, TTFTMS: 90},
		domain.ProviderRequestLogPayload{ProviderID: acpProvID, Protocol: llm.ProtocolACP, ContextWindowTokens: &ctxWin},
		domain.RetryLogPayload{Attempt: 2, BackoffMS: 1000, Reason: "rate_limited", RecoveryScope: "prompt"},
		domain.DiagnosticLogPayload{Code: "acp.reconnect", Message: "reconnected"},
		domain.ResponsesObservationPayload{LogicalRequestID: "req_1", Outcome: "success", Diagnostics: jsontext.Value(`{"attempts":1}`)},
		domain.GeminiModelStepsPayload{InteractionID: "int_1", Steps: []jsontext.Value{jsontext.Value(`{"type":"thought","signature":"sig1"}`)}},
	}

	seenCategories := make(map[domain.CommitType]bool, 29)
	for _, in := range payloads {
		ct, raw, err := domain.MarshalCommitPayload(in)
		if err != nil {
			t.Fatalf("MarshalCommitPayload(%T) error: %v", in, err)
		}
		seenCategories[ct] = true
		if !ct.IsValid() {
			t.Fatalf("CommitType %q reported invalid", ct)
		}

		// Verify flat JSON object with exact top-level "type" discriminator and no nested "Body" wrapper.
		var obj map[string]jsontext.Value
		if unmarshalErr := json.Unmarshal(raw, &obj); unmarshalErr != nil {
			t.Fatalf("encoded JSON for %T invalid: %v", in, unmarshalErr)
		}
		if _, hasBody := obj["Body"]; hasBody {
			t.Fatalf("encoded JSON for %T must be flat without wrapper Body key: %s", in, string(raw))
		}
		var wireType string
		if typeErr := json.Unmarshal(obj["type"], &wireType); typeErr != nil || wireType != in.PayloadType() {
			t.Fatalf("wire type for %T = %q (err=%v), want %q (json=%s)", in, wireType, typeErr, in.PayloadType(), string(raw))
		}

		out, err := domain.UnmarshalCommitPayload(ct, raw)
		if err != nil {
			t.Fatalf("UnmarshalCommitPayload(%s) error: %v", ct, err)
		}
		if !reflect.DeepEqual(out, in) {
			t.Fatalf("round-trip mismatch for %T:\ngot:  %#v\nwant: %#v", in, out, in)
		}
		// Legacy coarse parent categories must remain decodable for historical rows.
		if parent := ct.ParentCategory(); parent != ct {
			legacyOut, legacyErr := domain.UnmarshalCommitPayload(parent, raw)
			if legacyErr != nil {
				t.Fatalf("legacy UnmarshalCommitPayload(%s) for %T error: %v", parent, in, legacyErr)
			}
			if !reflect.DeepEqual(legacyOut, in) {
				t.Fatalf("legacy round-trip mismatch for %T:\ngot:  %#v\nwant: %#v", in, legacyOut, in)
			}
		}
	}

	if len(seenCategories) != 29 {
		t.Fatalf("covered %d commit categories, want all 29", len(seenCategories))
	}
}

func TestSnapshotNilSlicesAlwaysSerializeAsEmptyArrays(t *testing.T) {
	_, pendingRaw, err := domain.MarshalCommitPayload(domain.PendingToolsSnapshotPayload{Calls: nil})
	if err != nil {
		t.Fatalf("marshal empty PendingTools failed: %v", err)
	}
	if !bytes.Contains(pendingRaw, []byte(`"calls":[]`)) {
		t.Fatalf("empty PendingTools must serialize explicit calls:[], got %s", string(pendingRaw))
	}
	_, askRaw, err := domain.MarshalCommitPayload(domain.AskUserSnapshotPayload{Entries: nil})
	if err != nil {
		t.Fatalf("marshal empty AskUser failed: %v", err)
	}
	if !bytes.Contains(askRaw, []byte(`"entries":[]`)) {
		t.Fatalf("empty AskUser must serialize explicit entries:[], got %s", string(askRaw))
	}
}

func TestPendingToolCallExtraUnknownFieldPreservation(t *testing.T) {
	raw := []byte(`{"type":"Snapshot.PendingTools","calls":[{"instance_id":"inst_1","call_id":"c1","name":"tool_x","future_flag":true,"future_obj":{"n":7}}]}`)
	decoded, err := domain.UnmarshalCommitPayload(domain.CommitTypeSnapshotPendingTools, raw)
	if err != nil {
		t.Fatalf("unmarshal with unknown fields failed: %v", err)
	}
	snap, ok := decoded.(domain.PendingToolsSnapshotPayload)
	if !ok {
		t.Fatalf("unexpected decoded type %T", decoded)
	}
	if len(snap.Calls) != 1 {
		t.Fatalf("calls len = %d, want 1", len(snap.Calls))
	}
	_, reEncoded, err := domain.MarshalCommitPayload(snap)
	if err != nil {
		t.Fatalf("re-marshal with Extra failed: %v", err)
	}
	if !strings.Contains(string(reEncoded), `"future_flag":true`) || !strings.Contains(string(reEncoded), `"future_obj":{"n":7}`) {
		t.Fatalf("unknown fields dropped on round-trip: %s", string(reEncoded))
	}
	// Exact-record Equal must distinguish Extra fields.
	same := snap.Calls[0]
	different := snap.Calls[0]
	different.Extra = nil
	if !snap.Calls[0].Equal(same) {
		t.Fatal("PendingToolCall.Equal returned false for identical record")
	}
	if snap.Calls[0].Equal(different) {
		t.Fatal("PendingToolCall.Equal must distinguish records differing in Extra fields")
	}
}

func TestSanitizeJSONForPostgres(t *testing.T) {
	p := domain.CompletedToolPayload{
		Call: domain.ToolCall{InstanceID: "inst_1", CallID: "c1", Name: "run_cmd"},
		Result: domain.ToolResult{
			Output: jsontext.Value(`{"out":"hello\u0000world","literal":"\\u0000","k\u0000ey":"val"}`),
		},
	}
	_, raw, err := domain.MarshalCommitPayload(p)
	if err != nil {
		t.Fatalf("MarshalCommitPayload with NUL failed: %v", err)
	}
	if bytes.Contains(raw, []byte(`\u0000`)) && !bytes.Contains(raw, []byte(`\\u0000`)) {
		t.Fatalf("unescaped \\u0000 survived sanitization: %s", string(raw))
	}
	decoded, err := domain.UnmarshalCommitPayload(domain.CommitTypeWorkCompletedTool, raw)
	if err != nil {
		t.Fatalf("unmarshal sanitized payload failed: %v", err)
	}
	completed, ok := decoded.(domain.CompletedToolPayload)
	if !ok {
		t.Fatalf("unexpected decoded type %T", decoded)
	}
	var obj map[string]string
	if err := json.Unmarshal(completed.Result.Output, &obj); err != nil {
		t.Fatalf("decode output object: %v", err)
	}
	if obj["out"] != "hello\uFFFDworld" {
		t.Fatalf("sanitized value = %q, want %q", obj["out"], "hello\uFFFDworld")
	}
	if obj["literal"] != `\u0000` {
		t.Fatalf("literal escaped backslash corrupted: got %q, want %q", obj["literal"], `\u0000`)
	}
	if obj["k\uFFFDey"] != "val" {
		t.Fatalf("sanitized object key missing: %+v", obj)
	}
}

func TestCommitPayloadValidationRejectsNullAndInvalidShapes(t *testing.T) {
	validProvID := llm.NewProviderID()
	invalidPayloads := []struct {
		name    string
		payload domain.CommitPayload
	}{
		{name: "null ask answer", payload: domain.AskUserAnsweredPayload{AskID: 1, Questions: jsontext.Value(`[{"id":"q1"}]`), Answer: jsontext.Value("null")}},
		{name: "null work_unknown raw", payload: domain.WorkUnknownPayload{Protocol: llm.ProtocolResponses, Raw: jsontext.Value("null")}},
		{name: "work_unknown missing protocol", payload: domain.WorkUnknownPayload{Raw: jsontext.Value(`{"x":1}`)}},
		{name: "work_unknown invalid protocol", payload: domain.WorkUnknownPayload{Protocol: llm.Protocol("unknown"), Raw: jsontext.Value(`{"x":1}`)}},
		{name: "null reasoning raw with empty text", payload: domain.ReasoningPayload{Protocol: llm.ProtocolResponses, Raw: jsontext.Value("null")}},
		{name: "reasoning invalid protocol", payload: domain.ReasoningPayload{Protocol: llm.Protocol("unknown"), VisibleText: "plan"}},
		{name: "null assistant provider_item with no parts", payload: domain.AssistantFinalPayload{ProviderItem: jsontext.Value("null")}},
		{name: "empty compaction summary", payload: domain.CompactionSummaryPayload{}},
		{name: "empty compaction switch_repair items", payload: domain.CompactionSwitchRepairPayload{}},
		{name: "compaction switch_repair invalid protocol", payload: domain.CompactionSwitchRepairPayload{Protocol: llm.Protocol("unknown"), Items: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"hi"}}`)}}},
		{name: "compaction switch_prune invalid protocol", payload: domain.CompactionSwitchPrunePayload{Protocol: llm.Protocol("unknown"), Items: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"hi"}}`)}}},
		{name: "zero handoff commit index", payload: domain.CompactionHandoffPayload{ThroughCommitIndex: 0}},
		{name: "settings missing provider_id", payload: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses, Model: "gpt-5"}},
		{name: "settings missing protocol", payload: domain.LlmSettingsSnapshotPayload{ProviderID: validProvID, Model: "gpt-5"}},
		{name: "settings invalid protocol", payload: domain.LlmSettingsSnapshotPayload{ProviderID: validProvID, Protocol: llm.Protocol("unknown"), Model: "gpt-5"}},
		{name: "settings non-acp with acp_config_overrides", payload: domain.LlmSettingsSnapshotPayload{ProviderID: validProvID, Protocol: llm.ProtocolResponses, Model: "gpt-5", ACPConfigOverrides: map[string]string{"a": "b"}}},
		{name: "settings invalid reasoning_effort", payload: domain.LlmSettingsSnapshotPayload{ProviderID: validProvID, Protocol: llm.ProtocolResponses, Model: "gpt-5", ReasoningEffort: "extreme"}},
		{name: "non-acp settings missing model", payload: domain.LlmSettingsSnapshotPayload{ProviderID: validProvID, Protocol: llm.ProtocolResponses}},
		{name: "gemini continuation missing provider_id", payload: domain.ContinuationGeminiPayload{InteractionID: "int_1"}},
		{name: "non-acp log missing model", payload: domain.ProviderRequestLogPayload{Protocol: llm.ProtocolMessages}},
		{name: "log invalid protocol", payload: domain.ProviderRequestLogPayload{Protocol: llm.Protocol("unknown"), Model: "deepseek-chat"}},
		{name: "dispatch without execution", payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{InstanceID: "inst_1", CallID: "c1", Name: "spawn_script", Kind: domain.PendingCallKindStartExecution, WorkspaceID: "ws_1", DispatchID: "d1"}}}},
		{name: "update without workspace", payload: domain.ExecutionUpdatedPayload{ExecutionID: "exec_1"}},
		{name: "update without execution", payload: domain.ExecutionUpdatedPayload{WorkspaceID: "ws_1"}},
		{name: "unknown outcome with exit code", payload: domain.ExecutionUpdatedPayload{WorkspaceID: "ws_1", ExecutionID: "exec_1", Status: "outcome_unknown", ExitCode: new(int32)}},
		{name: "non-await with await_meta", payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{InstanceID: "inst_1", CallID: "c1", Name: "t", AwaitMeta: jsontext.Value(`{"x":1}`)}}}},
		{name: "pending ask with answer", payload: domain.AskUserSnapshotPayload{Entries: []domain.AskUserEntry{{AskID: 1, Status: domain.AskUserStatusPending, Questions: jsontext.Value(`[]`), Answer: &domain.AskUserAnswer{Response: jsontext.Value(`{}`)}}}}},
	}
	for _, tc := range invalidPayloads {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := domain.MarshalCommitPayload(tc.payload); err == nil {
				t.Fatalf("expected MarshalCommitPayload error for %s", tc.name)
			}
		})
	}
}

func TestCommitPayloadMismatchAndForwardCompat(t *testing.T) {
	_, raw, err := domain.MarshalCommitPayload(domain.CompletedSuccessPayload{})
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	if _, mismatchErr := domain.UnmarshalCommitPayload(domain.CommitTypeResume, raw); mismatchErr == nil {
		t.Fatal("expected mismatch error when commit_type disagrees with payload.type")
	}

	futureRaw := []byte(`{"type":"IndexEvent.NoSteer.FutureMilestone","seq":9}`)
	decoded, err := domain.UnmarshalCommitPayload(domain.CommitTypeIndexEventNoSteer, futureRaw)
	if err != nil {
		t.Fatalf("forward-compatible read failed: %v", err)
	}
	rp, ok := decoded.(domain.RawPayload)
	if !ok || rp.PayloadType() != "IndexEvent.NoSteer.FutureMilestone" || string(rp.Raw) != string(futureRaw) {
		t.Fatalf("unexpected RawPayload: %#v", decoded)
	}
	if _, _, marshalErr := domain.MarshalCommitPayload(rp); marshalErr == nil {
		t.Fatal("expected RawPayload marshal/write to fail validation")
	}
	if _, mismatchErr := domain.UnmarshalCommitPayload(domain.CommitTypeWorkEvent, futureRaw); mismatchErr == nil {
		t.Fatal("expected error when unknown payload.type prefix disagrees with commit_type")
	}

	// Fine-grained commit_type must reject a sibling subtype payload.
	_, schedRaw, err := domain.MarshalCommitPayload(domain.SchedulePayload{ScheduleID: "s1", Message: "ping"})
	if err != nil {
		t.Fatalf("marshal schedule error: %v", err)
	}
	if _, siblingErr := domain.UnmarshalCommitPayload(domain.CommitTypeIndexEventSteerUserMessage, schedRaw); siblingErr == nil {
		t.Fatal("expected mismatch error when fine-grained commit_type disagrees with payload.type")
	}
	if _, legacyErr := domain.UnmarshalCommitPayload(domain.CommitTypeIndexEventSteer, schedRaw); legacyErr != nil {
		t.Fatalf("expected legacy coarse parent commit_type to decode schedule payload: %v", legacyErr)
	}
}

func TestNativeJSONRoundTripOrReject(t *testing.T) {
	for _, text := range []string{"", `\u0000`, "\uFFFD", "\x00"} {
		args, err := json.Marshal(map[string]string{text: text})
		if err != nil {
			t.Fatal(err)
		}
		call := domain.PendingToolCall{InstanceID: "i", CallID: "c", Name: "f", Arguments: args}
		for _, p := range []domain.CommitPayload{
			domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}},
			domain.CompletedToolPayload{Call: call.ToolCall()},
		} {
			kind, data, encErr := domain.MarshalCommitPayload(p)
			if domain.SanitizeTextForPostgres(text) != text {
				if !errors.Is(encErr, domain.ErrNativeNUL) || data != nil {
					t.Fatalf("%T: lossy encoding was not rejected", p)
				}
				continue
			}
			got, decErr := domain.UnmarshalCommitPayload(kind, data)
			if encErr != nil || decErr != nil || !reflect.DeepEqual(got, p) {
				t.Fatalf("%T: native JSON did not round trip", p)
			}
		}
	}
	if _, err := domain.SanitizeJSONForPostgres([]byte(`{"\u0000":1,"\ufffd":2}`)); !errors.Is(err, jsontext.ErrDuplicateName) {
		t.Fatal("non-injective key mapping must fail")
	}
}

func TestAgentStateTransitionsAndResumeMerge(t *testing.T) {
	if got := (domain.AgentState{Stage: domain.StateStageAssistantFinal}).AtSafePoint().Stage; got != domain.StateStageCompletedSuccess {
		t.Fatalf("AssistantFinal.AtSafePoint() = %q, want completed_success", got)
	}
	if got := (domain.AgentState{Stage: domain.StateStageCompacted}).AtSafePoint().Stage; got != domain.StateStageCompletedSuccess {
		t.Fatalf("Compacted.AtSafePoint() = %q, want completed_success", got)
	}
	if got := (domain.AgentState{Stage: domain.StateStageToolPending}).AtSafePoint().Stage; got != domain.StateStageToolPending {
		t.Fatalf("ToolPending.AtSafePoint() = %q, want tool_pending", got)
	}

	if !(domain.AgentState{Stage: domain.StateStageAwaitPending}).CanPark(true) {
		t.Fatal("AwaitPending without immediate_outcome and with empty controls must be parkable")
	}
	awaitWithOutcome := domain.AgentState{
		Stage: domain.StateStageAwaitPending,
		PendingCalls: []domain.PendingToolCall{{
			InstanceID:       "inst_aw1",
			CallID:           "aw1",
			Name:             "await_event",
			Kind:             domain.PendingCallKindAwaitEvent,
			WorkspaceID:      "ws_1",
			ExecutionID:      "exec_1",
			DispatchID:       "d1",
			ImmediateOutcome: jsontext.Value(`{"event":"ready"}`),
		}},
	}
	if awaitWithOutcome.CanPark(true) {
		t.Fatal("AwaitPending with immediate_outcome must NOT be parkable")
	}
	if (domain.AgentState{Stage: domain.StateStageCompletedSuccess}).CanPark(false) {
		t.Fatal("non-empty controls must not be parkable")
	}
	if (domain.AgentState{Stage: domain.StateStageToolPending}).CanPark(true) {
		t.Fatal("ToolPending must not be parkable")
	}

	// CanRequestLLM must require durable Resume instead of bypassing from terminal states.
	if (domain.AgentState{Stage: domain.StateStageCompletedFailure}).CanRequestLLM() {
		t.Fatal("CompletedFailure must require durable Resume before CanRequestLLM")
	}
	if (domain.AgentState{Stage: domain.StateStageCompletedSuccess}).CanRequestLLM() {
		t.Fatal("CompletedSuccess must require durable Resume before CanRequestLLM")
	}
	if !(domain.AgentState{Stage: domain.StateStageResuming}).CanRequestLLM() {
		t.Fatal("Resuming must allow CanRequestLLM")
	}
	if !(domain.AgentState{Stage: domain.StateStageCompletedFailure}).CanResume(domain.ResumeReasonUserRequest) {
		t.Fatal("CompletedFailure must allow UserRequest resume")
	}
	if (domain.AgentState{Stage: domain.StateStageCompletedFailure}).CanResume(domain.ResumeReasonRecovery) {
		t.Fatal("CompletedFailure must not allow Recovery resume")
	}
	for _, blocked := range []domain.StateStage{domain.StateStageEmpty, domain.StateStageAwaitPending, domain.StateStageAssistantFinal, domain.StateStageCompacted} {
		if (domain.AgentState{Stage: blocked}).CanResume(domain.ResumeReasonUserRequest) {
			t.Fatalf("stage %s must not accept Resume directly", blocked)
		}
	}
	// PendingToolCall.Equal must distinguish integers beyond 2^53 without IEEE-754 float64 precision loss.
	bigA := domain.PendingToolCall{InstanceID: "inst_1", CallID: "c1", Name: "op", Arguments: jsontext.Value(`{"id":9007199254740992}`)}
	bigB := domain.PendingToolCall{InstanceID: "inst_1", CallID: "c1", Name: "op", Arguments: jsontext.Value(`{"id":9007199254740993}`)}
	bigASame := domain.PendingToolCall{InstanceID: "inst_1", CallID: "c1", Name: "op", Arguments: jsontext.Value(`{ "id" : 9007199254740992 }`)}
	if bigA.Equal(bigB) {
		t.Fatal("PendingToolCall.Equal must not conflate distinct integers beyond 2^53")
	}
	if !bigA.Equal(bigASame) {
		t.Fatal("PendingToolCall.Equal must normalize formatting for identical >2^53 integers")
	}

	reasons := []domain.ResumeReason{"", domain.ResumeReasonRecovery, domain.ResumeReasonUserRequest, domain.ResumeReasonHandoff}
	for i, a := range reasons {
		for j, b := range reasons {
			want := reasons[max(i, j)]
			if got := domain.MergeResumeReason(a, b); got != want {
				t.Fatalf("Merge(%q, %q) = %q, want %q", a, b, got, want)
			}
		}
	}
	if got := domain.MergeResumeReason(domain.ResumeReasonRecovery, domain.ResumeReason("unknown")); got != domain.ResumeReasonRecovery {
		t.Fatalf("Merge(Recovery, unknown) = %q, want recovery", got)
	}
}

func TestCommitPayloadPointerSafetyAndReadValidation(t *testing.T) {
	t.Parallel()

	var typedNil *domain.UserMessagePayload
	if _, _, err := domain.MarshalCommitPayload(typedNil); err == nil {
		t.Fatal("typed-nil *UserMessagePayload must fail without panicking")
	}
	if _, _, err := domain.MarshalCommitPayload(embeddedUnregisteredPayload{}); err == nil {
		t.Fatal("embedded payload with unregistered PayloadType must fail without panicking")
	}
	if _, _, err := domain.MarshalCommitPayload(wrappedNilEmbeddedPayload{}); err == nil {
		t.Fatal("struct embedding nil *UserMessagePayload must fail without panicking")
	}

	ct, raw, err := domain.MarshalCommitPayload(&domain.CompletedSuccessPayload{})
	if err != nil {
		t.Fatalf("non-nil pointer payload failed to marshal: %v", err)
	}
	if ct != domain.CommitTypeCompletedSuccess {
		t.Fatalf("pointer payload CommitType = %q, want %q", ct, domain.CommitTypeCompletedSuccess)
	}
	decoded, err := domain.UnmarshalCommitPayload(ct, raw)
	if err != nil {
		t.Fatalf("unmarshal pointer-encoded payload failed: %v", err)
	}
	if _, ok := decoded.(domain.CompletedSuccessPayload); !ok {
		t.Fatalf("decoded type = %T, want CompletedSuccessPayload", decoded)
	}

	invalidCases := []struct {
		name       string
		commitType domain.CommitType
		raw        string
	}{
		{
			name:       "duplicate pending tool call_id",
			commitType: domain.CommitTypeSnapshotPendingTools,
			raw:        `{"type":"Snapshot.PendingTools","calls":[{"instance_id":"inst_1","call_id":"c1","name":"a"},{"instance_id":"inst_2","call_id":"c1","name":"b"}]}`,
		},
		{
			name:       "missing calls array in pending snapshot",
			commitType: domain.CommitTypeSnapshotPendingTools,
			raw:        `{"type":"Snapshot.PendingTools"}`,
		},
		{
			name:       "missing entries array in ask snapshot",
			commitType: domain.CommitTypeSnapshotAskUser,
			raw:        `{"type":"Snapshot.AskUser"}`,
		},
		{
			name:       "unrecognized resume reason",
			commitType: domain.CommitTypeResume,
			raw:        `{"type":"Resume","reason":"bogus"}`,
		},
		{
			name:       "unrecognized tool settlement kind",
			commitType: domain.CommitTypeWorkCompletedTool,
			raw:        `{"type":"Work.CompletedTool","instance_id":"i1","call_id":"c1","name":"fn","result":{"output":"ok"},"settlement_kind":"bogus"}`,
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := domain.UnmarshalCommitPayload(tc.commitType, []byte(tc.raw)); err == nil {
				t.Fatalf("expected read validation error for %s", tc.name)
			}
		})
	}
}

func TestStructuredToolSettlementKindAndFailureCancelIDRoundTrip(t *testing.T) {
	t.Parallel()

	for _, kind := range []domain.ToolSettlementKind{
		"",
		domain.SettlementExecuted,
		domain.SettlementCancelled,
		domain.SettlementInterrupted,
	} {
		in := domain.CompletedToolPayload{
			Call: domain.ToolCall{
				InstanceID: "inst-1",
				CallID:     "call-1",
				Name:       "lookup",
			},
			Result:         domain.ToolResult{Output: jsontext.Value(`"ok"`), IsError: kind == domain.SettlementExecuted},
			SettlementKind: kind,
		}
		ct, raw, err := domain.MarshalCommitPayload(in)
		if err != nil {
			t.Fatalf("marshal settlement_kind=%q: %v", kind, err)
		}
		out, err := domain.UnmarshalCommitPayload(ct, raw)
		if err != nil {
			t.Fatalf("unmarshal settlement_kind=%q: %v", kind, err)
		}
		got, ok := out.(domain.CompletedToolPayload)
		if !ok || got.SettlementKind != kind || got.Result.IsError != in.Result.IsError {
			t.Fatalf("round-trip settlement_kind=%q got %#v", kind, out)
		}
	}

	failIn := domain.CompletedFailurePayload{
		Kind:          domain.FailureKindCancelled,
		StopCommandID: "control:cmd-1",
		CancelID:      "stop-uuid-1",
		Message:       "stopped by user",
	}
	ct, raw, err := domain.MarshalCommitPayload(failIn)
	if err != nil {
		t.Fatalf("marshal CompletedFailurePayload: %v", err)
	}
	decoded, err := domain.UnmarshalCommitPayload(ct, raw)
	if err != nil {
		t.Fatalf("unmarshal CompletedFailurePayload: %v", err)
	}
	failOut, ok := decoded.(domain.CompletedFailurePayload)
	if !ok || failOut.StopCommandID != failIn.StopCommandID || failOut.CancelID != failIn.CancelID {
		t.Fatalf("round-trip failure got %#v, want %#v", decoded, failIn)
	}
}

func TestReasoningPayloadLegacyAndPrivateStateJSON(t *testing.T) {
	legacy, err := domain.UnmarshalCommitPayload(domain.CommitTypeWorkReasoning, []byte(`{"type":"Work.Reasoning","protocol":"responses","visible_text":"legacy"}`))
	if err != nil {
		t.Fatalf("unmarshal legacy reasoning: %v", err)
	}
	gotLegacy, ok := legacy.(domain.ReasoningPayload)
	if !ok || gotLegacy.VisibleText != "legacy" {
		t.Fatalf("legacy reasoning = %+v", legacy)
	}
	for _, tc := range []domain.ReasoningPayload{
		{Protocol: llm.ProtocolResponses, EncryptedContent: "enc"},
		{Protocol: llm.ProtocolGeminiInteractions, Signature: "sig"},
		{Protocol: llm.ProtocolMessages, RedactedData: "red"},
	} {
		_, raw, marshalErr := domain.MarshalCommitPayload(tc)
		if marshalErr != nil {
			t.Fatalf("marshal private-state reasoning %+v: %v", tc, marshalErr)
		}
		decoded, unmarshalErr := domain.UnmarshalCommitPayload(domain.CommitTypeWorkReasoning, raw)
		if unmarshalErr != nil {
			t.Fatalf("unmarshal private-state reasoning %s: %v", raw, unmarshalErr)
		}
		got, isReasoning := decoded.(domain.ReasoningPayload)
		if !isReasoning || got.VisibleText != "" {
			t.Fatalf("unexpected decoded reasoning = %+v, raw = %s", decoded, raw)
		}
	}
}
