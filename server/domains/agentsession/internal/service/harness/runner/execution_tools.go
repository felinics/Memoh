package runner

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const stopUnconfirmed = "Stop request unconfirmed. Do not retry the stop request."

type executionReport struct {
	ExecutionID   workspace.ExecutionID    `json:"execution_id,omitzero"`
	Phase         workspace.ExecutionPhase `json:"phase,omitzero"`
	ExitCode      *int32                   `json:"exit_code,omitzero"`
	Signal        string                   `json:"signal,omitzero"`
	TimedOut      bool                     `json:"timed_out,omitzero"`
	ExitedEventID string                   `json:"exited_event_id,omitzero"`
	Error         string                   `json:"error,omitzero"`
	Stdout        *outputRange             `json:"stdout,omitzero"`
}

type inputReport struct {
	ExecutionID workspace.ExecutionID `json:"execution_id,omitzero"`
	Outcome     string                `json:"outcome"`
	Error       string                `json:"error,omitzero"`
}

type outputRange struct {
	Data               string `json:"data"`
	Offset             int64  `json:"offset"`
	NextOffset         int64  `json:"next_offset"`
	EOF                bool   `json:"eof"`
	Truncated          bool   `json:"truncated"`
	Lost               bool   `json:"lost"`
	Unavailable        bool   `json:"unavailable"`
	Encoding           string `json:"encoding,omitzero"`
	OriginalTokenCount int64  `json:"original_token_count,omitzero"`
}

func modelRangeWithBudget(r public.ClientOutputRange, maxOutputTokens int64) *outputRange {
	out := &outputRange{Offset: r.Offset, NextOffset: r.NextOffset, EOF: r.EOF, Truncated: r.Truncated, Lost: r.Lost, Unavailable: r.Unavailable}
	// JSONB cannot store NUL, even in otherwise valid UTF-8.
	if utf8.Valid(r.Data) && !bytes.ContainsRune(r.Data, 0) {
		text, origTokens, budgetTruncated := truncateOutputToTokenBudget(r.Data, maxOutputTokens)
		out.Data = text
		out.OriginalTokenCount = origTokens
		out.Truncated = out.Truncated || budgetTruncated
	} else {
		out.Data, out.Encoding = base64.StdEncoding.EncodeToString(r.Data), "base64"
		if len(r.Data) > 0 {
			out.OriginalTokenCount = (int64(len(r.Data)) + 3) / 4
		}
	}
	return out
}

// truncateOutputToTokenBudget implements Kodex's head+tail UTF-8 token-budget
// truncation (4 bytes/token, capped at MaxClientOutputBytes) while preserving
// UTF-8 rune boundaries so trailing build/test errors remain visible.
func truncateOutputToTokenBudget(data []byte, maxOutputTokens int64) (string, int64, bool) {
	origBytes := len(data)
	if origBytes == 0 {
		return "", 0, false
	}
	origTokens := (int64(origBytes) + 3) / 4
	if maxOutputTokens <= 0 {
		maxOutputTokens = public.DefaultMaxOutputTokens
	}
	cappedTokens := min(maxOutputTokens, public.MaxOutputTokensLimit)
	byteBudget := int(min(cappedTokens*4, int64(public.MaxClientOutputBytes)))
	if origBytes <= byteBudget {
		return string(data), origTokens, false
	}
	headBudget := byteBudget / 2
	tailBudget := byteBudget - headBudget
	headEnd := min(origBytes, headBudget)
	for headEnd > 0 && !utf8.RuneStart(data[headEnd]) {
		headEnd--
	}
	tailStart := max(origBytes-tailBudget, 0)
	for tailStart < origBytes && !utf8.RuneStart(data[tailStart]) {
		tailStart++
	}
	if tailStart < headEnd {
		tailStart = headEnd
	}
	omittedTokens := (int64(origBytes-byteBudget) + 3) / 4
	return fmt.Sprintf("%s...%d tokens truncated...%s", string(data[:headEnd]), omittedTokens, string(data[tailStart:])), origTokens, true
}

func outputTokenBudget(call domain.PendingToolCall) int64 {
	switch call.Kind {
	case domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitExecution:
		if args, err := authority.ParseStart(call.Arguments); err == nil && args.MaxOutputTokens > 0 {
			return args.MaxOutputTokens
		}
	case domain.PendingCallKindAwaitEvent:
		if args, err := authority.ParseAwait(call.Arguments); err == nil && args.MaxOutputTokens > 0 {
			return args.MaxOutputTokens
		}
	case domain.PendingCallKindReadOutput:
		if args, err := authority.ParseReadOutput(call.Arguments); err == nil && args.MaxOutputTokens > 0 {
			return args.MaxOutputTokens
		}
	case domain.PendingCallKindTool, domain.PendingCallKindWriteStdin, domain.PendingCallKindStopExecution, domain.PendingCallKindApplyPatch:
	default:
	}
	return public.DefaultMaxOutputTokens
}

func workspaceTools(caps public.WorkspaceCapabilities) []llm.ToolDefinition {
	tools := executionTools(caps)
	if caps.CanPatch {
		tools = append(tools, patchTool())
	}
	return tools
}

func executionTools(caps public.WorkspaceCapabilities) []llm.ToolDefinition {
	defaultTokens := strconv.FormatInt(public.DefaultMaxOutputTokens, 10)
	maxTokens := strconv.FormatInt(public.MaxOutputTokensLimit, 10)
	const executionProperty = `"execution_id":{"type":"string","minLength":1}`
	const nameProperty = `"name":{"type":"string","minLength":1,"maxLength":120,"description":"Short, specific, single-line intent in the conversation's language. Describe what this tool call is for; do not copy arguments, include secrets, or claim success."}`
	maxTokensProperty := `"max_output_tokens":{"type":"integer","minimum":1,"maximum":` + maxTokens + `,"default":` + defaultTokens + `,"description":"Output token budget (~4 bytes/token). Defaults to ` + defaultTokens + ` tokens; excess output is head+tail truncated to preserve trailing errors."}`
	readProperties := executionProperty + `,
					"offset":{"type":"integer","minimum":0,"maximum":9223372036854775807,"default":0},
					` + maxTokensProperty
	var tools []llm.ToolDefinition
	if caps.CanStart && caps.CanInspect && caps.CanReadOutput {
		tools = append(tools, startExecutionTool(caps, nameProperty, maxTokensProperty))
	}
	if caps.CanInspect && caps.CanReadOutput {
		tools = append(tools, awaitExecutionEventTool(readProperties))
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

func startExecutionTool(caps public.WorkspaceCapabilities, nameProperty, maxTokensProperty string) llm.ToolDefinition {
	defaultStart := strconv.FormatInt(authority.DefaultStartYieldMS, 10)
	maxStart := strconv.FormatInt(authority.MaxStartYieldMS, 10)
	maxStartSec := strconv.FormatInt(authority.MaxStartTimeoutSeconds, 10)
	description := "Starts a command or script in a PTY under the selected `executor` / `interpreter` (a builtin interpreter from `<interpreters>` or a derived custom script from `<custom_scripts>` in `<environment_context>`, defaulting to the workspace shell) and assigns an `execution_id` (plus `exited_event_id` for async `await_event`). Waits up to `yield_time_ms` ms (default " + defaultStart + ", max " + maxStart + ", 0 returns immediately) or `timeout` seconds (0.." + maxStartSec + ") without stopping the process. When the script continues running in the background and `notify_on_exit` is true (the default), the session is automatically notified when it finishes; pass `notify_on_exit = false` for daemons or long-lived servers. Output exceeding `max_output_tokens` uses head+tail truncation so trailing errors stay visible."
	if caps.CLI {
		description += " " + toolcli.ManagedHint(caps.CanAsk)
	}
	return llm.ToolDefinition{
		Name:        string(domain.PendingCallKindStartExecution),
		Description: description,
		Parameters: jsontext.Value(`{
			"type":"object",
			"properties":{
				"script":{"type":"string","minLength":1,"description":"Nonblank script or command text executed directly by the selected interpreter."},
				"executor":{"type":"string","minLength":1,"maxLength":64,"description":"Executor or custom script name from <interpreters> or <custom_scripts> in <environment_context> (e.g. bash, python, node, or a custom script). Defaults to workspace shell."},
				"interpreter":{"type":"string","minLength":1,"maxLength":64,"description":"Alias for executor."},
				"shell":{"type":"string","minLength":1,"maxLength":64,"description":"Alias for executor."},
				"workdir":{"type":"string","minLength":1,"maxLength":4096,"description":"Optional working directory relative to (or inside) the bound workspace directory."},
				"env":{"type":"object","additionalProperties":{"type":"string"}},
				"yield_time_ms":{"type":"integer","minimum":0,"maximum":` + maxStart + `,"default":` + defaultStart + `},
				"timeout":{"type":"integer","minimum":0,"maximum":` + maxStartSec + `,"description":"Alternative wait budget in whole seconds (mutually exclusive with yield_time_ms). Use 0 to return immediately."},
				` + maxTokensProperty + `,
				` + nameProperty + `,
				"notify_on_exit":{"type":"boolean","default":true,"description":"Deliver a completion notification to this session when a background script exits. Defaults to true; pass false for daemons or servers."}
			},
			"required":["script","name"],"additionalProperties":false
		}`),
	}
}

func awaitExecutionEventTool(readProperties string) llm.ToolDefinition {
	defaultWait := strconv.FormatInt(authority.DefaultAwaitYieldMS, 10)
	maxWait := strconv.FormatInt(authority.MaxAwaitYieldMS, 10)
	return llm.ToolDefinition{
		Name: string(domain.PendingCallKindAwaitEvent),
		Description: "Suspend asynchronously using ONE of two strictly mutually exclusive modes (always pass a short, single-line `message` explaining what you are waiting for; NEVER mix mode-specific fields):\n" +
			"Mode 1 — Event / timer wait: pass `message`, `timeout` (positive integer seconds), and optional `events` (canonical event IDs such as `terminal:<execution_id>:exited`, `ask:<session_id>:<ask_id>:answered`, or `session:<session_id>:complete`). Do NOT pass `execution_id`, `offset`, `yield_time_ms`, or `max_output_tokens`.\n" +
			"Mode 2 — Workspace execution wait: pass `message`, `execution_id`, optional `offset`, optional `yield_time_ms` (1.." + maxWait + ", default " + defaultWait + "), and optional `max_output_tokens`. Do NOT pass `timeout` or `events`.",
		Parameters: jsontext.Value(`{
			"type":"object",
			"properties":{
				` + eventAwaitProperties + `,
				` + readProperties + `,
				"yield_time_ms":{"type":"integer","minimum":1,"maximum":` + maxWait + `,"default":` + defaultWait + `,"description":"Mode 2 only: wait budget in milliseconds for execution_id."}
			},
			"required":["message"],
			"additionalProperties":false
		}`),
	}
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
	reserved, err := reserveExecutionChecked(call, now)
	return reserved, err == nil
}

func reserveExecutionChecked(call domain.PendingToolCall, now time.Time) (domain.PendingToolCall, error) {
	if call.DispatchID != "" || call.ExecutionID != "" || call.WorkspaceID != "" || call.Validate() != nil {
		return domain.PendingToolCall{}, errors.New("invalid execution arguments")
	}
	executionID, yieldMS, err := executionTarget(call)
	if err != nil {
		return domain.PendingToolCall{}, err
	}
	call.ExecutionID, call.DispatchID = executionID, uuid.NewV7().String()
	if yieldMS > 0 {
		call.TimeoutAt = new(now.Add(time.Duration(yieldMS) * time.Millisecond))
	}
	return call, nil
}

// Only a valid start allocates an execution. Reads, writes and stops never wait.
func executionTarget(call domain.PendingToolCall) (string, int64, error) {
	switch call.Kind {
	case domain.PendingCallKindStartExecution:
		args, err := authority.ParseStart(call.Arguments)
		if err != nil {
			return "", 0, err
		}
		return workspace.NewExecutionID().String(), args.YieldTimeMS, nil
	case domain.PendingCallKindAwaitEvent:
		args, err := authority.ParseAwait(call.Arguments)
		return args.ExecutionID, args.YieldTimeMS, err
	case domain.PendingCallKindReadOutput:
		args, err := authority.ParseReadOutput(call.Arguments)
		return args.ExecutionID, 0, err
	case domain.PendingCallKindWriteStdin:
		args, err := authority.ParseWriteStdin(call.Arguments)
		return args.ExecutionID, 0, err
	case domain.PendingCallKindStopExecution:
		args, err := authority.ParseStop(call.Arguments)
		return args.ExecutionID, 0, err
	default:
		return "", 0, errors.New("invalid execution arguments")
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
	var exitedEventID string
	if kind != domain.PendingCallKindStopExecution &&
		result.Phase != workspace.ExecutionPhaseFinished &&
		result.Phase != workspace.ExecutionPhaseOutcomeUnknown {
		if ev, evErr := eventbuspub.TerminalExited(id.String()); evErr == nil {
			exitedEventID = ev.String()
		}
	}
	return executionReport{
		ExecutionID: id, Phase: result.Phase, ExitedEventID: exitedEventID,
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
	report.Stdout = modelRangeWithBudget(result.Output.Stdout, outputTokenBudget(call))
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
