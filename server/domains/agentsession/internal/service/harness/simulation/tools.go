// Package simulation defines and executes the side-effect-free tools available during a turn.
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
	toolAwaitEvent    = "await_event"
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
			Description: "Simulate a wait. Always returns immediately without listening for events, waiting for a reply or starting a timer.",
			Parameters: jsontext.Value(`{
				"type":"object",
				"properties":{
					"event_ids":{"type":"array","items":{"type":"string","minLength":1},"description":"Terminal exit event IDs from this session. Do not invent IDs."},
					"message":{"type":"string","minLength":1,"description":"Briefly tell the user what you are waiting for."},
					"timeout":{"type":"integer","minimum":1,"description":"Requested duration in whole seconds. Validated but not scheduled."}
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

func validEvent(session public.SessionID, id string) bool {
	kind, rest, _ := strings.Cut(id, ":")
	owner, rest, _ := strings.Cut(rest, ":")
	key, action, _ := strings.Cut(rest, ":")
	return kind == "terminal" && owner == session.String() && key != "" &&
		!strings.ContainsAny(key, " \t\r\n\x00") && action == "exited"
}

func validWait(session public.SessionID, raw jsontext.Value) bool {
	// Omission defaults to an empty list; an explicit null is not an array.
	args := struct {
		EventIDs []string `json:"event_ids"`
		Message  string   `json:"message"`
		Timeout  int64    `json:"timeout"`
	}{EventIDs: []string{}}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil ||
		args.EventIDs == nil || args.Timeout <= 0 || strings.TrimSpace(args.Message) == "" {
		return false
	}
	for _, id := range args.EventIDs {
		if !validEvent(session, id) {
			return false
		}
	}
	return true
}

func Execute(session public.SessionID, call domain.PendingToolCall) domain.ToolResult {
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
		if !validWait(session, call.Arguments) {
			return domain.ToolResult{IsError: true, Output: jsontext.Value(`{"error":"Expected a nonempty message, a positive integer timeout in seconds and optional event_ids belonging to this session."}`)}
		}
		return domain.ToolResult{Output: jsontext.Value(`{"simulated":true,"message":"No wait was performed. No event, user reply or timeout was observed."}`)}
	default:
		return domain.ToolResult{IsError: true, Output: jsontext.Value(`{"error":"Unknown tool. Nothing was executed."}`)}
	}
}
