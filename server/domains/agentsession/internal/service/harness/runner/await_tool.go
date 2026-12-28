package runner

import (
	"encoding/json/jsontext"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const eventAwaitProperties = `"events":{
						"type":"array",
						"maxItems":64,
						"items":{"type":"string","minLength":1,"maxLength":256},
						"description":"Optional canonical dynamic event identifiers. Omit or pass an empty array for a timer-only wait."
					},
					"message":{"type":"string","minLength":1,"description":"Briefly tell the user what you are waiting for."},
					"timeout":{"type":"integer","minimum":1,"maximum":9223372036,"description":"Wait timeout duration in whole seconds."}`

func eventAwaitTool() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        domain.AwaitEventToolName,
		Description: "Pause the turn to wait for one or more authorized canonical events or until timeout seconds elapse. Returns the observed event payload, a timeout notice, or an interruption if the user replies.",
		Parameters: jsontext.Value(`{
				"type":"object",
				"properties":{` + eventAwaitProperties + `},
				"required":["message","timeout"],"additionalProperties":false
			}`),
	}
}

func ordinaryToolResult(tenantID uuid.UUID, call domain.PendingToolCall) domain.ToolResult {
	switch call.Name {
	case domain.AwaitEventToolName:
		return awaitToolFallbackResult(call)
	case workspaceConnectToolName:
		return workspaceConnectToolResult(tenantID, call)
	default:
		return unsupportedTool()
	}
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
