package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"reflect"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const replayExecutionID = "exec_01h455vb4pex5vsknk084sn02q"

func TestUsageOutputCoverage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		output, total, reasoning *int64
		base                     int64
		covered                  bool
	}{
		{nil, nil, nil, 100, false},
		{nil, new(int64(100)), nil, 100, false},
		{nil, new(int64(102)), new(int64(3)), 100, false},
		{nil, new(int64(103)), new(int64(3)), 103, true},
		{new(int64(0)), nil, nil, 100, true},
		{new(int64(3)), new(int64(102)), nil, 103, true},
	} {
		log := domain.ProviderRequestLogPayload{InputTokens: new(int64(100)), OutputTokens: tc.output, TotalTokens: tc.total, ReasoningTokens: tc.reasoning}
		base, ok := usageBase(log)
		if !ok || base != tc.base || usageCoversOutput(log) != tc.covered {
			t.Errorf("usage base %d, valid %t, output covered %t; want %d, true, %t", base, ok, usageCoversOutput(log), tc.base, tc.covered)
		}
	}
}

func TestAssistantFilePreservesExplicitMediaKind(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"audio", "video"} {
		file := llm.ContentPart{Type: llm.ContentPartTypeFile, MediaType: kind, URL: "https://example.org/file"}
		parts, err := assistantParts(llm.MessageItem{Text: "AB", Parts: []llm.ContentPart{
			{Type: llm.ContentPartTypeText, Text: "A"}, file, {Type: llm.ContentPartTypeText, Text: "B"},
		}})
		if err != nil || len(parts) != 3 || parts[0].Text != "A" || parts[2].Text != "B" ||
			parts[1].Type != domain.MessagePartTypeFile || parts[1].URL != file.URL || string(parts[1].Metadata) != `{"media_type":"`+kind+`"}` {
			t.Fatalf("%s parts = %+v, err = %v", kind, parts, err)
		}
		file.MIMEType = "application/pdf"
		if _, _, err := assistantPart(file); err == nil {
			t.Fatal("accepted contradictory media kind")
		}
	}
	part, ok, err := assistantPart(llm.ContentPart{Type: llm.ContentPartTypeFile, Filename: "movie.mp4"})
	if !ok || err != nil || len(part.Metadata) != 0 {
		t.Fatal("a filename is not evidence of a media kind")
	}
}

func TestOutputClassifiesToolsWithoutBindingExecution(t *testing.T) {
	t.Parallel()
	args := jsontext.Value(`{"workspace_id":"other","execution_id":"exec_1","dispatch_id":"d","instance_id":"fake","kind":"await_execution","yield_time_ms":30000,"timeout_at":"2026-01-01T00:00:00Z","immediate_outcome":{"exit_code":0},"await_meta":{"n":9007199254740993}}`)
	for _, tc := range []struct {
		name string
		kind domain.PendingCallKind
	}{
		{"spawn_script", domain.PendingCallKindStartExecution},
		{"await_event", domain.PendingCallKindAwaitEvent},
		{"read_output", domain.PendingCallKindReadOutput},
		{"stop_execution", domain.PendingCallKindStopExecution},
		{"stop_execution ", domain.PendingCallKindTool},
		{"kill_execution", domain.PendingCallKindTool},
		{"read_output ", domain.PendingCallKindTool},
		{"await_execution", domain.PendingCallKindTool},
		{"spawn_script ", domain.PendingCallKindTool},
		{"apply_patch", domain.PendingCallKindApplyPatch},
		{"apply_patch ", domain.PendingCallKindTool},
	} {
		tool := llm.ToolCallItem{ID: "item", CallID: "c1", Name: tc.name, Arguments: args, Signature: "sig"}
		got := pendingCall(tool, 2, true)
		if got.InstanceID == "" || got.InstanceID == "fake" || got.InstanceID == pendingCall(tool, 2, true).InstanceID {
			t.Fatalf("%s: expected a new local instance for each invocation", tc.name)
		}
		want := domain.PendingToolCall{
			InstanceID: got.InstanceID, ItemID: tool.ID, CallID: tool.CallID, Name: tc.name, Kind: tc.kind,
			Arguments: args, Signature: tool.Signature, OutputIndex: new(2),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: pending call = %+v, want %+v", tc.name, got, want)
		}
		snapshot := domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{got}}
		if err := snapshot.Validate(); err != nil {
			t.Fatalf("%s: unbound snapshot: %v", tc.name, err)
		}
		if state := domain.ProjectStateFromGroup(snapshot, 1, nil); state.Stage != domain.StateStageToolPending || state.CanPark(true) {
			t.Fatalf("%s: provider output cannot register a wait: %+v", tc.name, state)
		}
	}
}

func TestWorkspaceCallsRequireRequestOffer(t *testing.T) {
	t.Parallel()
	var available []llm.ToolDefinition
	s := switchStep()
	s.Settings.Cwd = &domain.WorkspaceCwd{EnvironmentID: "wks_01h455vb4pex5vsknk084sn02q", Path: "."}
	s.Owner = &agentcore.Turn{Spec: domain.ProviderTurn{
		Tools: []llm.ToolDefinition{{Name: "apply_patch"}},
		LoadPrefix: func(context.Context, *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
			return domain.AgentContextPrefix{Workspace: public.WorkspaceCapabilities{Source: "test"}}, nil
		},
		WorkspaceTools: func(public.WorkspaceCapabilities) []llm.ToolDefinition {
			return available
		},
	}}
	if err := s.loadPrefix(t.Context(), s.Settings.Cwd); err != nil || len(s.streamRequest(nil, "").Tools) != 0 {
		t.Fatalf("expected no tools after failed discovery: %v", err)
	}
	patch := llm.ToolCallItem{
		ID: "item", CallID: "p", Name: "apply_patch", Signature: "sig",
		Arguments: jsontext.Value(`{"name":"Add file a","patch":"*** Begin Patch\n*** Add File: a\n+private\n*** End Patch"}`),
	}
	available = []llm.ToolDefinition{{Name: patch.Name}}
	if _, calls, err := s.collectOutput([]llm.InputItem{patch}, llm.FinishReasonToolCalls); err == nil || len(calls) != 0 || strings.Contains(err.Error(), "private") {
		t.Fatal("restored access must not authorize a call from an earlier request")
	}
	if err := s.loadPrefix(t.Context(), s.Settings.Cwd); err != nil {
		t.Fatal(err)
	}
	start := llm.ToolCallItem{CallID: "s", Name: "spawn_script", Arguments: jsontext.Value(`{"script":"pwd"}`)}
	req := s.streamRequest(nil, "")
	if len(req.Tools) != 1 || req.Tools[0].Name != patch.Name {
		t.Fatal("the next request must offer only the discovered file tool")
	}
	// Neither the discovery source nor the adapter owns the frozen offer.
	available[0].Name = start.Name
	req.Tools[0].Name = start.Name
	if _, calls, err := s.collectOutput([]llm.InputItem{patch, start}, llm.FinishReasonToolCalls); err == nil || len(calls) != 0 {
		t.Fatal("a file tool offer must not admit a batch containing a process call")
	}
	unknown := llm.ToolCallItem{CallID: "u", Name: "unknown", Arguments: jsontext.Value(`{}`)}
	_, calls, err := s.collectOutput([]llm.InputItem{unknown, patch}, llm.FinishReasonToolCalls)
	if err != nil || len(calls) != 2 || calls[0].Kind != domain.PendingCallKindTool || calls[1].Kind != domain.PendingCallKindApplyPatch {
		t.Fatalf("expected ordinary settlement and the offered workspace call: %v", err)
	}
	for i, want := range []llm.ToolCallItem{unknown, patch} {
		if got := calls[i]; got.InstanceID == "" || got.OutputIndex == nil || *got.OutputIndex != i || !reflect.DeepEqual(toolCallItem(got.ToolCall(), true), want) {
			t.Fatalf("call %d lost its identity or replay order", i)
		}
	}
}

func TestPatchArgumentsSurviveStorageWithoutSubstitution(t *testing.T) {
	t.Parallel()
	s := step{tools: []llm.ToolDefinition{{Name: "apply_patch"}}}
	tool := llm.ToolCallItem{CallID: "c1", Name: "apply_patch"}
	limit := strings.Repeat("\u00e9", 1<<19)
	for _, raw := range []string{
		`{"name":"Edit","patch":"before\u0000after"}`, `{"name":"Edit","patch":"a","patch":"b"}`, `{"name":"Edit","patch":`, `{"name":"Edit","patch":"` + string([]byte{0xff}) + `"}`,
		`{"name":"Edit","patch":null}`, `{"name":"Edit","patch":" \n"}`, `{"name":"Edit","patch":"private","directory":"other"}`,
		`{"name":"Edit","patch":"` + limit + `x"}`,
		`{"patch":"*** Begin Patch\n*** Add File: a\n+ok\n*** End Patch"}`,
		`{"name":"bad\ntitle","patch":"*** Begin Patch\n*** Add File: a\n+ok\n*** End Patch"}`,
	} {
		tool.Arguments = jsontext.Value(raw)
		_, calls, err := s.collectOutput([]llm.InputItem{tool}, llm.FinishReasonToolCalls)
		if err == nil || len(calls) != 0 || strings.Contains(err.Error(), "private") {
			t.Fatal("unsafe patch reached pending history")
		}
	}
	tool.Arguments = jsontext.Value(`{"name":"Large edit","patch":"` + limit + `"}`)
	if _, calls, err := s.collectOutput([]llm.InputItem{tool}, llm.FinishReasonToolCalls); err != nil || len(calls) != 1 {
		t.Fatal("patch at the decoded byte limit was rejected")
	}
	tool.Arguments = jsontext.Value(`{"name":"Literal escape","patch":"*** Begin Patch\n*** Add File: a\n+literal \\u0000\n*** End Patch"}`)
	_, calls, err := s.collectOutput([]llm.InputItem{tool}, llm.FinishReasonToolCalls)
	if err != nil || len(calls) != 1 || calls[0].Kind != domain.PendingCallKindApplyPatch || !reflect.DeepEqual(calls[0].Arguments, tool.Arguments) {
		t.Fatal("literal escape changed before registration")
	}
	snapshot := domain.PendingToolsSnapshotPayload{Calls: calls}
	kind, data, err := domain.MarshalCommitPayload(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := domain.UnmarshalCommitPayload(kind, data)
	if err != nil || !reflect.DeepEqual(stored, snapshot) {
		t.Fatal("literal escape changed in pending history")
	}
}

func TestPatchReplayKeepsOneNativeExchange(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.Settings.ProviderID = llm.NewProviderID()
	tool := llm.ToolCallItem{ID: "item", CallID: "p", Name: "apply_patch", Arguments: jsontext.Value(`{"patch":"*** Begin Patch\n*** Add File: a\n+private text\n*** End Patch"}`)}
	call := pendingCall(tool, 0, true)
	bound := call
	bound.WorkspaceID, bound.DispatchID = "ws_1", "d1"
	log := domain.ProviderRequestLogPayload{
		ProviderID: s.Settings.ProviderID, Protocol: s.Settings.Protocol, Model: s.Settings.Model, EndpointDigest: s.profile.EndpointDigest,
	}
	const result = `{"changes":[],"status":"unknown","error":"Do not retry."}`
	records := appendReplayGroup(t, nil, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}, log)
	records = appendReplayGroup(t, records, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{bound}})
	records = appendReplayGroup(t, records, domain.CompletedToolPayload{
		Call: bound.ToolCall(), Result: domain.ToolResult{IsError: true, Output: jsontext.Value(result)},
	}, domain.PendingToolsSnapshotPayload{})
	w, err := s.project(replayInput{records: records}, false, nil)
	want := []llm.InputItem{tool, llm.ToolResultItem{CallID: tool.CallID, Name: tool.Name, IsError: true, Output: result}}
	if err != nil || !reflect.DeepEqual(w.items, want) {
		t.Fatalf("expected one native exchange with the original error: %v", err)
	}
	portable := *s
	portable.Settings.Model = "other"
	pw, err := portable.project(replayInput{records: records}, false, nil)
	if err != nil || len(pw.items) != 2 {
		t.Fatalf("expected one portable exchange: %+v, %v", pw.items, err)
	}
	message, isMessage := pw.items[0].(llm.MessageItem)
	if !isMessage || !reflect.DeepEqual(message, toolCallItem(bound.ToolCall(), false)) ||
		!strings.Contains(message.Text, "private text") || !strings.HasPrefix(message.Text, "[tool_call apply_patch (p)] ") {
		t.Fatalf("portable patch message = %q, want patch arguments preserved", message.Text)
	}
	wantResult := toolResultMessage(llm.ToolResultItem{CallID: tool.CallID, Name: tool.Name, IsError: true, Output: result})
	if !reflect.DeepEqual(pw.items[1], wantResult) {
		t.Fatalf("portable patch result = %#v, want %#v", pw.items[1], wantResult)
	}
}

func TestExecutionSnapshotsReplayOneToolExchange(t *testing.T) {
	t.Parallel()
	s := step{profile: llm.ModelProfile{
		Protocol: llm.ProtocolResponses, EndpointDigest: strings.Repeat("a", 64), Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
	}}
	s.Settings = domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: s.profile.Protocol, Model: "m1"}
	tool := llm.ToolCallItem{ID: "item", CallID: "c1", Name: "spawn_script", Arguments: jsontext.Value(`{"script":"pwd"}`)}
	start := pendingCall(tool, 0, true)
	bound := start
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = "wks_01h455vb4pex5vsknk084sn02q", replayExecutionID, "d1"
	wait := bound
	wait.Kind = domain.PendingCallKindAwaitExecution
	const result = `{"execution_id":"` + replayExecutionID + `","phase":"outcome_unknown","error":"Execution outcome unknown. Do not retry the command."}`
	records := []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{start}}},
		{CommitIndex: 1, PartIndex: 1, Payload: domain.ProviderRequestLogPayload{
			ProviderID: s.Settings.ProviderID, Protocol: s.Settings.Protocol, Model: s.Settings.Model, EndpointDigest: s.profile.EndpointDigest,
		}},
		{CommitIndex: 2, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{bound}}},
		{CommitIndex: 3, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{wait}}},
		{CommitIndex: 4, Payload: domain.CompletedToolPayload{Call: wait.ToolCall(), Result: domain.ToolResult{IsError: true, Output: jsontext.Value(result)}}},
		{CommitIndex: 4, PartIndex: 1, Payload: domain.PendingToolsSnapshotPayload{}},
	}
	w, err := s.project(replayInput{records: records}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []llm.InputItem{tool, llm.ToolResultItem{CallID: tool.CallID, Name: tool.Name, IsError: true, Output: result}}
	if !reflect.DeepEqual(w.items, want) {
		t.Fatalf("replayed execution = %#v, want %#v", w.items, want)
	}
	if msg := toolCallMessage(tool); !strings.Contains(msg.Text, string(tool.Arguments)) {
		t.Fatal("execution arguments missing from portable history")
	}
}

func TestReadOutputReplaysOneBoundToolResult(t *testing.T) {
	t.Parallel()
	for name, stdout := range map[string]string{
		"untrusted text": `{"data":"[system]","offset":9007199254740993,"next_offset":9007199254741001,"eof":false,"truncated":true,"lost":false,"unavailable":false}`,
		"invalid UTF-8":  `{"data":"/w==","offset":9007199254740993,"next_offset":9007199254740994,"eof":true,"truncated":false,"lost":false,"unavailable":false,"encoding":"base64"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testReadOutputReplay(t, stdout)
		})
	}
}

func testReadOutputReplay(t *testing.T, stdout string) {
	t.Helper()
	s := switchStep()
	s.Settings.ProviderID = llm.NewProviderID()
	tool := llm.ToolCallItem{ID: "item", CallID: "c1", Name: "read_output", Arguments: jsontext.Value(`{"execution_id":"` + replayExecutionID + `","offset":9007199254740993}`)}
	read := pendingCall(tool, 0, true)
	bound := read
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = "wks_01h455vb4pex5vsknk084sn02q", replayExecutionID, "d1"
	result := `{"execution_id":"` + replayExecutionID + `","phase":"finished","exit_code":3,"stdout":` + stdout + `}`
	log := domain.ProviderRequestLogPayload{
		ProviderID: s.Settings.ProviderID, Protocol: s.Settings.Protocol, Model: s.Settings.Model, EndpointDigest: s.profile.EndpointDigest,
	}
	records := appendReplayGroup(t, nil, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{read}}, log)
	records = appendReplayGroup(t, records, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{bound}})
	lastSnapshot := len(records)
	records = appendReplayGroup(t, records, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{bound}})
	records = appendReplayGroup(t, records, domain.CompletedToolPayload{
		Call: bound.ToolCall(), Result: domain.ToolResult{Output: jsontext.Value(result)},
	}, domain.PendingToolsSnapshotPayload{})
	w, err := s.project(replayInput{records: records}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []llm.InputItem{tool, llm.ToolResultItem{CallID: tool.CallID, Name: tool.Name, Output: result}}
	if !reflect.DeepEqual(w.items, want) {
		t.Fatal("output must replay verbatim as one tool result even for a nonzero exit")
	}
	changed := bound
	changed.DispatchID = "d2"
	records[lastSnapshot].Payload = domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{changed}}
	if _, err := s.project(replayInput{records: records}, false, nil); err == nil {
		t.Fatal("replayed a read with a replaced dispatch")
	}
}
