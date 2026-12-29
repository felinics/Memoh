package runner

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const stopUnconfirmed = "Stop request unconfirmed. Do not retry the stop request."

type executionReport struct {
	ExecutionID workspace.ExecutionID    `json:"execution_id,omitzero"`
	Phase       workspace.ExecutionPhase `json:"phase,omitzero"`
	ExitCode    *int32                   `json:"exit_code,omitzero"`
	Signal      string                   `json:"signal,omitzero"`
	TimedOut    bool                     `json:"timed_out,omitzero"`
	Error       string                   `json:"error,omitzero"`
	Stdout      *outputRange             `json:"stdout,omitzero"`
}

type inputReport struct {
	ExecutionID workspace.ExecutionID `json:"execution_id,omitzero"`
	Outcome     string                `json:"outcome"`
	Error       string                `json:"error,omitzero"`
}

type outputRange struct {
	Data        string `json:"data"`
	Offset      int64  `json:"offset"`
	NextOffset  int64  `json:"next_offset"`
	EOF         bool   `json:"eof"`
	Truncated   bool   `json:"truncated"`
	Lost        bool   `json:"lost"`
	Unavailable bool   `json:"unavailable"`
	Encoding    string `json:"encoding,omitzero"`
}

func modelRange(r public.ClientOutputRange) *outputRange {
	out := &outputRange{Offset: r.Offset, NextOffset: r.NextOffset, EOF: r.EOF, Truncated: r.Truncated, Lost: r.Lost, Unavailable: r.Unavailable}
	// JSONB cannot store NUL, even in otherwise valid UTF-8.
	if utf8.Valid(r.Data) && !bytes.ContainsRune(r.Data, 0) {
		out.Data = string(r.Data)
	} else {
		out.Data, out.Encoding = base64.StdEncoding.EncodeToString(r.Data), "base64"
	}
	return out
}

func workspaceTools(caps public.WorkspaceCapabilities) []llm.ToolDefinition {
	tools := executionTools(caps)
	if caps.CanPatch {
		tools = append(tools, patchTool())
	}
	return tools
}

func executionTools(caps public.WorkspaceCapabilities) []llm.ToolDefinition {
	defaultStart := strconv.FormatInt(authority.DefaultStartYieldMS, 10)
	maxStart := strconv.FormatInt(authority.MaxStartYieldMS, 10)
	defaultWait := strconv.FormatInt(authority.DefaultAwaitYieldMS, 10)
	maxWait := strconv.FormatInt(authority.MaxAwaitYieldMS, 10)
	const executionProperty = `"execution_id":{"type":"string","minLength":1}`
	const readProperties = executionProperty + `,
					"offset":{"type":"integer","minimum":0,"maximum":9223372036854775807,"default":0}`
	const nameProperty = `"name":{"type":"string","minLength":1,"maxLength":120,"description":"Short, specific, single-line intent in the conversation's language. Describe what this tool call is for; do not copy arguments, include secrets, or claim success."}`
	var tools []llm.ToolDefinition
	if caps.CanStart && caps.CanInspect && caps.CanReadOutput {
		description := "Starts a shell command or script in a PTY in the bound workspace directory and assigns an `execution_id`. Waits up to `yield_time_ms` milliseconds (default " + defaultStart + ", maximum " + maxStart + ", 0 returns immediately) before returning status and available output without stopping the process. When the script continues running in the background and `notify_on_exit` is true (the default), the session is automatically notified when it finishes; pass `notify_on_exit = false` for daemons or long-lived servers."
		if caps.CLI {
			description += " " + toolcli.ManagedHint(caps.CanAsk)
		}
		tools = append(tools, llm.ToolDefinition{
			Name:        string(domain.PendingCallKindStartExecution),
			Description: description,
			Parameters: jsontext.Value(`{
				"type":"object",
				"properties":{
					"script":{"type":"string","minLength":1},
					"env":{"type":"object","additionalProperties":{"type":"string"}},
					"yield_time_ms":{"type":"integer","minimum":0,"maximum":` + maxStart + `,"default":` + defaultStart + `},
					` + nameProperty + `,
					"notify_on_exit":{"type":"boolean","default":true,"description":"Deliver a completion notification to this session when a background script exits. Defaults to true; pass false for daemons or servers."}
				},
				"required":["script","name"],"additionalProperties":false
			}`),
		})
	}
	if caps.CanInspect && caps.CanReadOutput {
		tools = append(tools, llm.ToolDefinition{
			Name:        string(domain.PendingCallKindAwaitEvent),
			Description: "Wait asynchronously in one of two mutually exclusive forms (always pass a short, single-line `message` explaining what you are waiting for): (1) event or timer wait with `message`, `timeout` in whole seconds, and optional `events`; or (2) workspace execution wait with `message`, `execution_id`, optional `offset`, and `yield_time_ms` (default " + defaultWait + ", maximum " + maxWait + ") to return status and available output without stopping the process.",
			Parameters: jsontext.Value(`{
				"type":"object",
				"properties":{
					` + eventAwaitProperties + `,
					` + readProperties + `,
					"yield_time_ms":{"type":"integer","minimum":1,"maximum":` + maxWait + `,"default":` + defaultWait + `}
				},
				"required":["message"],
				"additionalProperties":false
			}`),
		})
	}
	if caps.CanReadOutput {
		tools = append(tools, llm.ToolDefinition{
			Name:        string(domain.PendingCallKindReadOutput),
			Description: "Read available PTY output immediately for an `execution_id` started in this session. Pass `next_offset` as `offset` to continue; a returned `offset` larger than requested indicates a gap. `data` is UTF-8 unless `encoding` is `base64`.",
			Parameters: jsontext.Value(`{
				"type":"object","properties":{` + readProperties + `,` + nameProperty + `},
				"required":["execution_id","name"],"additionalProperties":false
			}`),
		})
	}
	return append(tools, executionControlTools(caps, executionProperty, nameProperty)...)
}

func executionControlTools(caps public.WorkspaceCapabilities, executionProperty, nameProperty string) []llm.ToolDefinition {
	var tools []llm.ToolDefinition
	if caps.CanWriteStdin {
		tools = append(tools, llm.ToolDefinition{
			Name:        string(domain.PendingCallKindWriteStdin),
			Description: "Write verbatim UTF-8 input to a running `execution_id` started in this session without appending a newline.",
			Parameters: jsontext.Value(`{
				"type":"object","properties":{` + executionProperty + `,"data":{"type":"string","minLength":1},` + nameProperty + `},
				"required":["execution_id","data","name"],"additionalProperties":false
			}`),
		})
	}
	if caps.CanStop && caps.CanInspect {
		tools = append(tools, llm.ToolDefinition{
			Name:        string(domain.PendingCallKindStopExecution),
			Description: "Request a stop for a running `execution_id` started in this session and return its current status without waiting or reading output.",
			Parameters: jsontext.Value(`{
				"type":"object","properties":{` + executionProperty + `,` + nameProperty + `},
				"required":["execution_id","name"],"additionalProperties":false
			}`),
		})
	}
	return tools
}

// Only an unbound invocation may reserve an execution.
func reserveExecution(call domain.PendingToolCall, now time.Time) (domain.PendingToolCall, bool) {
	if call.DispatchID != "" || call.ExecutionID != "" || call.WorkspaceID != "" || call.Validate() != nil {
		return domain.PendingToolCall{}, false
	}
	executionID, yieldMS, ok := executionTarget(call)
	if !ok {
		return domain.PendingToolCall{}, false
	}
	call.ExecutionID, call.DispatchID = executionID, uuid.NewV7().String()
	if yieldMS > 0 {
		call.TimeoutAt = new(now.Add(time.Duration(yieldMS) * time.Millisecond))
	}
	return call, true
}

// Only a valid start allocates an execution. Reads, writes and stops never wait.
func executionTarget(call domain.PendingToolCall) (string, int64, bool) {
	switch call.Kind {
	case domain.PendingCallKindStartExecution:
		args, err := authority.ParseStart(call.Arguments)
		if err != nil {
			return "", 0, false
		}
		return workspace.NewExecutionID().String(), args.YieldTimeMS, true
	case domain.PendingCallKindAwaitEvent:
		args, err := authority.ParseAwait(call.Arguments)
		return args.ExecutionID, args.YieldTimeMS, err == nil
	case domain.PendingCallKindReadOutput:
		args, err := authority.ParseReadOutput(call.Arguments)
		return args.ExecutionID, 0, err == nil
	case domain.PendingCallKindWriteStdin:
		args, err := authority.ParseWriteStdin(call.Arguments)
		return args.ExecutionID, 0, err == nil
	case domain.PendingCallKindStopExecution:
		args, err := authority.ParseStop(call.Arguments)
		return args.ExecutionID, 0, err == nil
	default:
		return "", 0, false
	}
}

func (report inputReport) toolResult() domain.ToolResult {
	output, err := json.Marshal(report)
	if err != nil {
		return domain.ToolResult{Output: jsontext.Value(`{"outcome":"unknown"}`), IsError: true}
	}
	return domain.ToolResult{Output: output, IsError: report.Outcome != public.InputOutcomeOK}
}

func (report executionReport) toolResult() domain.ToolResult {
	output, err := json.Marshal(report)
	if err != nil {
		return domain.ToolResult{Output: jsontext.Value(`{"error":"Invalid execution response."}`), IsError: true}
	}
	return domain.ToolResult{Output: output, IsError: report.Error != ""}
}

// A read must not rewind below the cursor persisted in the invocation.
// A returned offset strictly greater than requested explicitly marks a gap.
func matchesOutput(call domain.PendingToolCall, output public.ClientOutput) bool {
	if !output.Valid() {
		return false
	}
	var wantOffset int64
	switch call.Kind {
	case domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitExecution:
		wantOffset = 0
	case domain.PendingCallKindAwaitEvent:
		args, err := authority.ParseAwait(call.Arguments)
		if err != nil || args.ExecutionID != call.ExecutionID {
			return false
		}
		wantOffset = args.Offset
	case domain.PendingCallKindReadOutput:
		args, err := authority.ParseReadOutput(call.Arguments)
		if err != nil || args.ExecutionID != call.ExecutionID {
			return false
		}
		wantOffset = args.Offset
	default:
		return false
	}
	return output.Stdout.Offset >= wantOffset
}

// Discard even a matching partial reply when the connector returns an error.
func executionSummary(kind domain.PendingCallKind, id workspace.ExecutionID, result public.ExecutionResult, err error) (executionReport, error) {
	if err != nil || id.IsZero() || result.ExecutionID != id || !result.HasValidExitEvidence() {
		return executionReport{}, errNoEvidence
	}
	return executionReport{
		ExecutionID: id, Phase: result.Phase,
		ExitCode: result.ExitCode, Signal: result.Signal, Error: executionError(kind, result),
	}, nil
}

func checkedStopResult(id workspace.ExecutionID, result public.ExecutionResult, err error) (executionReport, error) {
	// A refusal or malformed reply is final. Only a missing stop reply
	// warrants a new, independently authorized inspection.
	if err != nil && result == (public.ExecutionResult{}) {
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind == apperr.KindPrecondition || ae.Kind == apperr.KindDependency || ae.Kind == apperr.KindTimeout {
			return executionReport{}, errStopReplyLost
		}
	}
	return executionSummary(domain.PendingCallKindStopExecution, id, result, err)
}

func unavailableExecution() executionReport {
	return executionReport{Error: "Execution result unavailable. Do not retry the command."}
}

// Only a confirmed finish can correct an unknown outcome.
func executionPhaseRank(phase workspace.ExecutionPhase) int {
	return slices.Index([]workspace.ExecutionPhase{
		workspace.ExecutionPhaseRegistered,
		workspace.ExecutionPhaseStartUnconfirmed,
		workspace.ExecutionPhaseRunning,
		workspace.ExecutionPhaseOutcomeUnknown,
		workspace.ExecutionPhaseFinished,
	}, phase)
}

// The command's exit status does not determine whether a read or stop succeeded.
func executionError(kind domain.PendingCallKind, result public.ExecutionResult) string {
	switch kind {
	case domain.PendingCallKindReadOutput, domain.PendingCallKindStopExecution:
		return ""
	case domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitExecution, domain.PendingCallKindAwaitEvent:
		if result.Phase == workspace.ExecutionPhaseOutcomeUnknown {
			return "Execution outcome unknown. Do not retry the command."
		}
		if result.Phase == workspace.ExecutionPhaseFinished && (result.ExitCode == nil || *result.ExitCode != 0 || result.Signal != "") {
			return "Execution did not finish successfully."
		}
	default:
		return "Invalid execution response."
	}
	return ""
}

func (report executionReport) withOutput(call domain.PendingToolCall, id workspace.ExecutionID, result public.OutputResult, err error) domain.ToolResult {
	current, err := executionSummary(call.Kind, id, result.Execution, err)
	if err != nil || !matchesOutput(call, result.Output) {
		return unavailableExecution().toolResult()
	}
	switch {
	case call.Kind == domain.PendingCallKindReadOutput:
		report = current
	case report.ExecutionID != current.ExecutionID || executionPhaseRank(report.Phase) < 0:
		return unavailableExecution().toolResult()
	case executionPhaseRank(current.Phase) > executionPhaseRank(report.Phase):
		// A stronger verdict cannot undo an elapsed wait.
		report.Phase, report.Error = current.Phase, current.Error
		report.ExitCode, report.Signal = current.ExitCode, current.Signal
	}
	report.Stdout = modelRange(result.Output.Stdout)
	return report.toolResult()
}

// A notification, stop request or elapsed wait never supplies an exit status.
func executionOutcome(call domain.PendingToolCall, id workspace.ExecutionID, result public.ExecutionResult, now time.Time) (executionReport, bool) {
	report, err := executionSummary(call.Kind, id, result, nil)
	if err != nil {
		report = unavailableExecution()
		report.ExecutionID = id
		return report, true
	}
	return report.afterWait(call.TimeoutAt, now)
}

func (report executionReport) afterWait(deadline *time.Time, now time.Time) (executionReport, bool) {
	if report.Phase != workspace.ExecutionPhaseOutcomeUnknown && report.Phase != workspace.ExecutionPhaseFinished && deadline != nil {
		if now.Before(*deadline) {
			return executionReport{}, false
		}
		report.TimedOut = true
	}
	return report, true
}
