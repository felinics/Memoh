package runner

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const testWorkspace = "wks_01h455vb4pex5vsknk084sn02q"

func newExecutionID() string { return workspace.NewExecutionID().String() }

func pendingExecution(kind domain.PendingCallKind, args string) domain.PendingToolCall {
	return domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "call_1", Name: string(kind), Kind: kind, Arguments: []byte(args)}
}

func TestExecutionToolArguments(t *testing.T) {
	t.Parallel()
	const start, wait, read = domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitEvent, domain.PendingCallKindReadOutput
	request := `{"execution_id":"` + newExecutionID() + `"`
	session := public.NewSessionID().String()
	for _, tc := range []struct {
		kind domain.PendingCallKind
		args string
	}{
		{start, `{}`},
		{start, `{"cmd":"pwd"}`},
		{start, `{"script":"pwd","wait_seconds":1}`},
		{start, `{"script":"pwd","timeout":301}`},
		{start, `{"script":"pwd","timeout":1,"yield_time_ms":1000}`},
		{start, `{"script":"pwd","interpreter":"bash","shell":"zsh"}`},
		{start, `{"script":"pwd","max_output_tokens":0}`},
		{start, `{"script":"pwd","offset":0}`},
		{start, `{"script":"pwd","stdout_offset":0}`},
		{start, `{"script":"test","directory":"."}`},
		{start, `{"script":"test","actor_id":"other"}`},
		{start, `{"script":"test","workspace_id":"other"}`},
		{start, `{"script":"test","dispatch_id":"other"}`},
		{start, `{"script":"test","script":"other"}`},
		{start, `{"script":"test","env":null}`},
		{start, `{"script":"test","env":{"":"v"}}`},
		{start, `{"script":"test","env":{"A=B":"v"}}`},
		{start, `{"script":"test","name":null}`},
		{start, `{"script":"test","yield_time_ms":null}`},
		{start, `{"script":"test","yield_time_ms":-1}`},
		{start, `{"script":"test","yield_time_ms":0.1}`},
		{start, `{"script":"test","yield_time_ms":300001}`},
		{start, `{"script":"test","yield_time_ms":9000000000}`},
		{start, `{"script":"test","yield_time_ms":9223372036854775807}`},
		{start, `{"script":""}`},
		{start, `{"script":false}`},
		{start, `{"script":"test","cwd":"."}`},
		{wait, request + `,"yield_time_ms":1,"offset":-1}`},
		{wait, request + `,"yield_time_ms":1,"stderr_offset":0}`},
		{wait, request + `,"timeout":5}`},
		{wait, request + `,"wait_seconds":5}`},
		{wait, request + `,"yield_time_ms":null}`},
		{wait, request + `,"yield_time_ms":-1}`},
		{wait, request + `,"yield_time_ms":0.5}`},
		{wait, request + `,"yield_time_ms":0}`},
		{wait, request + `,"yield_time_ms":300001}`},
		{wait, request + `,"yield_time_ms":9000000000}`},
		{wait, request + `,"yield_time_ms":5000,"extra":0}`},
		{wait, `{"execution_id":"` + session + `","yield_time_ms":5000}`},
		{wait, `{"execution_id":"exec_00000000000000000000000000","yield_time_ms":5000}`},
		{wait, `{}`},
		{wait, `{"message":"wait","event_ids":[]}`},
		{wait, `{"message":"wait","yield_time_ms":5000,"event_ids":["terminal:` + public.NewSessionID().String() + `:second:exited"]}`},
		{wait, request + `,"event_ids":["terminal:` + session + `:second:exited"]}`},
		{read, request + `,"yield_time_ms":1}`},
		{read, request + `,"offset":9223372036854775808}`},
		{read, request + `,"offset":null}`},
		{read, request + `,"stdout_offset":0}`},
		{read, request + `,"stderr_offset":0}`},
		{read, request + `,"workspace_id":"other"}`},
		{read, request + `,"script":"pwd"}`},
	} {
		if _, ok := reserveExecution(pendingExecution(tc.kind, tc.args), time.Now()); ok {
			t.Errorf("reserved invalid %s(%s)", tc.kind, tc.args)
		}
	}
	for name, args := range map[string]string{"spawn_terminal": `{"cmd":"test"}`, "apply_patch": `{"patch":"test"}`} {
		call := pendingExecution(domain.PendingCallKindTool, args)
		call.Name = name
		if _, ok := reserveExecution(call, time.Now()); ok {
			t.Errorf("ordinary tool %s reserved an execution", name)
		}
	}
}

func TestExecutionWaitBounds(t *testing.T) {
	t.Parallel()
	const start, wait, read = domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitEvent, domain.PendingCallKindReadOutput
	now := time.Now().UTC()
	id := newExecutionID()
	request := `{"execution_id":"` + id + `"`
	for _, tc := range []struct {
		kind domain.PendingCallKind
		raw  string
		wait time.Duration
	}{
		{start, `{"script":"pwd","name":"Print working directory"}`, 10 * time.Second},
		{start, `{"script":"pwd","name":"Print working directory","yield_time_ms":0}`, 0},
		{start, `{"script":"pwd","name":"Run background daemon","yield_time_ms":0,"notify_on_exit":false}`, 0},
		{start, `{"script":"pwd","yield_time_ms":0,"name":"list","env":{"FOO":"bar"}}`, 0},
		{start, `{"script":"pwd","name":"Quick check","yield_time_ms":1}`, time.Millisecond},
		{start, `{"script":"pwd","name":"Long check","yield_time_ms":300000}`, 300 * time.Second},
		{start, `{"script":"pwd","name":"Timeout check","timeout":120}`, 120 * time.Second},
		{wait, request + `,"message":"Wait for script"}`, 30 * time.Second},
		{wait, request + `,"message":"Wait briefly","yield_time_ms":1}`, time.Millisecond},
		{wait, request + `,"message":"Wait from offset","yield_time_ms":1,"offset":7}`, time.Millisecond},
		{wait, request + `,"message":"Wait 5s","yield_time_ms":5000}`, 5 * time.Second},
		{wait, request + `,"message":"Wait 5m","yield_time_ms":300000}`, 5 * time.Minute},
		{read, request + `,"name":"Read script output"}`, 0},
		{read, request + `,"name":"Read script tail","offset":9223372036854775807}`, 0},
	} {
		call := pendingExecution(tc.kind, tc.raw)
		reserved, ok := reserveExecution(call, now)
		if !ok || (reserved.TimeoutAt == nil) != (tc.wait == 0) || reserved.TimeoutAt != nil && !reserved.TimeoutAt.Equal(now.Add(tc.wait)) {
			t.Fatalf("%s(%s): accepted=%t deadline=%v want wait=%v", tc.kind, tc.raw, ok, reserved.TimeoutAt, tc.wait)
		}
		reserved.WorkspaceID = testWorkspace
		if err := reserved.Validate(); err != nil || !call.SameInvocation(reserved) || tc.kind != start && reserved.ExecutionID != id {
			t.Errorf("%s(%s): invalid reservation: %+v, %v", tc.kind, tc.raw, reserved, err)
		}
	}
}

func TestWorkspaceToolsFollowCapabilities(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "unknown", "apply_patch ", "spawn_script --help", string(domain.PendingCallKindAwaitExecution)} {
		if domain.IsPublicTrimTool(name) {
			t.Fatalf("unregistered tool %q entered public history", name)
		}
	}
	if !domain.IsPublicTrimTool("spawn_terminal") || domain.ToolKind("spawn_terminal") != domain.PendingCallKindTool {
		t.Fatal("legacy launch names must remain readable without granting execution")
	}
	for _, tc := range []struct {
		caps public.WorkspaceCapabilities
		want []string
	}{
		{public.WorkspaceCapabilities{}, nil},
		{public.WorkspaceCapabilities{CanPatch: true}, []string{"apply_patch"}},
		{public.WorkspaceCapabilities{CanReadOutput: true, CanStart: true, CanStop: true}, []string{"read_output"}},
		{public.WorkspaceCapabilities{CanInspect: true, CanStart: true, CanStop: true}, []string{"stop_execution"}},
		{public.WorkspaceCapabilities{CanInspect: true, CanReadOutput: true}, []string{"await_event", "read_output"}},
		{public.WorkspaceCapabilities{CanInspect: true, CanReadOutput: true, CanStart: true, CanStop: true, CanPatch: true}, []string{"spawn_script", "await_event", "read_output", "stop_execution", "apply_patch"}},
		{public.WorkspaceCapabilities{CLI: true, CanInspect: true, CanReadOutput: true, CanStart: true}, []string{"spawn_script", "await_event", "read_output"}},
		{public.WorkspaceCapabilities{CLI: true, CanAsk: true, CanInspect: true, CanReadOutput: true, CanStart: true}, []string{"spawn_script", "await_event", "read_output"}},
		{public.WorkspaceCapabilities{CanAsk: true, CanAgent: true, CanInspect: true, CanReadOutput: true, CanStart: true}, []string{"spawn_script", "await_event", "read_output"}},
		{public.WorkspaceCapabilities{CLI: true, CanAgent: true, CanInspect: true, CanReadOutput: true, CanStart: true}, []string{"spawn_script", "await_event", "read_output"}},
		{public.WorkspaceCapabilities{CanInspect: true, CanReadOutput: true, CanStart: true, CanWriteStdin: true, CanStop: true, CanPatch: true}, []string{"spawn_script", "await_event", "read_output", "write_stdin", "stop_execution", "apply_patch"}},
	} {
		tools := workspaceTools(tc.caps)
		names := make([]string, len(tools))
		for i, tool := range tools {
			names[i] = tool.Name
			if !domain.IsPublicTrimTool(tool.Name) {
				t.Fatalf("registered tool %q is missing from public history", tool.Name)
			}
			cli := tc.caps.CLI && tool.Name == "spawn_script"
			if strings.HasSuffix(tool.Description, toolcli.ManagedHint(tc.caps.CanAsk)) != cli || strings.Contains(tool.Description, "memoh agent") {
				t.Fatalf("expected only the discovery hint on an eligible spawn_script, got %q", tool.Description)
			}
			if strings.Contains(tool.Description, "memoh tool list") != cli || strings.Contains(tool.Description, "memoh tool help") != cli ||
				strings.Contains(tool.Description, "memoh ask create") != (cli && tc.caps.CanAsk) {
				t.Fatalf("unexpected CLI instructions in %s", tool.Name)
			}
			for _, forbidden := range []string{"Use only listed commands", "discover supported commands", "Only if ask is listed"} {
				if strings.Contains(tool.Description, forbidden) {
					t.Fatalf("%s description must not contain misleading phrase %q: %q", tool.Name, forbidden, tool.Description)
				}
			}
		}
		if !slices.Equal(names, tc.want) {
			t.Errorf("%+v: got %v, want %v", tc.caps, names, tc.want)
		}
	}
}

func TestExecutionToolSchemas(t *testing.T) {
	t.Parallel()
	tools := workspaceTools(public.WorkspaceCapabilities{CanStart: true, CanInspect: true, CanReadOutput: true, CanWriteStdin: true, CanStop: true})
	if len(tools) != 5 {
		t.Fatalf("got %d execution tools", len(tools))
	}
	for _, tc := range []struct {
		kind       domain.PendingCallKind
		min, max   int64
		required   []string
		properties int
	}{
		{domain.PendingCallKindStartExecution, 0, 300000, []string{"script", "name"}, 12},
		{domain.PendingCallKindAwaitEvent, 1, 300000, []string{"message"}, 7},
		{domain.PendingCallKindReadOutput, 0, 0, []string{"execution_id", "name"}, 4},
		{domain.PendingCallKindWriteStdin, 0, 0, []string{"execution_id", "name"}, 4},
		{domain.PendingCallKindStopExecution, 0, 0, []string{"execution_id", "name"}, 2},
	} {
		var schema struct {
			Properties map[string]struct {
				Type                 string            `json:"type"`
				MinLength            int               `json:"minLength"`
				Minimum              *int64            `json:"minimum"`
				Maximum              int64             `json:"maximum"`
				Default              any               `json:"default"`
				AdditionalProperties map[string]string `json:"additionalProperties"`
			} `json:"properties"`
			Required   []string `json:"required"`
			Additional *bool    `json:"additionalProperties"`
		}
		for _, tool := range tools {
			if tool.Name == string(tc.kind) {
				if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
					t.Fatal(err)
				}
			}
		}
		if schema.Additional == nil || *schema.Additional || !slices.Equal(schema.Required, tc.required) || len(schema.Properties) != tc.properties {
			t.Fatalf("%s schema: %+v", tc.kind, schema)
		}
		limit, present := schema.Properties["yield_time_ms"]
		if present != (tc.max > 0) || present && (limit.Type != "integer" || limit.Minimum == nil || *limit.Minimum != tc.min || limit.Maximum != tc.max) {
			t.Fatalf("%s yield_time_ms schema: %+v", tc.kind, schema)
		}
		if tc.kind == domain.PendingCallKindStartExecution {
			if limit.Default != float64(10000) || schema.Properties["script"].Type != "string" || schema.Properties["tty"].Type != "boolean" || schema.Properties["tty"].Default != false || schema.Properties["env"].Type != "object" ||
				schema.Properties["name"].Type != "string" || schema.Properties["name"].MinLength != 1 ||
				schema.Properties["notify_on_exit"].Type != "boolean" || schema.Properties["notify_on_exit"].Default != true {
				t.Fatalf("start schema: %+v", schema)
			}
			continue
		}
		if tc.kind == domain.PendingCallKindAwaitEvent {
			if limit.Default != float64(30000) {
				t.Fatalf("await yield_time_ms schema: %+v", schema)
			}
			for _, key := range []string{"events", "message", "timeout"} {
				if _, ok := schema.Properties[key]; !ok {
					t.Fatalf("unified await_event schema missing %q: %+v", key, schema)
				}
			}
		}
		if id := schema.Properties["execution_id"]; id.Type != "string" || id.MinLength != 1 {
			t.Fatalf("%s execution_id schema: %+v", tc.kind, schema)
		}
		if tc.kind == domain.PendingCallKindStopExecution {
			if n := schema.Properties["name"]; n.Type != "string" || n.MinLength != 1 {
				t.Fatalf("stop_execution name schema: %+v", schema)
			}
			continue
		}
		if tc.kind == domain.PendingCallKindWriteStdin {
			if d := schema.Properties["data"]; d.Type != "string" || schema.Properties["close_stdin"].Type != "boolean" || schema.Properties["close_stdin"].Default != false || schema.Properties["name"].Type != "string" {
				t.Fatalf("write_stdin data schema: %+v", schema)
			}
			continue
		}
		f := schema.Properties["offset"]
		if f.Type != "integer" || f.Minimum == nil || *f.Minimum != 0 || f.Maximum != math.MaxInt64 || f.Default != float64(0) {
			t.Fatalf("%s offset schema: %+v", tc.kind, schema)
		}
	}
}

func TestExecutionReservationSurvivesRecovery(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	first := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"date","name":"Check current time","yield_time_ms":30000}`)
	second := pendingExecution(first.Kind, string(first.Arguments))
	a, ok := reserveExecution(first, now)
	b, okB := reserveExecution(second, now)
	if !ok || !okB || a.CallID != b.CallID || a.InstanceID == b.InstanceID || a.ExecutionID == b.ExecutionID || a.DispatchID == b.DispatchID {
		t.Fatalf("provider correlation ID reused execution identity: %+v / %+v", a, b)
	}
	a.WorkspaceID = testWorkspace
	if err := a.Validate(); err != nil || a.TimeoutAt == nil || !a.TimeoutAt.Equal(now.Add(30*time.Second)) {
		t.Fatalf("reservation = %+v, %v", a, err)
	}
	if _, again := reserveExecution(a, now.Add(time.Second)); again {
		t.Fatal("reserved start accepted twice")
	}
	state := domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{a}}
	if needsRecovery(state, false) || needsRecovery(state, true) || state.CanPark(true) {
		t.Fatal("registered start must inspect before parking or resuming")
	}
	state.PendingCalls = append(state.PendingCalls, second)
	if !needsRecovery(state, true) {
		t.Fatal("queued input cannot authorize another pending start")
	}
	a.Kind = domain.PendingCallKindAwaitExecution
	if !a.MatchesExecution(testWorkspace, a.ExecutionID) || a.MatchesExecution(testWorkspace, b.ExecutionID) {
		t.Fatal("wait matched a sibling execution")
	}
}

func TestExecutionWithoutEvidenceDisclosesOnlyError(t *testing.T) {
	t.Parallel()
	id := workspace.NewExecutionID()
	denied := errors.New("private connector diagnostics")
	for _, tc := range []struct {
		name   string
		result public.ExecutionResult
		err    error
	}{
		{"denied", public.ExecutionResult{}, denied},
		{"partial success", public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}, denied},
		{"partial loss", public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseOutcomeUnknown}, denied},
		{"missing identity", public.ExecutionResult{Phase: workspace.ExecutionPhaseRunning}, nil},
		{"other execution", public.ExecutionResult{ExecutionID: workspace.NewExecutionID(), Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := executionSummary(domain.PendingCallKindAwaitExecution, id, tc.result, tc.err)
			if !errors.Is(err, errNoEvidence) || result != (executionReport{}) {
				t.Fatalf("unverified response survived: %+v, %v", result, err)
			}
		})
	}
	out := unavailableExecution().toolResult()
	var fields map[string]string
	if err := json.Unmarshal(out.Output, &fields); err != nil || !out.IsError || len(fields) != 1 || fields["error"] != "Execution result unavailable. Do not retry the command." {
		t.Fatalf("expected only a sanitized error, got %s", out.Output)
	}
}

func TestExecutionVerifiedLossPreservesIdentity(t *testing.T) {
	t.Parallel()
	loss := public.ExecutionResult{ExecutionID: workspace.NewExecutionID(), Phase: workspace.ExecutionPhaseOutcomeUnknown}
	want := executionReport{ExecutionID: loss.ExecutionID, Phase: loss.Phase, Error: "Execution outcome unknown. Do not retry the command."}
	if got, err := executionSummary(domain.PendingCallKindAwaitExecution, loss.ExecutionID, loss, nil); err != nil || got != want {
		t.Fatalf("verified loss changed: %+v, %v", got, err)
	}
}

func TestExecutionPhaseReplay(t *testing.T) {
	t.Parallel()
	id := workspace.NewExecutionID()
	for _, tc := range []struct {
		phase workspace.ExecutionPhase
		name  string
	}{
		{workspace.ExecutionPhaseRegistered, "registered"},
		{workspace.ExecutionPhaseStartUnconfirmed, "start_unconfirmed"},
		{workspace.ExecutionPhaseRunning, "running"},
		{workspace.ExecutionPhaseFinished, "finished"},
		{workspace.ExecutionPhaseOutcomeUnknown, "outcome_unknown"},
	} {
		report := executionReport{ExecutionID: id, Phase: tc.phase}
		out := report.toolResult()
		want := fmt.Sprintf(`{"execution_id":%q,"phase":%q}`, id, tc.name)
		var replay executionReport
		if !domain.JSONValuesEqualLossless(out.Output, []byte(want)) || json.Unmarshal(out.Output, &replay) != nil || replay != report {
			t.Errorf("%s: phase did not round-trip as text: %s", tc.name, out.Output)
		}
	}
	for _, raw := range []string{`{"phase":"lost"}`, `{"phase":""}`, `{"phase":0}`, `{"phase":4}`, `{"phase":null}`} {
		var report executionReport
		if json.Unmarshal([]byte(raw), &report) == nil {
			t.Errorf("accepted invalid phase: %s", raw)
		}
	}
}

func TestExecutionOutputSettlement(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	id := workspace.NewExecutionID()
	for _, tc := range []struct {
		kind              domain.PendingCallKind
		phase             workspace.ExecutionPhase
		exit              *int32
		timedOut, isError bool
	}{
		{domain.PendingCallKindStartExecution, workspace.ExecutionPhaseFinished, new(int32(7)), false, true},
		{domain.PendingCallKindAwaitExecution, workspace.ExecutionPhaseRunning, nil, true, false},
		{domain.PendingCallKindAwaitEvent, workspace.ExecutionPhaseFinished, new(int32(0)), false, false},
		{domain.PendingCallKindAwaitEvent, workspace.ExecutionPhaseFinished, new(int32(7)), false, true},
		{domain.PendingCallKindReadOutput, workspace.ExecutionPhaseFinished, new(int32(7)), false, false},
		{domain.PendingCallKindReadOutput, workspace.ExecutionPhaseRunning, nil, false, false},
	} {
		call := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"pwd","name":"Run pwd"}`)
		var offset int64
		if tc.kind == domain.PendingCallKindAwaitEvent || tc.kind == domain.PendingCallKindReadOutput {
			offset = 5
			if tc.kind == domain.PendingCallKindAwaitEvent {
				call = pendingExecution(tc.kind, fmt.Sprintf(`{"execution_id":%q,"message":"Wait for script","offset":5}`, id))
			} else {
				call = pendingExecution(tc.kind, fmt.Sprintf(`{"execution_id":%q,"name":"Read script output","offset":5}`, id))
			}
		}
		call.Kind, call.ExecutionID = tc.kind, id.String()
		result := public.ExecutionResult{ExecutionID: id, Phase: tc.phase, ExitCode: tc.exit}
		var prior executionReport
		if tc.kind != domain.PendingCallKindReadOutput {
			call.TimeoutAt = &now
			var ready bool
			prior, ready = executionOutcome(call, id, result, now)
			if !ready {
				t.Fatal("expected settlement at the deadline")
			}
		}
		// Return a gap (offset+2 > offset) to confirm explicit gap reporting without rejecting it.
		output := public.ClientOutput{
			Stdout: public.ClientOutputRange{Data: []byte("é"), Segments: outputSegment(2), Offset: offset + 2, NextOffset: offset + 4, Truncated: true},
		}
		out := prior.withOutput(call, id, public.OutputResult{Execution: result, Output: output}, nil)
		var report executionReport
		if json.Unmarshal(out.Output, &report) != nil || out.Validate() != nil || out.IsError != tc.isError || report.TimedOut != tc.timedOut || report.Phase != tc.phase || report.ExecutionID != id || (report.ExitCode == nil) != (tc.exit == nil) || tc.exit != nil && *report.ExitCode != *tc.exit {
			t.Fatalf("%s: output changed the command verdict", tc.kind)
		}
		if !reflect.DeepEqual(report.outputReport, outputReport{Stdout: new("é"), Offset: new(offset + 2), NextOffset: new(offset + 4), Lost: true, HasMore: true}) {
			t.Fatalf("%s: wrong byte offsets or encoding: %+v", tc.kind, report.outputReport)
		}
		output = public.ClientOutput{
			Stdout: public.ClientOutputRange{Offset: offset, NextOffset: offset, Lost: true},
		}
		out = prior.withOutput(call, id, public.OutputResult{Execution: result, Output: output}, nil)
		var missing executionReport
		if json.Unmarshal(out.Output, &missing) != nil || out.IsError != tc.isError || missing.Error != report.Error || missing.Phase != tc.phase || (missing.ExitCode == nil) != (tc.exit == nil) || tc.exit != nil && *missing.ExitCode != *tc.exit || !reflect.DeepEqual(missing.outputReport, outputReport{NextOffset: &offset, Lost: true}) {
			t.Fatalf("%s: missing range changed the verdict", tc.kind)
		}
	}
}

func TestExecutionOutputWithNUL(t *testing.T) {
	t.Parallel()
	id := workspace.NewExecutionID()
	call := pendingExecution(domain.PendingCallKindReadOutput, fmt.Sprintf(`{"execution_id":%q,"name":"Read binary output","offset":5}`, id))
	call.ExecutionID = id.String()
	result := public.OutputResult{Execution: public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseRunning}, Output: public.ClientOutput{
		Stdout: public.ClientOutputRange{Data: []byte("a\x00b"), Segments: outputSegment(3), Offset: 5, NextOffset: 8, Truncated: true},
	}}
	out := executionReport{}.withOutput(call, id, result, nil)
	var report executionReport
	if out.IsError || out.Validate() != nil || json.Unmarshal(out.Output, &report) != nil {
		t.Fatal("could not read output containing a NUL byte")
	}
	if !reflect.DeepEqual(report.outputReport, outputReport{Stdout: new("YQBi"), StdoutEncoding: "base64", NextOffset: new(int64(8)), HasMore: true}) {
		t.Fatal("NUL must be encoded without shifting the raw byte cursor")
	}
}

func outputSegment(n int) []workspace.OutputSegment {
	return []workspace.OutputSegment{{Stream: workspace.StreamStdout, Length: n}}
}

func TestModelOutputSeparatesStreamsUnderOneCursor(t *testing.T) {
	t.Parallel()
	mixed := public.ClientOutputRange{
		Data: []byte("a\xe4\xbdE1\xa0bE2"), Offset: 5, NextOffset: 14, EOF: true,
		Segments: []workspace.OutputSegment{
			{Stream: workspace.StreamStdout, Length: 3},
			{Stream: workspace.StreamStderr, Length: 2},
			{Stream: workspace.StreamStdout, Length: 2},
			{Stream: workspace.StreamStderr, Length: 2},
		},
	}
	out, err := json.Marshal(modelOutput(mixed, 5, 100))
	if want := `{"next_offset":14,"eof":true,"stdout":"a你b","stderr":"E1E2"}`; err != nil || string(out) != want {
		t.Fatalf("mixed output = %s, %v, want %s", out, err, want)
	}
	merged := public.ClientOutputRange{Data: []byte("pty"), NextOffset: 3, Segments: []workspace.OutputSegment{{Stream: workspace.StreamTerminal, Length: 3}}}
	if got := modelOutput(merged, 0, 100); !reflect.DeepEqual(got, outputReport{Stdout: new("pty"), NextOffset: new(int64(3))}) {
		t.Fatalf("PTY output = %+v", got)
	}
	if got := modelOutput(public.ClientOutputRange{Offset: 3, NextOffset: 3, EOF: true}, 3, 100); !reflect.DeepEqual(got, outputReport{Stdout: new(""), NextOffset: new(int64(3)), EOF: true}) {
		t.Fatalf("empty output = %+v", got)
	}
	binary := public.ClientOutputRange{Data: []byte("a\xff"), NextOffset: 2, Segments: []workspace.OutputSegment{{Stream: workspace.StreamStdout, Length: 1}, {Stream: workspace.StreamStderr, Length: 1}}}
	if got := modelOutput(binary, 0, 100); *got.Stdout != "a" || got.StdoutEncoding != "" || got.Stderr != "/w==" || got.StderrEncoding != "base64" {
		t.Fatalf("binary stderr = %+v", got)
	}

	noisy := public.ClientOutputRange{Data: []byte(strings.Repeat("o", 4000) + "fatal: boom"), NextOffset: 4011, Segments: []workspace.OutputSegment{
		{Stream: workspace.StreamStdout, Length: 4000}, {Stream: workspace.StreamStderr, Length: 11},
	}}
	if got := modelOutput(noisy, 0, 100); !strings.Contains(*got.Stdout, "tokens truncated...") || got.Stderr != "fatal: boom" || got.HasMore {
		t.Fatalf("a noisy stdout hid stderr or reported unread output: %+v", got)
	}
}

func TestTruncateOutputToTokenBudgetPreservesHeadTailAndUTF8(t *testing.T) {
	t.Parallel()
	head := "HEAD_START_" + strings.Repeat("你", 100)
	middle := strings.Repeat("m", 400)
	tail := strings.Repeat("界", 100) + "_TAIL_ERROR_LINE"
	raw := []byte(head + middle + tail)

	out := truncateOutputToTokenBudget(raw, 40) // 160-byte budget
	if len(out) >= len(raw) {
		t.Fatal("expected output exceeding token budget to be truncated")
	}
	if !strings.HasPrefix(out, "HEAD_START_") {
		t.Fatalf("expected head preserved, got %q", out)
	}
	if !strings.HasSuffix(out, "_TAIL_ERROR_LINE") {
		t.Fatalf("expected tail preserved, got %q", out)
	}
	if !strings.Contains(out, "tokens truncated...") {
		t.Fatalf("expected truncation marker, got %q", out)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("truncated output broke UTF-8 boundary: %q", out)
	}

	if exact := truncateOutputToTokenBudget([]byte("hello world"), 100); exact != "hello world" {
		t.Fatalf("unexpected within-budget result: %q", exact)
	}
}

func TestAwaitEventConflictDiagnostics(t *testing.T) {
	t.Parallel()
	id := newExecutionID()
	call := pendingExecution(domain.PendingCallKindAwaitEvent, fmt.Sprintf(`{"execution_id":%q,"timeout":30,"message":"wait"}`, id))
	_, err := reserveExecutionChecked(call, time.Now())
	if err == nil || !strings.Contains(err.Error(), "cannot mix execution_id") {
		t.Fatalf("expected clear conflict error for mixed await_event args, got %v", err)
	}
	_, err = domain.ParseAwaitEventArgs(jsontext.Value(`{"message":"wait","timeout":10,"event_ids":["terminal:1:exited"]}`))
	if err == nil || !strings.Contains(err.Error(), `use "events"`) {
		t.Fatalf("expected clear hint for event_ids typo, got %v", err)
	}
	_, err = domain.ParseAwaitEventArgs(jsontext.Value(`{"message":"wait","timeout":10,"yield_time_ms":5000}`))
	if err == nil || !strings.Contains(err.Error(), "Cannot mix") {
		t.Fatalf("expected clear conflict error for yield_time_ms in event wait, got %v", err)
	}
}

func TestExecutionOutputRejectsInvalidEvidence(t *testing.T) {
	t.Parallel()
	id := workspace.NewExecutionID()
	call := domain.PendingToolCall{Kind: domain.PendingCallKindAwaitExecution, ExecutionID: id.String()}
	prior := executionReport{ExecutionID: id, Phase: workspace.ExecutionPhaseRunning, TimedOut: true}
	late := public.OutputResult{
		Execution: public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)},
		Output:    public.ClientOutput{Stdout: public.ClientOutputRange{Data: []byte("private"), Segments: outputSegment(7), NextOffset: 7}},
	}
	if out := prior.withOutput(call, id, late, errors.New("revoked")); !out.IsError || !slices.Equal(out.Output, unavailableExecution().toolResult().Output) {
		t.Fatal("a failed read disclosed a late result or the earlier observation")
	}
	other := workspace.NewExecutionID()
	for _, tc := range []struct {
		name  string
		prior executionReport
		read  public.ExecutionResult
	}{
		{"wrong reply", prior, public.ExecutionResult{ExecutionID: other, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}},
		{"wrong prior", executionReport{ExecutionID: other, Phase: workspace.ExecutionPhaseRunning}, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}},
		{"invalid prior phase", executionReport{ExecutionID: id, Phase: workspace.ExecutionPhase(255)}, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseRunning}},
		{"unspecified phase", prior, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseUnspecified}},
		{"unknown phase", prior, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhase(255)}},
		{"premature status", prior, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseRunning, ExitCode: new(int32)}},
		{"unverified signal", prior, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseOutcomeUnknown, Signal: "SIGTERM"}},
		{"free-form signal", prior, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished, Signal: "private diagnostics"}},
		{"invalid signal code", prior, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished, Signal: "SIGTERM", ExitCode: new(int32(128))}},
	} {
		read := public.OutputResult{Execution: tc.read, Output: late.Output}
		out := tc.prior.withOutput(call, id, read, nil)
		if !out.IsError || !slices.Equal(out.Output, unavailableExecution().toolResult().Output) {
			t.Errorf("%s: expected only a sanitized error", tc.name)
		}
	}
}

func TestExecutionReadRejectsUnverifiedOutput(t *testing.T) {
	t.Parallel()
	id := workspace.NewExecutionID()
	call, ok := reserveExecution(pendingExecution(domain.PendingCallKindReadOutput, fmt.Sprintf(`{"execution_id":%q,"name":"Read script output","offset":4}`, id)), time.Now())
	call.WorkspaceID = testWorkspace
	state := domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{call}}
	if !ok || call.Validate() != nil || call.IsAwaitCall() || call.TimeoutAt != nil || needsRecovery(state, false) || state.CanPark(true) {
		t.Fatal("read must retain its dispatch without becoming a wait")
	}
	if _, again := reserveExecution(call, time.Now()); again {
		t.Fatal("reserved read accepted twice")
	}
	stdout := public.ClientOutputRange{Data: []byte("private"), Segments: outputSegment(7), Offset: 4, NextOffset: 11}
	page := public.ClientOutput{Stdout: stdout}
	large := make([]byte, public.MaxClientOutputBytes+1)
	for _, tc := range []struct {
		name      string
		execution workspace.ExecutionID
		output    public.ClientOutput
		err       error
	}{
		{"revoked", id, page, errors.New("private reason")},
		{"wrong attempt", workspace.NewExecutionID(), page, nil},
		{"missing range", id, public.ClientOutput{}, nil},
		{"rewound offset", id, public.ClientOutput{Stdout: public.ClientOutputRange{Offset: 3, NextOffset: 3}}, nil},
		{"oversized", id, public.ClientOutput{Stdout: public.ClientOutputRange{Offset: 4, NextOffset: 4 + int64(len(large)), Data: large, Segments: outputSegment(len(large))}}, nil},
	} {
		result := public.OutputResult{
			Execution: public.ExecutionResult{ExecutionID: tc.execution, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)},
			Output:    tc.output,
		}
		got := executionReport{}.withOutput(call, id, result, tc.err)
		if !got.IsError || !slices.Equal(got.Output, unavailableExecution().toolResult().Output) {
			t.Errorf("%s: returned unverified output", tc.name)
		}
	}
}

func TestExecutionEvidenceAndDeadline(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	call := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"pwd"}`)
	id := workspace.NewExecutionID()
	call.ExecutionID = id.String()
	for _, tc := range []struct {
		phase                    workspace.ExecutionPhase
		deadline                 *time.Time
		exit                     *int32
		signal                   string
		ready, timedOut, isError bool
	}{
		{workspace.ExecutionPhaseRegistered, nil, nil, "", true, false, false},
		{workspace.ExecutionPhaseStartUnconfirmed, new(now.Add(time.Second)), nil, "", false, false, false},
		{workspace.ExecutionPhaseRunning, new(now.Add(time.Second)), nil, "", false, false, false},
		{workspace.ExecutionPhaseRunning, &now, nil, "", true, true, false},
		{workspace.ExecutionPhaseOutcomeUnknown, &now, nil, "", true, false, true},
		{workspace.ExecutionPhaseFinished, &now, new(int32(0)), "", true, false, false},
		{workspace.ExecutionPhaseFinished, &now, new(int32(3)), "", true, false, true},
		{workspace.ExecutionPhaseFinished, &now, nil, "SIGTERM", true, false, true},
		{workspace.ExecutionPhaseFinished, &now, nil, "", true, false, true},
	} {
		call.TimeoutAt = tc.deadline
		observed := public.ExecutionResult{ExecutionID: id, Phase: tc.phase, ExitCode: tc.exit, Signal: tc.signal}
		outcome, ready := executionOutcome(call, id, observed, now)
		if ready != tc.ready {
			t.Fatalf("%s: ready=%v", tc.phase, ready)
		}
		if !ready {
			continue
		}
		result := outcome.toolResult()
		var report executionReport
		if err := json.Unmarshal(result.Output, &report); err != nil || result.Validate() != nil || report.Phase != tc.phase || report.ExecutionID != id || report.TimedOut != tc.timedOut || result.IsError != tc.isError || report.Signal != tc.signal || (report.ExitCode == nil) != (tc.exit == nil) || tc.exit != nil && *report.ExitCode != *tc.exit {
			t.Errorf("%+v: outcome=%s, err=%v", tc, result.Output, err)
		}
	}
	for _, bad := range []public.ExecutionResult{
		{ExecutionID: workspace.NewExecutionID(), Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(0))},
		{ExecutionID: id, Phase: workspace.ExecutionPhaseOutcomeUnknown, ExitCode: new(int32(0))},
		{ExecutionID: id, Phase: workspace.ExecutionPhase(255)},
		{},
	} {
		outcome, ready := executionOutcome(call, id, bad, now)
		result := outcome.toolResult()
		var report executionReport
		if err := json.Unmarshal(result.Output, &report); err != nil || !result.IsError || !ready || report.ExitCode != nil || report.Phase != workspace.ExecutionPhaseUnspecified || report.ExecutionID != id {
			t.Errorf("invalid evidence %+v produced %s", bad, result.Output)
		}
	}
}
