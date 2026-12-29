package agentcli

import (
	"slices"
	"testing"
)

func TestTranslateDynamicToolArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   []string
		want []string
		ok   bool
	}{
		{"server help flag", []string{"github", "--help"}, []string{"mcp", "tool", "help", "--server", "github"}, true},
		{"scoped server help", []string{"github", "--help", "--scope", "tenant"}, []string{"mcp", "tool", "help", "--server", "github", "--scope", "tenant"}, true},
		{"list tool", []string{"github", "list", "--scope", "tenant"}, []string{"mcp", "tool", "call", "--server", "github", "--tool", "list", "--scope", "tenant"}, true},
		{"list tool help", []string{"github", "list", "--help"}, []string{"mcp", "tool", "help", "--server", "github", "--tool", "list"}, true},
		{"tool help", []string{"github", "list_issues", "--help"}, []string{"mcp", "tool", "help", "--server", "github", "--tool", "list_issues"}, true},
		{"tool call json", []string{"github", "list_issues", "--json", `{"repo":"x"}`}, []string{"mcp", "tool", "call", "--server", "github", "--tool", "list_issues", "--json", `{"repo":"x"}`}, true},
		{"tool call bare", []string{"github", "ping"}, []string{"mcp", "tool", "call", "--server", "github", "--tool", "ping"}, true},
		{"single unknown rejected", []string{"unknown"}, nil, false},
		{"reserved name rejected", []string{"ask", "list"}, nil, false},
		{"reserved mcp rejected", []string{"mcp", "list"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := TranslateDynamicToolArgs(tc.in)
			if ok != tc.ok || !slices.Equal(got, tc.want) {
				t.Fatalf("TranslateDynamicToolArgs(%v) = (%v, %t), want (%v, %t)", tc.in, got, ok, tc.want, tc.ok)
			}
			if ok {
				if _, err := Parse(t.Context(), got); err != nil {
					t.Fatalf("Parse(%v) failed: %v", got, err)
				}
			}
		})
	}
}

func TestManagedMCPListToolJSON(t *testing.T) {
	t.Parallel()
	const payload = `{"limit":2}`
	args, ok := TranslateDynamicToolArgs([]string{"github", "list", "--json", payload})
	if !ok {
		t.Fatal("list should be callable")
	}
	req, err := Parse(t.Context(), args)
	if err != nil || req.Path != MCPToolCall || req.MCPTool != "list" || req.Message != payload || !req.HasSideEffects() {
		t.Fatalf("unexpected managed list call: %+v, err=%v", req, err)
	}
}

func TestParseMCPCommands(t *testing.T) {
	t.Parallel()
	valid := [][]string{
		{"mcp", "list"},
		{"mcp", "list", "--scope", "tenant", "--enabled", "true"},
		{"mcp", "status", "github"},
		{"mcp", "add", "github", "--url", "https://mcp.example/mcp", "--bearer", "tok", "--header", "X-Env=prod", "--scope", "tenant"},
		{"mcp", "add", "localfs", "--env", "wks_01h455vb4pex5vsknk084sn02q", "--command", "npx", "--arg", "-y", "--arg", "server-fs", "--cwd", "/repo", "--env-var", "DEBUG=1", "--disabled"},
		{"mcp", "remove", "github", "--scope", "user"},
		{"mcp", "enable", "github"},
		{"mcp", "disable", "github"},
		{"mcp", "reconnect", "github"},
		{"mcp", "transfer-scope", "github", "--target-scope", "tenant"},
	}
	for _, args := range valid {
		if _, err := Parse(t.Context(), args); err != nil {
			t.Fatalf("expected valid MCP args %v, got err: %v", args, err)
		}
	}
	invalid := [][]string{
		{"mcp", "add", "github"},
		{"mcp", "add", "github", "--url", "https://mcp.example/mcp", "--env", "wks_01h455vb4pex5vsknk084sn02q", "--command", "npx"},
		{"mcp", "add", "github", "--env", "not-a-workspace", "--command", "npx"},
		{"mcp", "transfer-scope", "github"},
		{"mcp", "transfer-scope", "github", "--target-scope", "invalid"},
		{"mcp", "tool", "call", "--server", "github", "--tool", "x", "--json", "{}", "--file", "a.json"},
	}
	for _, args := range invalid {
		if _, err := Parse(t.Context(), args); err == nil {
			t.Fatalf("expected invalid MCP args %v to fail", args)
		}
	}
}
