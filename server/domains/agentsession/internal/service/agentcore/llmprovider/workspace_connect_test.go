package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"reflect"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestWorkspaceConnectDiscoveryWithoutWorkspaceBinding(t *testing.T) {
	t.Parallel()
	connectTool := llm.ToolDefinition{
		Name:       "workspace_connect",
		Parameters: jsontext.Value(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
	owner := &agentcore.Turn{Spec: domain.ProviderTurn{
		Tools: []llm.ToolDefinition{connectTool, {Name: string(domain.PendingCallKindStartExecution)}},
	}}
	bound := &domain.WorkspaceCwd{EnvironmentID: "wks_01h455vb4pex5vsknk084sn02q", Path: "."}

	// Unbound session still discovers workspace_connect; reserved names in spec.Tools are stripped.
	var prefixCalls, wsToolCalls int
	owner.Spec.LoadPrefix = func(context.Context, *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
		prefixCalls++
		return domain.AgentContextPrefix{}, nil
	}
	owner.Spec.WorkspaceTools = func(public.WorkspaceCapabilities) []llm.ToolDefinition {
		wsToolCalls++
		return nil
	}
	unbound := switchStep()
	unbound.Owner = owner
	if err := unbound.loadPrefix(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if got := unbound.streamRequest(nil, "").Tools; !reflect.DeepEqual(got, []llm.ToolDefinition{connectTool}) {
		t.Fatalf("unbound tools = %+v, want [%+v]", got, connectTool)
	}
	if prefixCalls != 0 || wsToolCalls != 0 {
		t.Fatalf("unbound discovery called LoadPrefix=%d WorkspaceTools=%d, want 0, 0", prefixCalls, wsToolCalls)
	}

	// Failed workspace discovery keeps workspace_connect available without adding workspace tools.
	withFailedWS := switchStep()
	withFailedWS.Owner = owner
	withFailedWS.Settings.Cwd = bound
	if err := withFailedWS.loadPrefix(t.Context(), bound); err != nil {
		t.Fatal(err)
	}
	if got := withFailedWS.streamRequest(nil, "").Tools; !reflect.DeepEqual(got, []llm.ToolDefinition{connectTool}) {
		t.Fatalf("failed workspace discovery tools = %+v, want [%+v]", got, connectTool)
	}
	if prefixCalls != 1 || wsToolCalls != 0 {
		t.Fatalf("empty observation called LoadPrefix=%d WorkspaceTools=%d, want 1, 0", prefixCalls, wsToolCalls)
	}

	// Observation with source but no granted tools still exposes only workspace_connect.
	owner.Spec.LoadPrefix = func(context.Context, *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
		prefixCalls++
		return domain.AgentContextPrefix{Workspace: public.WorkspaceCapabilities{Source: "test"}}, nil
	}
	withNoCaps := switchStep()
	withNoCaps.Owner = owner
	withNoCaps.Settings.Cwd = bound
	if err := withNoCaps.loadPrefix(t.Context(), bound); err != nil {
		t.Fatal(err)
	}
	if got := withNoCaps.streamRequest(nil, "").Tools; !reflect.DeepEqual(got, []llm.ToolDefinition{connectTool}) {
		t.Fatalf("no-capability workspace discovery tools = %+v, want [%+v]", got, connectTool)
	}
	if prefixCalls != 2 || wsToolCalls != 1 {
		t.Fatalf("sourced observation called LoadPrefix=%d WorkspaceTools=%d, want 2, 1", prefixCalls, wsToolCalls)
	}

	// Models without tool support receive no tools.
	noTools := switchStep()
	noTools.Owner = owner
	noTools.profile.Model.SupportsTools = new(false)
	if err := noTools.loadPrefix(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if got := noTools.streamRequest(nil, "").Tools; len(got) != 0 {
		t.Fatalf("non-tool model tools = %+v, want empty", got)
	}

	// Ordinary workspace_connect call is accepted regardless of workspace binding.
	_, calls, err := unbound.collectOutput(nil, llm.FinishReasonStop)
	if err != nil || len(calls) != 0 {
		t.Fatalf("empty output: %v %+v", err, calls)
	}
	if err = unbound.loadPrefix(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	item := llm.ToolCallItem{CallID: "wc1", Name: "workspace_connect", Arguments: jsontext.Value(`{}`)}
	_, calls, err = unbound.collectOutput([]llm.InputItem{item}, llm.FinishReasonToolCalls)
	if err != nil || len(calls) != 1 || calls[0].Kind != domain.PendingCallKindTool || calls[0].Name != "workspace_connect" {
		t.Fatalf("collectOutput(workspace_connect) = %+v, err=%v", calls, err)
	}
	execItem := llm.ToolCallItem{CallID: "ex1", Name: string(domain.PendingCallKindStartExecution), Arguments: jsontext.Value(`{"script":"pwd"}`)}
	if _, rejectedCalls, execErr := unbound.collectOutput([]llm.InputItem{execItem}, llm.FinishReasonToolCalls); execErr == nil || len(rejectedCalls) != 0 {
		t.Fatalf("unbound %s must be rejected: calls=%+v err=%v", execItem.Name, rejectedCalls, execErr)
	}
}
