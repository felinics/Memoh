package llmprovider

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
)

const unknownWorkspaceLabel = "Unknown"

// Preserve Markdown line breaks in documents, but keep labels on a single line.
var (
	documentText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	fieldText    = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\n", "&#10;", "\r", "&#13;")
	attrText     = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "\n", "&#10;", "\r", "&#13;")
)

// All HTTP providers consume the same text through their native system field.
// Use the final tool offer, never the cached catalog, to describe available actions.
func (s *step) renderPrefix(view domain.AgentContextPrefix) string {
	canRun := s.offers(string(domain.PendingCallKindStartExecution))
	w := view.Workspace
	if !canRun || !w.CLI || !w.CanAgent {
		view.MCPServers = nil
	}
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
	s.writeRuntime(&b, view.Subagent, canRun, w.CLI && w.CanAsk, w.CLI && w.CanAgent)
	b.WriteString(s.basePrompt)
	writeSubagentIdentity(&b, view.Subagent, canRun && w.CLI && w.CanAsk, canRun && w.CLI && w.CanAgent)
	if view.Cwd.EnvironmentID == "" {
		s.writeEnvironmentContext(&b, "", "", nil, nil, nil, view.MCPServers, false, view.SessionName, false)
		return b.String()
	}
	s.writeWorkspacePrefix(&b, view, canRun)
	return b.String()
}

func (s *step) writeWorkspacePrefix(b *strings.Builder, view domain.AgentContextPrefix, canRun bool) {
	w := view.Workspace
	label := fieldText.Replace(w.Name)
	if label == "" {
		label = unknownWorkspaceLabel
	}
	cwd := view.Cwd.Path
	if p := w.Project; p != nil {
		cwd = p.Cwd
		if canRun && len(p.Skills) > 0 {
			writeSkills(b, label, p.Skills)
		}
		if len(p.Instructions) > 0 {
			writeInstructions(b, label, p.Instructions)
		}
	}
	s.writeEnvironmentContext(b, label, cwd, w.InterpreterList(), w.CustomScriptList(), w.Catalog, view.MCPServers, canRun, view.SessionName, w.Project == nil || w.Project.Incomplete)
}

func (s *step) writeEnvironmentContext(
	b *strings.Builder,
	label, cwd string,
	interpreters, customScripts []string,
	catalog *public.WorkspaceCatalog,
	mcpServers []mcppub.ServerSummary,
	canRun bool,
	sessionName string,
	incomplete bool,
) {
	b.WriteString("\n\n<environment_context>\n")
	if label != "" {
		fmt.Fprintf(b, "  <cwd>%s:%s</cwd>\n", label, fieldText.Replace(cwd))
	}
	if canRun && len(interpreters) > 0 {
		b.WriteString("  <interpreters>\n")
		for _, interp := range interpreters {
			fmt.Fprintf(b, "    <interpreter>%s</interpreter>\n", fieldText.Replace(interp))
		}
		b.WriteString("  </interpreters>\n")
	}
	if canRun && len(customScripts) > 0 {
		b.WriteString("  <custom_scripts>\n")
		for _, name := range customScripts {
			fmt.Fprintf(b, "    <script>%s</script>\n", fieldText.Replace(name))
		}
		b.WriteString("  </custom_scripts>\n")
	}
	if canRun && catalog != nil && len(catalog.Workspaces) > 0 {
		writeWorkspaceCatalog(b, catalog.Workspaces)
	}
	if len(mcpServers) > 0 {
		writeMCPServerSummaries(b, mcpServers)
	}
	now := s.currentTime()
	fmt.Fprintf(b, "  <current_date>%s</current_date>\n", now.Format(time.DateOnly))
	fmt.Fprintf(b, "  <timezone>%s</timezone>\n", fieldText.Replace(timezoneName(now)))
	if name := strings.TrimSpace(sessionName); name != "" {
		fmt.Fprintf(b, "  <current_session>\n    <name>%s</name>\n  </current_session>\n", fieldText.Replace(name))
	}
	if incomplete {
		b.WriteString("  <notice>Project context is incomplete. Missing entries do not imply that files are absent.</notice>\n")
	}
	b.WriteString("</environment_context>")
}

func writeMCPServerSummaries(b *strings.Builder, servers []mcppub.ServerSummary) {
	b.WriteString("  <mcp_servers>\n")
	for _, srv := range servers[:min(len(servers), 16)] {
		fmt.Fprintf(
			b,
			"    <server name=\"%s\" scope=\"%s\" transport=\"%s\" status=\"%s\" tools=\"%d\"",
			attrText.Replace(srv.Name),
			attrText.Replace(string(srv.OwnerScope)),
			attrText.Replace(string(srv.Transport)),
			attrText.Replace(string(srv.Status)),
			srv.ToolCount,
		)
		if desc := strings.TrimSpace(srv.Description); desc != "" {
			text := []rune(strings.Join(strings.Fields(desc), " "))
			fmt.Fprintf(b, ">%s</server>\n", fieldText.Replace(string(text[:min(len(text), 80)])))
		} else {
			b.WriteString("/>\n")
		}
	}
	b.WriteString("  </mcp_servers>\n")
}

func writeWorkspaceCatalog(b *strings.Builder, workspaces []public.WorkspaceCatalogEntry) {
	b.WriteString("  <available_workspaces>\n")
	for _, ws := range workspaces {
		name := attrText.Replace(ws.Name)
		if name == "" {
			name = "Unknown"
		}
		avail := attrText.Replace(ws.Availability)
		if avail == "" {
			avail = "unknown"
		}
		if ws.Current {
			fmt.Fprintf(b, "    <workspace id=\"%s\" name=\"%s\" status=\"%s\" current=\"true\">\n", attrText.Replace(ws.ID), name, avail)
		} else {
			fmt.Fprintf(b, "    <workspace id=\"%s\" name=\"%s\" status=\"%s\">\n", attrText.Replace(ws.ID), name, avail)
		}
		if len(ws.Executors) > 0 {
			execs := make([]string, len(ws.Executors))
			for i, ex := range ws.Executors {
				execs[i] = fieldText.Replace(ex)
			}
			fmt.Fprintf(b, "      <executors>%s</executors>\n", strings.Join(execs, ", "))
		}
		if len(ws.CustomScripts) > 0 {
			customs := make([]string, len(ws.CustomScripts))
			for i, cs := range ws.CustomScripts {
				customs[i] = fieldText.Replace(cs)
			}
			fmt.Fprintf(b, "      <custom_scripts>%s</custom_scripts>\n", strings.Join(customs, ", "))
		}
		b.WriteString("    </workspace>\n")
	}
	b.WriteString("  </available_workspaces>\n")
}

func (s *step) currentTime() time.Time {
	if s.Owner != nil && s.Owner.Spec.Now != nil {
		return s.Owner.Spec.Now()
	}
	return time.Now()
}

func timezoneName(now time.Time) string {
	if loc := now.Location(); loc != nil {
		if name := strings.TrimSpace(loc.String()); name != "" && name != "Local" {
			return name
		}
	}
	if tz := strings.TrimSpace(os.Getenv("TZ")); tz != "" {
		return tz
	}
	if zone, _ := now.Zone(); zone != "" {
		return zone
	}
	return "UTC"
}

func (s *step) offers(name string) bool {
	return slices.ContainsFunc(s.tools, func(t llm.ToolDefinition) bool { return t.Name == name })
}

func (s *step) writeRuntime(b *strings.Builder, sub domain.SubagentContext, canRun, canAsk, canAgent bool) {
	canWait := s.offers(domain.AwaitEventToolName)
	canPatch := s.offers(string(domain.PendingCallKindApplyPatch))
	if !canRun && !canWait && !canPatch {
		return
	}
	dynamicEvents := s.acceptsNewDynamicWaits()
	b.WriteString("<built_in_session_runtime_instructions>\n")
	if canRun {
		b.WriteString("- Use `spawn_script` to run regular workspace shell commands or scripts, combining related operations in one call. It uses pipes with separate stdout and stderr; set `tty: true` only for programs that need a terminal. If a process is still running, keep its `execution_id` instead of restarting it.\n")
		if canWait && s.offers(string(domain.PendingCallKindReadOutput)) {
			b.WriteString("- Use `read_output` to read available output or `await_event(execution_id)` to wait for a running execution, continuing from `next_offset`.\n")
		}
		writeSessionCommandGuidance(b, sub, canAsk, canAgent, dynamicEvents)
		if canAgent {
			b.WriteString("- Use `memoh session submit --file <path>` (or `--media <path>`, optionally with `--message` and `--detail high|original`) to read a local workspace image or file into the conversation when visual inspection is needed.\n")
		}
	}
	if canWait {
		b.WriteString("- When work is pending, use `await_event(message, timeout)` with a short, single-line `message` and a positive integer `timeout` in seconds. Never use `sleep` to wait.\n")
		if dynamicEvents {
			b.WriteString("  Pass known canonical event IDs in `events` (e.g. `terminal:<execution_id>:exited`, `ask:<session_id>:<ask_id>:answered`, `session:<session_id>:complete`), or omit `events` for a pure timed delay or recheck. Do not mix `message`/`timeout`/`events` with `execution_id`/`offset`/`yield_time_ms`.\n")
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

func writeSessionCommandGuidance(b *strings.Builder, sub domain.SubagentContext, canAsk, canAgent, dynamicEvents bool) {
	if canAsk {
		b.WriteString("- " + toolcli.AskHintForSession(sub.IsSubagent, dynamicEvents) + "\n")
	}
	if canAgent {
		b.WriteString("- Delegate work to direct child subagents with `memoh agent spawn --name \"<name>\" (--message TEXT | --file PATH)`. Use `memoh session new --message TEXT` for an independent root session. Get your `conversation_id` with `memoh agent status`, then list direct children with `memoh agent list --parent <conversation_id>`. Inspect a child with `memoh agent status --agent <child_id>` or `memoh agent read --agent <child_id>`")
		if canAsk {
			b.WriteString(", and answer child questions with `memoh ask list` / `memoh ask answer <child>:<ask_id>`")
		}
		b.WriteString(".\n")
	}
}

func writeSubagentIdentity(b *strings.Builder, sub domain.SubagentContext, canAsk, canAgent bool) {
	if !sub.IsSubagent {
		return
	}
	b.WriteString("\n\n<subagent_context>\n")
	fmt.Fprintf(b, "You are a delegated child subagent")
	if name := strings.TrimSpace(sub.ChildName); name != "" {
		fmt.Fprintf(b, " (%s)", fieldText.Replace(name))
	}
	if sub.ConversationID != "" {
		fmt.Fprintf(b, " [conversation_id=%s]", fieldText.Replace(sub.ConversationID))
	}
	if sub.ParentConversationID != "" {
		fmt.Fprintf(b, ", delegated by parent conversation %s", fieldText.Replace(sub.ParentConversationID))
	}
	b.WriteString(".\n")
	b.WriteString("- Work on the delegated task and return your final result normally; your completion automatically notifies your parent.\n")
	if canAsk {
		b.WriteString("- If you need clarification or a decision from your parent, use `memoh ask create` (questions route to your direct parent, not the end user).\n")
	}
	if canAgent {
		b.WriteString("- If you are blocked and cannot complete the task, run `memoh session fail --message \"<reason>\"` to fail explicitly and notify your parent.\n")
		b.WriteString("- Never use `memoh agent submit` or `memoh session submit` to message your parent or any ancestor session.\n")
	}
	b.WriteString("</subagent_context>")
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
