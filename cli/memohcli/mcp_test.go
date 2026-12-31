package memohcli_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type fakeMCPServer struct {
	agentsessionv1connect.UnimplementedMcpServiceHandler
	sitev1connect.UnimplementedSiteServiceHandler
	mu           sync.Mutex
	lastCreate   *agentsessionv1.CreateMcpServerRequest
	lastTransfer *agentsessionv1.TransferMcpServerScopeRequest
	lastCall     *agentsessionv1.CallMcpToolRequest
	lastEnabled  *agentsessionv1.SetMcpServerEnabledRequest
	server       *agentsessionv1.McpServer
	tools        []*agentsessionv1.McpTool
}

func (s *fakeMCPServer) ListMcpServers(_ context.Context, _ *agentsessionv1.ListMcpServersRequest) (*agentsessionv1.ListMcpServersResponse, error) {
	return &agentsessionv1.ListMcpServersResponse{Items: []*agentsessionv1.McpServer{s.server}}, nil
}

func (s *fakeMCPServer) GetMcpServer(_ context.Context, _ *agentsessionv1.GetMcpServerRequest) (*agentsessionv1.GetMcpServerResponse, error) {
	return &agentsessionv1.GetMcpServerResponse{Server: s.server, Tools: s.tools}, nil
}

func (s *fakeMCPServer) CreateMcpServer(_ context.Context, req *agentsessionv1.CreateMcpServerRequest) (*agentsessionv1.CreateMcpServerResponse, error) {
	s.mu.Lock()
	s.lastCreate = req
	s.mu.Unlock()
	return &agentsessionv1.CreateMcpServerResponse{Server: s.server, Tools: s.tools}, nil
}

func (s *fakeMCPServer) DeleteMcpServer(_ context.Context, _ *agentsessionv1.DeleteMcpServerRequest) (*agentsessionv1.DeleteMcpServerResponse, error) {
	return &agentsessionv1.DeleteMcpServerResponse{ServerId: s.server.GetId(), Name: s.server.GetName()}, nil
}

func (s *fakeMCPServer) SetMcpServerEnabled(_ context.Context, req *agentsessionv1.SetMcpServerEnabledRequest) (*agentsessionv1.SetMcpServerEnabledResponse, error) {
	s.mu.Lock()
	s.lastEnabled = req
	s.mu.Unlock()
	return &agentsessionv1.SetMcpServerEnabledResponse{Server: s.server}, nil
}

func (s *fakeMCPServer) ReconnectMcpServer(_ context.Context, _ *agentsessionv1.ReconnectMcpServerRequest) (*agentsessionv1.ReconnectMcpServerResponse, error) {
	return &agentsessionv1.ReconnectMcpServerResponse{Server: s.server, Tools: s.tools}, nil
}

func (s *fakeMCPServer) TransferMcpServerScope(_ context.Context, req *agentsessionv1.TransferMcpServerScopeRequest) (*agentsessionv1.TransferMcpServerScopeResponse, error) {
	s.mu.Lock()
	s.lastTransfer = req
	s.mu.Unlock()
	return &agentsessionv1.TransferMcpServerScopeResponse{Server: s.server}, nil
}

func (s *fakeMCPServer) CallMcpTool(_ context.Context, req *agentsessionv1.CallMcpToolRequest) (*agentsessionv1.CallMcpToolResponse, error) {
	s.mu.Lock()
	s.lastCall = req
	s.mu.Unlock()
	return &agentsessionv1.CallMcpToolResponse{
		ServerId:    s.server.GetId(),
		ServerName:  s.server.GetName(),
		ToolName:    req.GetToolName(),
		ContentJson: `[{"type":"text","text":"issue #42"}]`,
	}, nil
}

func (s *fakeMCPServer) GetCliCatalog(_ context.Context, req *sitev1.GetCliCatalogRequest) (*sitev1.GetCliCatalogResponse, error) {
	entries := []*sitev1.CliCatalogEntry{
		{
			Path:    []string{"mcp", "list"},
			Group:   "mcp",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
			Summary: "List visible MCP servers",
			Forms:   []string{"memoh mcp list [--scope user|tenant] [--enabled true|false]"},
		},
		{
			Path:    []string{"tool", "list"},
			Group:   "tool",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
			Summary: "List available top-level command groups and enabled MCP servers",
			Forms:   []string{"memoh tool list"},
		},
		{
			Path:    []string{"tool", "call"},
			Group:   "tool",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF,
			Summary: "Invoke an MCP tool on demand",
			Forms:   []string{"memoh tool call <server> <tool> [--args JSON | --file PATH]"},
		},
		{
			Path:    []string{"tool", s.server.GetName()},
			Group:   "tool",
			Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_SERVER,
			Summary: "GitHub MCP server",
			Forms:   []string{"memoh tool github [<tool> [--args JSON | --file PATH]]"},
		},
	}
	path := req.GetPath()
	if len(path) >= 2 && path[0] == "tool" && path[1] == s.server.GetName() {
		for _, tool := range s.tools {
			entries = append(entries, &sitev1.CliCatalogEntry{
				Path:    []string{"tool", s.server.GetName(), tool.GetName()},
				Group:   "tool",
				Kind:    sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_TOOL,
				Summary: tool.GetDescription(),
				Forms:   []string{"memoh tool " + s.server.GetName() + " " + tool.GetName() + " [--args JSON | --file PATH]"},
				Detail:  tool.GetDescription() + "\n\nInput schema:\n" + tool.GetInputSchemaJson(),
			})
		}
	}
	var matched []*sitev1.CliCatalogEntry
	for _, entry := range entries {
		if len(entry.GetPath()) >= len(path) && slices.Equal(entry.GetPath()[:len(path)], path) {
			matched = append(matched, entry)
		}
	}
	return &sitev1.GetCliCatalogResponse{Entries: matched}, nil
}

func newCustomerMCP(t *testing.T) (*fakeMCPServer, func(...string) string) {
	t.Helper()
	svc := &fakeMCPServer{
		server: &agentsessionv1.McpServer{
			Id:         "mcps_01h455vb4pex5vsknk084sn02q",
			Name:       "github",
			OwnerScope: agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_USER,
			Transport:  agentsessionv1.McpTransport_MCP_TRANSPORT_STREAMABLE_HTTP,
			Enabled:    true,
			Status:     agentsessionv1.McpServerStatus_MCP_SERVER_STATUS_HEALTHY,
			ToolCount:  2,
			TransportConfig: &agentsessionv1.McpServer_StreamableHttp{
				StreamableHttp: &agentsessionv1.McpStreamableHttpConfig{Url: "https://mcp.github.example/mcp"},
			},
		},
		tools: []*agentsessionv1.McpTool{{
			Name:            "list_issues",
			Description:     "List repository issues",
			InputSchemaJson: `{"type":"object"}`,
		}, {
			Name:            "list",
			Description:     "List repositories",
			InputSchemaJson: `{"type":"object"}`,
		}},
	}
	srv := connect.NewServer()
	agentsessionv1connect.RegisterMcpServiceHandler(srv, svc)
	sitev1connect.RegisterSiteServiceHandler(srv, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)

	env := map[string]string{
		"XDG_CONFIG_HOME": t.TempDir(),
		runtime.EnvServer: httpSrv.URL,
		runtime.EnvToken:  "mc_pat_test",
		runtime.EnvTeam:   "tnt_test",
	}
	run := func(args ...string) string {
		t.Helper()
		app := memohcli.NewApp()
		app.Getenv = func(k string) string { return env[k] }
		var out, errBuf bytes.Buffer
		app.Stdout, app.Stderr = &out, &errBuf
		if err := app.Execute(t.Context(), args); err != nil {
			t.Fatalf("memoh %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}
	return svc, run
}

func TestCustomerMCPCommands(t *testing.T) {
	t.Parallel()
	svc, run := newCustomerMCP(t)
	if out := run("mcp", "list"); !strings.Contains(out, "github") || !strings.Contains(out, "healthy") {
		t.Fatalf("mcp list output: %q", out)
	}
	if out := run("mcp", "add", "github", "--url", "https://mcp.github.example/mcp", "--bearer", "tok", "--scope", "tenant"); !strings.Contains(out, "github") {
		t.Fatalf("mcp add output: %q", out)
	}
	if svc.lastCreate == nil || svc.lastCreate.GetOwnerScope() != agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT {
		t.Fatalf("unexpected create req: %+v", svc.lastCreate)
	}
	_ = run("mcp", "disable", "github")
	if svc.lastEnabled == nil || svc.lastEnabled.GetEnabled() {
		t.Fatalf("expected disable request, got %+v", svc.lastEnabled)
	}
	_ = run("mcp", "transfer-scope", "github", "--target-scope", "tenant")
	if svc.lastTransfer == nil || svc.lastTransfer.GetTargetScope() != agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT {
		t.Fatalf("unexpected transfer req: %+v", svc.lastTransfer)
	}
}

func TestCustomerMCPDynamicToolCommands(t *testing.T) {
	t.Parallel()
	svc, run := newCustomerMCP(t)
	if out := run("tool", "list"); !strings.Contains(out, "mcp") || !strings.Contains(out, "github") {
		t.Fatalf("tool list should include built-in mcp and dynamic github server: %q", out)
	}
	if out := run("tool", "list"); strings.Contains(out, "provider") || strings.Contains(out, "config") {
		t.Fatalf("tool list should only list backend-discovered groups and MCP servers, got: %q", out)
	}
	if out := run("tool", "--help"); !strings.Contains(out, "--args") || strings.Contains(out, "List repositories") {
		t.Fatalf("expected static tool usage: %q", out)
	}
	if out := run("tool", "github", "--help"); !strings.Contains(out, "List repositories") || !strings.Contains(out, "list_issues") {
		t.Fatalf("expected all discovered tools: %q", out)
	}
	if out := run("tool", "github", "list", "--help"); !strings.Contains(out, "list [--args JSON") || !strings.Contains(out, "Input schema:") {
		t.Fatalf("expected list tool schema: %q", out)
	}
	if out := run("tool", "inspect", "github", "list_issues"); !strings.Contains(out, "Input schema:") || !strings.Contains(out, `{"type":"object"}`) {
		t.Fatalf("tool inspect schema output: %q", out)
	}
	if svc.lastCall != nil {
		t.Fatal("help must not invoke a tool")
	}
	if out := run("tool", "github", "list", "--args", `{"limit":2}`, "--json"); !strings.HasPrefix(out, "{") {
		t.Fatalf("expected JSON output from list: %q", out)
	}
	if svc.lastCall.GetToolName() != "list" || svc.lastCall.GetArgumentsJson() != `{"limit":2}` {
		t.Fatalf("unexpected list request: %+v", svc.lastCall)
	}
	if out := run("tool", "github", "list_issues", "--args", `{"repo":"example"}`); !strings.Contains(out, "issue #42") {
		t.Fatalf("dynamic tool call output: %q", out)
	}
	if svc.lastCall == nil || svc.lastCall.GetToolName() != "list_issues" || svc.lastCall.GetArgumentsJson() != `{"repo":"example"}` {
		t.Fatalf("unexpected CallMcpTool request: %+v", svc.lastCall)
	}
}
