package domain

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
)

func TestValidateToolTitle(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"Build project",
		"  运行单元测试  ",
		strings.Repeat("a", MaxToolTitleRunes),
	} {
		got, err := ValidateToolTitle(raw)
		if err != nil || got != strings.TrimSpace(raw) {
			t.Errorf("ValidateToolTitle(%q) = (%q, %v), want (%q, nil)", raw, got, err, strings.TrimSpace(raw))
		}
	}
	for _, raw := range []string{
		"",
		"   ",
		"line1\nline2",
		"line1\rline2",
		"tab\there",
		"nul\x00byte",
		"sep\u2028line",
		"sep\u2029para",
		string([]byte{0xff}),
		strings.Repeat("a", MaxToolTitleRunes+1),
	} {
		if _, err := ValidateToolTitle(raw); err == nil {
			t.Errorf("ValidateToolTitle(%q) succeeded, want error", raw)
		}
	}
}

func TestToolTitleFromArguments(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args string
		want string
	}{
		{"spawn_script", `{"script":"secret-cmd","name":"Run tests"}`, "Run tests"},
		{"spawn_script", `{"script":"secret-cmd"}`, "Run a script"},
		{"spawn_script", `{"script":"secret-cmd","name":"bad\nname"}`, "Run a script"},
		{"spawn_terminal", `{"cmd":"secret","name":"Inspect logs"}`, "Inspect logs"},
		{"spawn_terminal", `{"cmd":"secret"}`, "Run a command"},
		{"await_event", `{"message":"Wait for deploy","timeout":60}`, "Wait for deploy"},
		{"await_event", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42","message":"Wait for build"}`, "Wait for build"},
		{"await_event", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42"}`, "Wait for script"},
		{"await_event", `{"timeout":10}`, "Wait for events"},
		{"read_output", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42","name":"Read build log"}`, "Read build log"},
		{"read_output", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42"}`, "Read script output"},
		{"write_stdin", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42","data":"secret","name":"Confirm prompt"}`, "Confirm prompt"},
		{"write_stdin", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42","data":"secret"}`, "Send terminal input"},
		{"stop_execution", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42","name":"Stop dev server"}`, "Stop dev server"},
		{"stop_execution", `{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42"}`, "Stop script"},
		{"apply_patch", `{"name":"Update config","patch":"*** Begin Patch\n*** Add File: secret.txt\n+secret\n*** End Patch"}`, "Update config"},
		{"apply_patch", `{"patch":"*** Begin Patch\n*** Add File: secret.txt\n+secret\n*** End Patch"}`, "Apply patch"},
		{"workspace_connect", `{"name":"Show workspace setup command"}`, "Show workspace setup command"},
		{"workspace_connect", `{}`, "Connect workspace"},
		{"custom_tool", `{"name":"private_arg"}`, "custom_tool"},
	}
	for _, tc := range cases {
		got := ToolTitleFromArguments(tc.name, jsontext.Value(tc.args))
		if got != tc.want {
			t.Errorf("ToolTitleFromArguments(%q, %s) = %q, want %q", tc.name, tc.args, got, tc.want)
		}
		if strings.Contains(got, "secret") || strings.Contains(got, "private_arg") {
			t.Errorf("ToolTitleFromArguments(%q) leaked private argument: %q", tc.name, got)
		}
	}
}

func TestParseSpawnScriptMeta(t *testing.T) {
	t.Parallel()
	meta, ok := ParseSpawnScriptMeta(jsontext.Value(`{"script":"pwd","name":"Check dir"}`))
	if !ok || meta.Name != "Check dir" || !meta.NotifyOnExit {
		t.Fatalf("default meta = (%+v, %t), want Name=Check dir NotifyOnExit=true", meta, ok)
	}
	meta, ok = ParseSpawnScriptMeta(jsontext.Value(`{"script":"pwd","name":"Run server","notify_on_exit":false}`))
	if !ok || meta.Name != "Run server" || meta.NotifyOnExit {
		t.Fatalf("explicit false meta = (%+v, %t), want NotifyOnExit=false", meta, ok)
	}
	for _, raw := range []string{``, `{"script":"pwd","notify_on_exit":null}`, `{"script":"pwd","notify_on_exit":"false"}`} {
		if _, ok := ParseSpawnScriptMeta(jsontext.Value(raw)); ok {
			t.Errorf("ParseSpawnScriptMeta(%s) succeeded, want false", raw)
		}
	}
}

func TestInterruptedAndCancelledExecutionResultsPreserveExecutionID(t *testing.T) {
	t.Parallel()
	const execID = "exec_01h2xcejqtf2nbrexx3vqjhp42"
	call := PendingToolCall{
		Kind: PendingCallKindAwaitExecution, ExecutionID: execID,
		WorkspaceID: "workspace", DispatchID: NewToolInstanceID(),
	}
	for _, tc := range []struct {
		fromExecution bool
		reason        string
		message       string
	}{
		{false, "user_input", "Wait interrupted by new user message."},
		{true, "execution_input", "Wait interrupted by new input from an execution."},
	} {
		interrupted := AwaitInterruptedByInputResult(call, tc.fromExecution, time.Unix(1700000000, 0).UTC())
		var parsed awaitResult
		if err := json.Unmarshal(interrupted.Output, &parsed); err != nil {
			t.Fatalf("unmarshal interrupted: %v", err)
		}
		if parsed.Status != "interrupted" || parsed.ExecutionID != execID || parsed.Reason != tc.reason ||
			parsed.Message != tc.message+" The script may still be running in the background." {
			t.Fatalf("unexpected interrupted payload: %+v", parsed)
		}
	}

	cancelled := CancelledExecutionResult(execID)
	if !cancelled.IsError {
		t.Fatal("expected cancelled result to be marked IsError")
	}
	var cancelOut struct {
		ExecutionID string `json:"execution_id"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(cancelled.Output, &cancelOut); err != nil {
		t.Fatalf("unmarshal cancelled: %v", err)
	}
	if cancelOut.ExecutionID != execID || cancelOut.Error == "" {
		t.Fatalf("unexpected cancelled payload: %+v", cancelOut)
	}
}

func TestWriteStdinCanCloseWithOrWithoutData(t *testing.T) {
	t.Parallel()
	const id = `"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42","name":"Finish input"`
	for raw, want := range map[string]WriteStdinArgs{
		`{` + id + `,"close_stdin":true}`:            {CloseStdin: true},
		`{` + id + `,"data":"x","close_stdin":true}`: {Data: "x", CloseStdin: true},
		`{` + id + `,"data":"x"}`:                    {Data: "x"},
	} {
		want.ExecutionID, want.Name = "exec_01h2xcejqtf2nbrexx3vqjhp42", "Finish input"
		if got, err := ParseWriteStdinArguments(jsontext.Value(raw)); err != nil || got != want {
			t.Errorf("%s = %+v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{`{` + id + `}`, `{` + id + `,"data":""}`, `{` + id + `,"close_stdin":false}`, `{` + id + `,"close_stdin":null}`, `{` + id + `,"data":null,"close_stdin":true}`} {
		if _, err := ParseWriteStdinArguments(jsontext.Value(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
