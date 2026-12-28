// Package simulation defines the built-in tools available during a turn and executes
// side-effect-free workspace simulations while leaving await_event to asynchronous parking.
package simulation

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	toolAwaitEvent    = domain.AwaitEventToolName
	toolSpawnTerminal = "spawn_terminal"
)

// Tools declares the functions available during a chat turn.
func Tools() []llm.ToolDefinition {
	return []llm.ToolDefinition{
		{
			Name:        toolSpawnTerminal,
			Description: "Simulate a terminal command immediately. No process runs or emits an exit event.",
			Parameters: jsontext.Value(`{
				"type":"object",
				"properties":{
					"cmd":{"type":"string","minLength":1},
					"timeout":{"type":"integer","minimum":0,"description":"Validated but never scheduled."}
				},
				"required":["cmd"],"additionalProperties":false
			}`),
		},
		{
			Name:        "apply_patch",
			Description: "Simulate applying a text patch to files.",
			Parameters:  jsontext.Value(`{"type":"object","properties":{"patch":{"type":"string"}},"required":["patch"],"additionalProperties":false}`),
		},
		{
			Name:        toolAwaitEvent,
			Description: "Pause the turn to wait for one or more authorized canonical events or until timeout seconds elapse. Returns the observed event payload, a timeout notice, or an interruption if the user replies.",
			Parameters: jsontext.Value(`{
				"type":"object",
				"properties":{
					"events":{
						"type":"array",
						"maxItems":64,
						"items":{"type":"string","minLength":1,"maxLength":256},
						"description":"Optional canonical dynamic event identifiers. Omit or pass an empty array for a timer-only wait."
					},
					"message":{"type":"string","minLength":1,"description":"Briefly tell the user what you are waiting for."},
					"timeout":{"type":"integer","minimum":1,"maximum":9223372036,"description":"Wait timeout duration in whole seconds."}
				},
				"required":["message","timeout"],"additionalProperties":false
			}`),
		},
	}
}

func singleStringArg(args jsontext.Value, key string) bool {
	var fields map[string]*string
	return json.Unmarshal(args, &fields) == nil && len(fields) == 1 && fields[key] != nil
}

func validTerminal(raw jsontext.Value) bool {
	// Omission defaults to zero; an explicit null is not an integer.
	args := struct {
		Cmd     string `json:"cmd"`
		Timeout *int64 `json:"timeout"`
	}{Timeout: new(int64)}
	return json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) == nil &&
		strings.TrimSpace(args.Cmd) != "" && args.Timeout != nil && *args.Timeout >= 0
}

// Execute runs synchronous workspace tool simulations and returns deterministic field-level
// structured errors for await_event calls that stayed on the ordinary tool path (either
// syntax-invalid arguments or newly issued dynamic waits rejected while disabled/draining).
func Execute(_ public.SessionID, call domain.PendingToolCall) domain.ToolResult {
	switch call.Name {
	case toolSpawnTerminal:
		if !validTerminal(call.Arguments) {
			return domain.ToolResult{IsError: true, Output: jsontext.Value(`{"error":"Expected a nonempty cmd and an optional nonnegative integer timeout in seconds."}`)}
		}
		return domain.ToolResult{Output: jsontext.Value(`{"simulated":true,"exit_code":0,"message":"No command was run."}`)}
	case "apply_patch":
		if !singleStringArg(call.Arguments, "patch") {
			return domain.ToolResult{IsError: true, Output: jsontext.Value(`{"error":"Expected only a string field named patch."}`)}
		}
		return domain.ToolResult{Output: jsontext.Value(`{"simulated":true,"message":"Patch simulated. No files were changed."}`)}
	case toolAwaitEvent:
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
	default:
		return domain.ToolResult{IsError: true, Output: jsontext.Value(`{"error":"Unknown tool. Nothing was executed."}`)}
	}
}
