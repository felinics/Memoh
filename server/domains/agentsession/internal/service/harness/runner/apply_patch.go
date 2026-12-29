package runner

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

const (
	applyPatchFreeformDescription = "Use the `apply_patch` tool to edit files. This is a FREEFORM tool, so do not wrap the patch in JSON."
	applyPatchLarkGrammar         = "start: begin_patch hunk+ end_patch\n" +
		"begin_patch: \"*** Begin Patch\" LF\n" +
		"end_patch: \"*** End Patch\" LF?\n\n" +
		"hunk: add_hunk | delete_hunk | update_hunk\n" +
		"add_hunk: \"*** Add File: \" filename LF add_line+\n" +
		"delete_hunk: \"*** Delete File: \" filename LF\n" +
		"update_hunk: \"*** Update File: \" filename LF change_move? change?\n" +
		"filename: /(.+)/\n" +
		"add_line: \"+\" /(.*)/ LF -> line\n\n" +
		"change_move: \"*** Move to: \" filename LF\n" +
		"change: (change_context | change_line)+ eof_line?\n" +
		"change_context: (\"@@\" | \"@@ \" /(.+)/) LF\n" +
		"change_line: (\"+\" | \"-\" | \" \") /(.*)/ LF\n" +
		"eof_line: \"*** End of File\" LF\n\n" +
		"%import common.LF"
)

type patchReport struct {
	Changes []patch.Change `json:"changes"`
	Status  patch.Status   `json:"status,omitzero"`
	Error   string         `json:"error,omitzero"`
}

func patchTool() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        string(domain.PendingCallKindApplyPatch),
		Description: fmt.Sprintf(`Use the apply_patch tool to edit files relative to the bound workspace directory (at most %d UTF-8 bytes, no NUL). Start with *** Begin Patch and end with *** End Patch, each on its own line. Use *** Add File: path with + lines, *** Delete File: path, or *** Update File: path with optional *** Move to: path and change chunks (the first chunk may omit @@; later chunks start with @@ or @@ context, and may end with *** End of File). Prefix context with a space (or leave a blank line), removals with - and additions with +. Check each change result before continuing.`, patch.MaxInputBytes),
		Parameters: jsontext.Value(`{
			"type":"object","properties":{
				"patch":{"type":"string","minLength":1},
				"name":{"type":"string","minLength":1,"maxLength":120,"description":"Short, specific, single-line intent in the conversation's language. Describe what this patch changes; do not copy patch text, include secrets, or claim success."}
			},
			"required":["patch","name"],"additionalProperties":false
		}`),
		Custom: &llm.CustomToolFormat{
			Type:       "grammar",
			Syntax:     "lark",
			Definition: applyPatchLarkGrammar,
		},
		CustomDescription: applyPatchFreeformDescription,
	}
}

// A committed dispatch may already have changed files. There is no execution
// to inspect, and a new owner must not try the patch again.
func (t *turn) applyPatch(ctx context.Context, machine domain.AgentStateMachine, call domain.PendingToolCall) error {
	if call.DispatchID != "" {
		return t.completeTool(ctx, machine, call, agentcore.UnknownPatchResult())
	}
	input, err := domain.ParsePatchArguments(call.Arguments)
	if err != nil || call.Kind != domain.PendingCallKindApplyPatch || call.Validate() != nil || patch.Validate(input) != nil {
		return t.completeTool(ctx, machine, call, rejectedPatch("Invalid apply_patch arguments."))
	}
	if t.workspaceOperations == nil {
		return t.completeTool(ctx, machine, call, rejectedPatch("Workspace file editing is unavailable."))
	}
	next := call
	next.DispatchID = uuid.NewV7().String()
	bound, err := t.replaceDispatch(ctx, machine, call, next)
	if errors.Is(err, errNoWorkspace) {
		return t.completeTool(ctx, machine, call, rejectedPatch("No workspace is bound to this session."))
	}
	if err != nil {
		return handoff{err}
	}
	invocation, err := t.invocation(ctx, bound)
	if errors.Is(err, errNoEvidence) {
		return t.completeTool(ctx, machine, bound, agentcore.UnknownPatchResult())
	}
	if err != nil {
		return handoff{err}
	}
	result, err := t.workspaceOperations.ApplyPatch(ctx, invocation)
	if ctx.Err() != nil {
		return handoff{ctx.Err()}
	}
	return t.completeTool(ctx, machine, bound, patchOutcome(input, result, err))
}

func (r patchReport) toolResult() domain.ToolResult {
	output, err := json.Marshal(r)
	if err != nil {
		return agentcore.UnknownPatchResult()
	}
	return domain.ToolResult{Output: output, IsError: r.Error != ""}
}

func rejectedPatch(message string) domain.ToolResult {
	return patchReport{Status: patch.Rejected, Error: message}.toolResult()
}

func patchOutcome(input string, result *patch.Result, err error) domain.ToolResult {
	if err != nil || result == nil || !result.Matches(input) {
		return agentcore.UnknownPatchResult()
	}
	report := patchReport{Changes: result.Changes}
	for _, change := range report.Changes {
		if change.Status != patch.Applied {
			report.Error = "Patch incomplete. Check each change and inspect the files before proceeding. Do not replay the patch."
			return report.toolResult()
		}
	}
	return report.toolResult()
}
