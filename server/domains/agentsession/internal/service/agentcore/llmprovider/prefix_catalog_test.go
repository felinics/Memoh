package llmprovider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/prefix"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
)

func TestPrefixRendersCustomScriptsAndMultiWorkspaceCatalog(t *testing.T) {
	t.Parallel()
	fixedTime := time.Date(2026, time.December, 29, 12, 0, 0, 0, time.UTC)
	view := domain.AgentContextPrefix{
		Cwd: domain.WorkspaceCwd{EnvironmentID: "wks_01h455vb4pex5vsknk084sn02q", Path: "/repo"},
		Workspace: public.WorkspaceCapabilities{
			Name:          "macbook",
			Source:        "conn-1",
			Directory:     "/repo",
			Interpreters:  "zsh,bash,python",
			CustomScripts: "git-apply,pgsql",
			CanStart:      true,
			Catalog: &public.WorkspaceCatalog{
				Workspaces: []public.WorkspaceCatalogEntry{
					{
						ID:            "wks_01h455vb4pex5vsknk084sn02q",
						Name:          "macbook",
						Availability:  "online",
						Current:       true,
						Executors:     []string{"zsh", "bash", "python"},
						CustomScripts: []string{"git-apply", "pgsql"},
					},
					{
						ID:            "wks_01h455vb4pex5vsknk084sn02r",
						Name:          "prod-box",
						Availability:  "online",
						Current:       false,
						Executors:     []string{"bash", "node"},
						CustomScripts: []string{"deploy"},
					},
					{
						ID:           "wks_01h455vb4pex5vsknk084sn02s",
						Name:         "offline-lab",
						Availability: "offline",
						Current:      false,
					},
				},
			},
		},
	}
	s := step{
		Owner:      &agentcore.Turn{Spec: domain.ProviderTurn{Now: func() time.Time { return fixedTime }}},
		basePrompt: "identity",
		tools:      []llm.ToolDefinition{{Name: "spawn_script"}},
	}
	prompt := s.renderPrefix(view)
	for _, marker := range []string{
		"<cwd>macbook:/repo</cwd>",
		"<interpreters>",
		"<interpreter>zsh</interpreter>",
		"<interpreter>python</interpreter>",
		"<custom_scripts>",
		"<script>git-apply</script>",
		"<script>pgsql</script>",
		"<available_workspaces>",
		`<workspace id="wks_01h455vb4pex5vsknk084sn02q" name="macbook" status="online" current="true">`,
		"<executors>zsh, bash, python</executors>",
		"<custom_scripts>git-apply, pgsql</custom_scripts>",
		`<workspace id="wks_01h455vb4pex5vsknk084sn02r" name="prod-box" status="online">`,
		"<executors>bash, node</executors>",
		"<custom_scripts>deploy</custom_scripts>",
		`<workspace id="wks_01h455vb4pex5vsknk084sn02s" name="offline-lab" status="offline">`,
		"</available_workspaces>",
		"<current_date>2026-12-29</current_date>",
	} {
		if !strings.Contains(prompt, marker) {
			t.Fatalf("missing expected marker %q in prompt:\n%s", marker, prompt)
		}
	}
	// Verify prefix.Cache refreshes Catalog across requests within the same turn.
	var cache prefix.Cache
	calls := 0
	probe := func(_ context.Context, req public.BindingRequest) (public.WorkspaceCapabilities, error) {
		calls++
		caps := public.WorkspaceCapabilities{
			Source:        "conn-1",
			Directory:     "/repo",
			Name:          "macbook",
			Interpreters:  "zsh,python",
			CustomScripts: "pgsql",
			CanStart:      true,
		}
		caps.Catalog = view.Workspace.Catalog
		if !req.IncludeContext {
			caps.Catalog = &public.WorkspaceCatalog{Workspaces: view.Workspace.Catalog.Workspaces[:1]}
		}
		return caps, nil
	}
	first, err := cache.Load(t.Context(), &view.Cwd, public.BindingRequest{}, probe)
	if err != nil || first.Workspace.Catalog == nil || len(first.Workspace.Catalog.Workspaces) != 3 {
		t.Fatalf("first cache.Load failed: %+v, %v", first, err)
	}
	second, err := cache.Load(t.Context(), &view.Cwd, public.BindingRequest{}, probe)
	if err != nil || second.Workspace.Catalog == nil || len(second.Workspace.Catalog.Workspaces) != 1 || calls != 2 {
		t.Fatalf("second cache.Load retained an unauthorized catalog entry: %+v, calls=%d, err=%v", second, calls, err)
	}
}

func TestPrefixRendersLightweightMCPServerIndexWithoutSchemas(t *testing.T) {
	t.Parallel()
	fixedTime := time.Date(2026, time.December, 29, 12, 0, 0, 0, time.UTC)
	view := domain.AgentContextPrefix{
		Cwd: domain.WorkspaceCwd{EnvironmentID: "wks_01h455vb4pex5vsknk084sn02q", Path: "/repo"},
		Workspace: public.WorkspaceCapabilities{
			Name:     "macbook",
			Source:   "conn-1",
			CLI:      true,
			CanAgent: true,
		},
		MCPServers: []mcppub.ServerSummary{
			{
				Name:        "github",
				Description: "GitHub <issues> & PRs",
				OwnerScope:  mcppub.OwnerScopeTenant,
				Transport:   mcppub.TransportStreamableHTTP,
				Enabled:     true,
				Status:      mcppub.ServerStatusHealthy,
				ToolCount:   14,
			},
			{
				Name:       "local-db",
				OwnerScope: mcppub.OwnerScopeUser,
				Transport:  mcppub.TransportStdio,
				Enabled:    true,
				Status:     mcppub.ServerStatusIdle,
				ToolCount:  0,
			},
		},
	}
	s := step{
		Owner:      &agentcore.Turn{Spec: domain.ProviderTurn{Now: func() time.Time { return fixedTime }}},
		basePrompt: "identity",
		tools:      []llm.ToolDefinition{{Name: "spawn_script"}},
	}
	prompt := s.renderPrefix(view)
	for _, want := range []string{
		"<mcp_servers>",
		`<server name="github" scope="tenant" transport="streamable_http" status="healthy" tools="14">GitHub &lt;issues&gt; &amp; PRs</server>`,
		`<server name="local-db" scope="user" transport="stdio" status="idle" tools="0"/>`,
		"</mcp_servers>",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("missing expected MCP index marker %q in prompt:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "inputSchema") || strings.Contains(prompt, "input_schema") {
		t.Fatalf("ContextPrefix must not inject full MCP tool schemas:\n%s", prompt)
	}
	s.tools = nil
	if strings.Contains(s.renderPrefix(view), "<mcp_servers>") {
		t.Fatal("MCP index shown without a shell offer")
	}
}
