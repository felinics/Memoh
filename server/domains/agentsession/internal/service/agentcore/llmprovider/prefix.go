package llmprovider

import (
	"fmt"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// Preserve Markdown line breaks in documents, but keep labels on a single line.
var (
	documentText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	fieldText    = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\n", "&#10;", "\r", "&#13;")
)

// All HTTP providers consume the same text through their native system field.
// Use the final tool offer, never the cached catalog, to describe available actions.
func (s *step) renderPrefix(view domain.AgentContextPrefix) string {
	canRun := s.offers(string(domain.PendingCallKindStartExecution))
	w := view.Workspace
	var b strings.Builder
	if canRun && w.CLI {
		b.WriteString("<tool_cli_instructions>\n")
		b.WriteString(toolcli.ManagedUsage(w.CanAsk, agentcli.Access{
			Session:        w.CanAgent,
			ProvidersRead:  w.CanReadProviders,
			ProvidersWrite: w.CanWriteProviders,
		}))
		b.WriteString("</tool_cli_instructions>\n\n")
	}
	s.writeRuntime(&b, canRun, w.CLI && w.CanAsk)
	b.WriteString(s.basePrompt)
	if view.Cwd.EnvironmentID == "" {
		return b.String()
	}
	label := fieldText.Replace(w.Name)
	if label == "" {
		label = "Unknown"
	}
	cwd := view.Cwd.Path
	if p := w.Project; p != nil {
		cwd = p.Cwd
		if canRun && len(p.Skills) > 0 {
			writeSkills(&b, label, p.Skills)
		}
		if len(p.Instructions) > 0 {
			writeInstructions(&b, label, p.Instructions)
		}
	}
	fmt.Fprintf(&b, "\n\n<environment_context>\n  <cwd>%s:%s</cwd>\n", label, fieldText.Replace(cwd))
	if canRun && w.Shell != "" {
		fmt.Fprintf(&b, "  <interpreters>\n    <interpreter>%s</interpreter>\n  </interpreters>\n", fieldText.Replace(w.Shell))
	}
	if w.Project == nil || w.Project.Incomplete {
		b.WriteString("  <notice>Project context is incomplete. Missing entries do not imply that files are absent.</notice>\n")
	}
	b.WriteString("</environment_context>")
	return b.String()
}

func (s *step) offers(name string) bool {
	return slices.ContainsFunc(s.tools, func(t llm.ToolDefinition) bool { return t.Name == name })
}

func (s *step) writeRuntime(b *strings.Builder, canRun, canAsk bool) {
	canWait := s.offers(domain.AwaitEventToolName)
	canPatch := s.offers(string(domain.PendingCallKindApplyPatch))
	if !canRun && !canWait && !canPatch {
		return
	}
	b.WriteString("<built_in_session_runtime_instructions>\n")
	if canRun {
		b.WriteString("- Use `spawn_script` to run regular workspace shell commands or scripts in a PTY, combining related operations in one call. If a process is still running, keep its `execution_id` instead of restarting it.\n")
		if canWait && s.offers(string(domain.PendingCallKindReadOutput)) {
			b.WriteString("- Use `read_output` to read available output or `await_event(execution_id)` to wait for a running execution, continuing from `next_offset`.\n")
		}
		if canAsk {
			b.WriteString("- " + toolcli.AskHint + "\n")
		}
	}
	if canWait {
		b.WriteString("- When work is pending, use `await_event(message, timeout)` with a short, single-line `message` and a positive integer `timeout` in seconds. Never use `sleep` to wait.\n")
		if s.acceptsNewDynamicWaits() {
			b.WriteString("  Pass known canonical event IDs in `events`, or omit `events` for a pure timed delay or recheck.\n")
		} else {
			b.WriteString("  Dynamic event waits are unavailable. Omit events.\n")
		}
	}
	if canPatch {
		b.WriteString("- Use `apply_patch` to edit workspace files.\n")
	}
	b.WriteString("- End your turn only when work is complete and only the user's next input remains. Give the result or blocker directly in the conversation's language.\n")
	b.WriteString("- Before ending your turn, ask yourself what you would do next if the user simply replied \"keep going.\" If that next step would meaningfully improve, complete, or verify the requested result within scope, do it now and reassess.\n")
	b.WriteString("</built_in_session_runtime_instructions>\n\n")
}

func writeSkills(b *strings.Builder, label string, skills []public.Skill) {
	b.WriteString("\n\n<skills_instructions>\n## Skills\n\n### Available skills\n")
	for _, skill := range skills {
		fmt.Fprintf(b, "- name: %s\n  description: %s\n  path: %s:%s\n", fieldText.Replace(skill.Name), fieldText.Replace(skill.Description), label, fieldText.Replace(skill.Path))
	}
	b.WriteString("</skills_instructions>")
}

func writeInstructions(b *strings.Builder, label string, docs []public.ProjectInstruction) {
	b.WriteString("\n\n# AGENTS.md instructions\n\n<INSTRUCTIONS>")
	for _, doc := range docs {
		fmt.Fprintf(b, "\nSource: %s:%s\n%s\n", label, fieldText.Replace(doc.Path), documentText.Replace(doc.Text))
	}
	b.WriteString("</INSTRUCTIONS>")
}
