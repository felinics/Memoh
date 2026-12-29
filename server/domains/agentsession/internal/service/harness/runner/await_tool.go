package runner

import (
	"context"
	"encoding/json/jsontext"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const eventAwaitProperties = `"events":{
						"type":"array",
						"maxItems":64,
						"items":{"type":"string","minLength":1,"maxLength":256},
						"description":"Mode 1 only: optional canonical dynamic event IDs (e.g. terminal:<execution_id>:exited, ask:<session_id>:<ask_id>:answered, session:<session_id>:complete). Omit or pass an empty array for a timer-only wait."
					},
					"message":{"type":"string","minLength":1,"maxLength":120,"description":"Short, specific, single-line reason for waiting, in the conversation's language. Do not copy arguments, include secrets, or predict the result."},
					"timeout":{"type":"integer","minimum":1,"maximum":9223372036,"description":"Mode 1 only: wait timeout duration in whole seconds."}`

func eventAwaitTool() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        domain.AwaitEventToolName,
		Description: "Use `await_event(message, timeout, events?)` to suspend pending work until any listed event, user input, or `timeout` in whole seconds arrives. Pass known canonical event IDs in `events`, or omit `events` for a pure timed delay or recheck.",
		Parameters: jsontext.Value(`{
				"type":"object",
				"properties":{` + eventAwaitProperties + `},
				"required":["message","timeout"],"additionalProperties":false
			}`),
	}
}

func (t *turn) ordinaryToolResult(ctx context.Context, call domain.PendingToolCall) domain.ToolResult {
	switch call.Name {
	case domain.AwaitEventToolName:
		return awaitToolFallbackResult(call)
	case workspaceConnectToolName:
		return t.workspaceConnectToolResult(ctx, call)
	default:
		return unsupportedTool()
	}
}

func ordinaryToolResult(tenantID uuid.UUID, call domain.PendingToolCall) domain.ToolResult {
	t := &turn{session: domain.Session{TenantID: tenantID}}
	return t.ordinaryToolResult(context.Background(), call)
}

func awaitToolFallbackResult(call domain.PendingToolCall) domain.ToolResult {
	args, err := domain.ParseAwaitEventArgs(call.Arguments)
	if err != nil {
		return domain.AwaitValidationErrorResult(err)
	}
	if len(args.Events) > 0 {
		return domain.AwaitStructuredErrorResult(
			domain.AwaitErrCodeDynamicEventsDisabled,
			"events",
			"Dynamic event waits are disabled; omit events for a timer-only wait.",
		)
	}
	return domain.AwaitStructuredErrorResult(
		domain.AwaitErrCodeInvalidArguments,
		"",
		"Valid await_event calls must be executed through the asynchronous wait lifecycle.",
	)
}
