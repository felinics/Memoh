package llmprovider

import (
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestPrefixRendersSubagentIdentityAndDelegationInstructions(t *testing.T) {
	t.Parallel()
	fixedTime := time.Date(2026, time.December, 29, 15, 0, 0, 0, time.UTC)
	view := domain.AgentContextPrefix{
		SessionName: "audit-worker",
		Subagent: domain.SubagentContext{
			IsSubagent:           true,
			ConversationID:       "01950000-0000-7000-8000-000000000002",
			ParentConversationID: "01950000-0000-7000-8000-000000000001",
			RootConversationID:   "01950000-0000-7000-8000-000000000001",
			ChildName:            "audit-worker",
		},
		Workspace: public.WorkspaceCapabilities{
			Name:     "dev",
			CLI:      true,
			CanAgent: true,
			CanAsk:   true,
		},
	}
	s := step{
		Owner:      &agentcore.Turn{Spec: domain.ProviderTurn{Now: func() time.Time { return fixedTime }}},
		basePrompt: "You are Memoh.",
		tools:      []llm.ToolDefinition{{Name: "spawn_script"}},
	}
	prompt := s.renderPrefix(view)
	for _, marker := range []string{
		"<subagent_context>",
		"audit-worker",
		"01950000-0000-7000-8000-000000000001",
		"memoh agent throw",
		"memoh ask create",
		"Never use `memoh agent submit`",
		"memoh agent spawn --name",
		"memoh ask answer <child>:<ask_id>",
	} {
		if !strings.Contains(prompt, marker) {
			t.Errorf("expected prompt to contain %q, got:\n%s", marker, prompt)
		}
	}
}
