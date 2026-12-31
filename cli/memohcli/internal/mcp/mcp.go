// Package mcp implements the customer-facing `memoh mcp` management commands
// and dynamic `memoh tool <server> ...` MCP discovery and invocation helpers.
package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	helpCommand = "help"
	listCommand = "list"
	toolCommand = "tool"
	scopeValues = "user|tenant"
	unspecified = "unspecified"
)

var (
	scopeFlag = clikit.FlagSpec{Name: "scope", Description: "Ownership scope (user or tenant)", ValueName: scopeValues}
	serverArg = clikit.ArgSpec{Name: "server", Description: "MCP server name or ID", Required: true}
)

var validMountableMCPServerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var reservedMCPToolNames = map[string]bool{
	"acp": true, "agent": true, "ask": true, "auth": true, "call": true,
	"completion": true, "config": true, "daemon": true, "environment": true, "event": true,
	helpCommand: true, "inbox": true, "inspect": true, "launcher": true, listCommand: true,
	"login": true, "logout": true, "mcp": true, "profile": true, "provider": true,
	"schedule": true, "schema": true, "script": true, "session": true, "setup": true,
	"site": true, "team": true, "team-key": true, "terminal": true, "token": true,
	toolCommand: true, "unpair": true, "version": true, "workspace": true,
}

func isMountableMCPServerName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || !validMountableMCPServerRE.MatchString(trimmed) {
		return false
	}
	return !reservedMCPToolNames[strings.ToLower(trimmed)]
}

func newClient(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) (agentsessionv1connect.McpServiceClient, error) {
	rpc, err := rt.ConnectorRPC(ctx, inv)
	if err != nil {
		return nil, err
	}
	return agentsessionv1connect.NewMcpServiceClient(rpc.Conn()), nil
}

// NewCommand builds the Kodex-aligned `memoh mcp` command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := &clikit.Command{
		Name:  "mcp",
		Short: "Manage personal and team MCP servers",
	}
	cmd.Add(
		newListCommand(rt),
		&clikit.Command{
			Name:        "status",
			Short:       "Show status and discovered tools for an MCP server",
			Args:        []clikit.ArgSpec{serverArg},
			Flags:       []clikit.FlagSpec{scopeFlag},
			Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
			Run: func(ctx context.Context, inv *clikit.Invocation) error {
				return runToolInspect(ctx, rt, inv, inv.Args[0], "")
			},
		},
		newAddCommand(rt),
		newRemoveCommand(rt),
		newEnabledCommand(rt, "enable", "Enable an MCP server", true),
		newEnabledCommand(rt, "disable", "Disable an MCP server", false),
		newReconnectCommand(rt),
		newTransferCommand(rt),
	)
	return cmd
}

func newListCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        listCommand,
		Short:       "List visible MCP servers",
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Flags: []clikit.FlagSpec{
			scopeFlag,
			{Name: "enabled", Type: clikit.FlagExplicitBool, Description: "Filter by enabled state", ValueName: "true|false"},
		},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			scope, err := parseOptionalScope(inv.String("scope"))
			if err != nil {
				return err
			}
			req := &agentsessionv1.ListMcpServersRequest{OwnerScope: scope}
			if inv.FlagSet("enabled") {
				v := inv.Bool("enabled")
				req.Enabled = &v
			}
			client, err := newClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			resp, err := client.ListMcpServers(ctx, req)
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: resp,
				View: renderServerList(resp.GetItems()),
			})
		},
	}
}

func newAddCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "add",
		Short:       "Register a Streamable HTTP or Workspace Stdio MCP server",
		Args:        []clikit.ArgSpec{{Name: "server", Description: "Server name", Required: true}},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Flags: []clikit.FlagSpec{
			{Name: "url", Description: "Streamable HTTP MCP endpoint URL", ValueName: "URL"},
			{Name: "bearer", Description: "Static bearer token for Streamable HTTP", ValueName: "TOKEN"},
			{Name: "header", Type: clikit.FlagStringList, Description: "Custom HTTP header (KEY=VALUE, repeatable)", ValueName: "KEY=VALUE"},
			{Name: "env", Description: "Workspace ID for stdio MCP server", ValueName: "WORKSPACE_ID"},
			{Name: "command", Description: "Executable command for stdio MCP server", ValueName: "CMD"},
			{Name: "arg", Type: clikit.FlagStringList, Description: "Argument for stdio command (repeatable)", ValueName: "ARG"},
			{Name: "cwd", Description: "Working directory on the target workspace", ValueName: "DIR"},
			{Name: "env-var", Type: clikit.FlagStringList, Description: "Environment variable for stdio subprocess (KEY=VALUE, repeatable)", ValueName: "KEY=VALUE"},
			{Name: "description", Description: "Concise server description", ValueName: "TEXT"},
			{Name: "disabled", Type: clikit.FlagBool, Description: "Register the server disabled"},
			scopeFlag,
		},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			scope, err := parseOptionalScope(inv.String("scope"))
			if err != nil {
				return err
			}
			enabled := !inv.Bool("disabled")
			req := &agentsessionv1.CreateMcpServerRequest{
				Name:        strings.TrimSpace(inv.Args[0]),
				Description: strings.TrimSpace(inv.String("description")),
				OwnerScope:  scope,
				Enabled:     &enabled,
			}
			if transportErr := setTransport(req, inv); transportErr != nil {
				return transportErr
			}
			client, err := newClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			resp, err := client.CreateMcpServer(ctx, req)
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: resp,
				View: renderServerDetail(resp.GetServer(), resp.GetTools()),
			})
		},
	}
}

func setTransport(req *agentsessionv1.CreateMcpServerRequest, inv *clikit.Invocation) error {
	rawURL := strings.TrimSpace(inv.String("url"))
	wsID := strings.TrimSpace(inv.String("env"))
	command := strings.TrimSpace(inv.String("command"))
	hasHTTP := rawURL != ""
	hasStdio := wsID != "" || command != ""
	if hasHTTP == hasStdio {
		return clikit.Usagef("specify either --url for Streamable HTTP or --env and --command for Workspace Stdio")
	}
	if hasHTTP {
		headers, pairErr := parseKVPairs(inv.Strings("header"), "--header")
		if pairErr != nil {
			return pairErr
		}
		httpIn := &agentsessionv1.McpStreamableHttpInput{
			Url:     rawURL,
			Headers: headers,
		}
		if inv.FlagSet("bearer") {
			b := inv.String("bearer")
			httpIn.BearerToken = &b
		}
		req.TransportConfig = &agentsessionv1.CreateMcpServerRequest_StreamableHttp{StreamableHttp: httpIn}
		return nil
	}
	if wsID == "" || command == "" {
		return clikit.Usagef("--env and --command are both required for a stdio MCP server")
	}
	envVars, pairErr := parseKVPairs(inv.Strings("env-var"), "--env-var")
	if pairErr != nil {
		return pairErr
	}
	req.TransportConfig = &agentsessionv1.CreateMcpServerRequest_Stdio{
		Stdio: &agentsessionv1.McpStdioInput{
			WorkspaceId:      wsID,
			Command:          command,
			Args:             inv.Strings("arg"),
			WorkingDirectory: strings.TrimSpace(inv.String("cwd")),
			Env:              envVars,
		},
	}
	return nil
}

func newRemoveCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "remove",
		Aliases:     []string{"delete", "rm"},
		Short:       "Remove a configured MCP server",
		Args:        []clikit.ArgSpec{serverArg},
		Flags:       []clikit.FlagSpec{scopeFlag},
		Annotations: clikit.Annotations{Destructive: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			target, err := buildTarget(inv.Args[0], inv.String("scope"))
			if err != nil {
				return err
			}
			client, err := newClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			resp, err := client.DeleteMcpServer(ctx, &agentsessionv1.DeleteMcpServerRequest{Target: target})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: resp,
				View: clikit.Message(fmt.Sprintf("Removed MCP server %s (%s)", resp.GetName(), resp.GetServerId())),
			})
		},
	}
}

func newEnabledCommand(rt *runtime.Runtime, name, short string, enabled bool) *clikit.Command {
	return &clikit.Command{
		Name:        name,
		Short:       short,
		Args:        []clikit.ArgSpec{serverArg},
		Flags:       []clikit.FlagSpec{scopeFlag},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runSetEnabled(ctx, rt, inv, enabled)
		},
	}
}

func newReconnectCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "reconnect",
		Short:       "Reconnect to an MCP server and refresh its cached tool catalog",
		Args:        []clikit.ArgSpec{serverArg},
		Flags:       []clikit.FlagSpec{scopeFlag},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			target, err := buildTarget(inv.Args[0], inv.String("scope"))
			if err != nil {
				return err
			}
			client, err := newClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			resp, err := client.ReconnectMcpServer(ctx, &agentsessionv1.ReconnectMcpServerRequest{Target: target})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: resp,
				View: renderServerDetail(resp.GetServer(), resp.GetTools()),
			})
		},
	}
}

func newTransferCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "transfer-scope",
		Short:       "Transfer an MCP server between personal (user) and shared team (tenant) scope",
		Args:        []clikit.ArgSpec{serverArg},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Flags: []clikit.FlagSpec{
			scopeFlag,
			{Name: "target-scope", Description: "Destination scope (user or tenant)", ValueName: scopeValues, Required: true},
		},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			target, err := buildTarget(inv.Args[0], inv.String("scope"))
			if err != nil {
				return err
			}
			targetScope, err := parseRequiredScope(inv.String("target-scope"))
			if err != nil {
				return err
			}
			client, err := newClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			resp, err := client.TransferMcpServerScope(ctx, &agentsessionv1.TransferMcpServerScopeRequest{
				Target:      target,
				TargetScope: targetScope,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: resp,
				View: renderServerDetail(resp.GetServer(), nil),
			})
		},
	}
}

// NewToolCommand builds the customer-facing `memoh tool` command group supporting:
//   - `memoh tool list` (top-level groups plus dynamic mountable MCP servers when authenticated)
//   - `memoh tool help [command]`
//   - `memoh tool inspect <server> [tool]`
//   - `memoh tool call <server> <tool> [--args JSON | --file PATH]`
//   - `memoh tool <server> [<tool>] --help` for the catalog or a tool schema
//   - `memoh tool <server> <tool> [--args JSON | --file PATH]`, including tools named list
func NewToolCommand(app *clikit.App, rt *runtime.Runtime) *clikit.Command {
	argsFlag := clikit.FlagSpec{Name: "args", Description: "Tool arguments as a JSON object", ValueName: "JSON"}
	fileFlag := clikit.FlagSpec{Name: "file", Description: "Read tool arguments JSON object from a file", ValueName: "PATH"}

	inspect := func(ctx context.Context, inv *clikit.Invocation) error {
		toolName := ""
		if len(inv.Args) > 1 {
			toolName = strings.TrimSpace(inv.Args[1])
		}
		return runToolInspect(ctx, rt, inv, inv.Args[0], toolName)
	}
	cmd := &clikit.Command{
		Name:  toolCommand,
		Short: "List CLI command groups and inspect or call dynamic MCP tools",
		Usage: "[list | help <cmd> | <server> [--help | <tool> [--help | --args JSON | --file PATH]]]",
		Args: []clikit.ArgSpec{
			{Name: serverArg.Name, Description: serverArg.Description},
			{Name: toolCommand, Description: "MCP tool name (use --help to inspect tools)"},
		},
		Flags:    []clikit.FlagSpec{scopeFlag, argsFlag, fileFlag},
		HelpArgs: inspect,
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			if len(inv.Args) == 0 {
				return inv.ExecuteHelp(ctx, []string{toolCommand})
			}
			server := strings.TrimSpace(inv.Args[0])
			if len(inv.Args) == 1 || inv.Args[1] == helpCommand {
				return runToolInspect(ctx, rt, inv, server, "")
			}
			return runToolCall(ctx, rt, inv, server, strings.TrimSpace(inv.Args[1]))
		},
	}
	cmd.Add(
		newToolListCommand(app, rt),
		&clikit.Command{
			Name:        helpCommand,
			Short:       "Show usage for a command group",
			Args:        []clikit.ArgSpec{{Name: "command", Description: "Command path", Variadic: true}},
			Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true},
			Run: func(ctx context.Context, inv *clikit.Invocation) error {
				if len(inv.Args) >= 1 && app.Root.Find(inv.Args[0]) == nil && isMountableMCPServerName(inv.Args[0]) {
					return inspect(ctx, inv)
				}
				return inv.ExecuteHelp(ctx, inv.Args)
			},
		},
		&clikit.Command{
			Name:  "inspect",
			Short: "Inspect discovered tools or a tool schema on an MCP server",
			Args: []clikit.ArgSpec{
				serverArg,
				{Name: toolCommand, Description: "Optional MCP tool name"},
			},
			Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
			Run:         inspect,
		},
		newToolCallCommand(rt),
	)
	return cmd
}

func newToolCallCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "call",
		Short: "Invoke an MCP tool on demand",
		Args: []clikit.ArgSpec{
			serverArg,
			{Name: toolCommand, Description: "MCP tool name", Required: true},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runToolCall(ctx, rt, inv, strings.TrimSpace(inv.Args[0]), strings.TrimSpace(inv.Args[1]))
		},
	}
}

func newToolListCommand(app *clikit.App, rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        listCommand,
		Short:       "List available top-level command groups and enabled MCP servers",
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			if app.Discover != nil {
				return runDiscoveredToolList(ctx, app, inv)
			}
			return runDirectToolList(ctx, app, rt, inv)
		},
	}
}

func runDiscoveredToolList(ctx context.Context, app *clikit.App, inv *clikit.Invocation) error {
	res, err := app.DiscoverCatalog(ctx, inv, nil)
	if err != nil || res.State != clikit.DiscoveryStateOK {
		return clikit.DiscoveryError(res, err)
	}
	names := make([]string, 0, len(res.Entries))
	seen := make(map[string]struct{}, len(res.Entries))
	addName := func(raw string) {
		name := strings.TrimSpace(raw)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, entry := range res.Entries {
		switch entry.Kind {
		case "mcp_server":
			if len(entry.Path) >= 2 && entry.Path[0] == toolCommand {
				addName(entry.Path[1])
			} else if len(entry.Path) > 0 {
				addName(entry.Path[len(entry.Path)-1])
			}
		case "leaf":
			if len(entry.Path) > 0 {
				addName(entry.Path[0])
			} else {
				addName(entry.Group)
			}
		}
	}
	slices.Sort(names)
	return inv.Print(clikit.Result{
		Data: names,
		View: clikit.Message(strings.Join(names, "\n")),
	})
}

func runDirectToolList(ctx context.Context, app *clikit.App, rt *runtime.Runtime, inv *clikit.Invocation) error {
	client, err := newClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	enabled := true
	resp, err := client.ListMcpServers(ctx, &agentsessionv1.ListMcpServersRequest{Enabled: &enabled})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(app.Root.Subcommands)+len(resp.GetItems()))
	for _, sub := range app.Root.Subcommands {
		if !sub.Hidden {
			names = append(names, sub.Name)
		}
	}
	for _, srv := range resp.GetItems() {
		if isMountableMCPServerName(srv.GetName()) && !slices.Contains(names, srv.GetName()) {
			names = append(names, srv.GetName())
		}
	}
	slices.Sort(names)
	return inv.Print(clikit.Result{
		Data: names,
		View: clikit.Message(strings.Join(names, "\n")),
	})
}

func runSetEnabled(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, enabled bool) error {
	target, err := buildTarget(inv.Args[0], inv.String("scope"))
	if err != nil {
		return err
	}
	client, err := newClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	resp, err := client.SetMcpServerEnabled(ctx, &agentsessionv1.SetMcpServerEnabledRequest{
		Target:  target,
		Enabled: enabled,
	})
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{
		Data: resp,
		View: renderServerDetail(resp.GetServer(), nil),
	})
}

func runToolInspect(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, server, toolName string) error {
	scopeVal := inv.String("scope")
	target, err := buildTarget(server, scopeVal)
	if err != nil {
		return err
	}
	client, err := newClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	resp, err := client.GetMcpServer(ctx, &agentsessionv1.GetMcpServerRequest{Target: target})
	if err != nil {
		return err
	}
	if toolName != "" {
		for _, t := range resp.GetTools() {
			if t.GetName() == toolName {
				return inv.Print(clikit.Result{
					Data: t,
					View: renderSingleTool(resp.GetServer().GetName(), t),
				})
			}
		}
		return clikit.Usagef("tool %q not found on MCP server %q", toolName, resp.GetServer().GetName())
	}
	return inv.Print(clikit.Result{
		Data: resp,
		View: renderServerDetail(resp.GetServer(), resp.GetTools()),
	})
}

func runToolCall(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, server, toolName string) error {
	if inv.FlagSet("args") && inv.FlagSet("file") {
		return clikit.Usagef("--args and --file are mutually exclusive")
	}
	argsJSON := "{}"
	if inv.FlagSet("file") {
		raw, err := readArgsFile(inv)
		if err != nil {
			return err
		}
		argsJSON = string(raw)
	} else if inv.FlagSet("args") {
		argsJSON = inv.String("args")
	}
	trimmed := bytes.TrimSpace([]byte(argsJSON))
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if !jsontext.Value(trimmed).IsValid() || jsontext.Value(trimmed).Kind() != '{' {
		return clikit.Usagef("tool arguments must be a valid JSON object")
	}
	target, err := buildTarget(server, inv.String("scope"))
	if err != nil {
		return err
	}
	client, err := newClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	resp, err := client.CallMcpTool(ctx, &agentsessionv1.CallMcpToolRequest{
		Target:        target,
		ToolName:      toolName,
		ArgumentsJson: string(trimmed),
	})
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{
		Data: resp,
		View: renderToolCallResult(resp),
	})
}

func readArgsFile(inv *clikit.Invocation) ([]byte, error) {
	if inv.String("file") == "-" {
		if inv.Stdin == nil {
			return nil, clikit.Usagef("stdin is unavailable")
		}
		return io.ReadAll(io.LimitReader(inv.Stdin, 256<<10))
	}
	return os.ReadFile(inv.String("file"))
}

func buildTarget(server, scopeRaw string) (*agentsessionv1.McpServerSelector, error) {
	scope, err := parseOptionalScope(scopeRaw)
	if err != nil {
		return nil, err
	}
	s := strings.TrimSpace(server)
	if s == "" {
		return nil, clikit.Usagef("server name or ID is required")
	}
	if strings.HasPrefix(s, "mcps_") {
		return &agentsessionv1.McpServerSelector{ServerId: s, OwnerScope: scope}, nil
	}
	return &agentsessionv1.McpServerSelector{Name: s, OwnerScope: scope}, nil
}

func parseOptionalScope(raw string) (agentsessionv1.McpOwnerScope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED, nil
	case "user":
		return agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_USER, nil
	case "tenant":
		return agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT, nil
	default:
		return agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED, clikit.Usagef("--scope must be user or tenant")
	}
}

func parseRequiredScope(raw string) (agentsessionv1.McpOwnerScope, error) {
	scope, err := parseOptionalScope(raw)
	if err != nil {
		return agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED, err
	}
	if scope == agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED {
		return agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_UNSPECIFIED, clikit.Usagef("--target-scope must be user or tenant")
	}
	return scope, nil
}

func parseKVPairs(pairs []string, flagName string) (map[string]string, error) {
	out := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, clikit.Usagef("%s expects KEY=VALUE", flagName)
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}

func renderServerList(items []*agentsessionv1.McpServer) clikit.Message {
	if len(items) == 0 {
		return clikit.Message("No MCP servers configured.")
	}
	var b strings.Builder
	for _, srv := range items {
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\ttools=%d\n",
			srv.GetName(),
			scopeLabel(srv.GetOwnerScope()),
			transportLabel(srv.GetTransport()),
			statusLabel(srv.GetStatus()),
			srv.GetToolCount(),
		)
	}
	return clikit.Message(strings.TrimRight(b.String(), "\n"))
}

func renderServerDetail(srv *agentsessionv1.McpServer, tools []*agentsessionv1.McpTool) clikit.Message {
	if srv == nil {
		return clikit.Message("")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Name:      %s (%s)\n", srv.GetName(), srv.GetId())
	fmt.Fprintf(&b, "Scope:     %s\n", scopeLabel(srv.GetOwnerScope()))
	fmt.Fprintf(&b, "Transport: %s\n", transportLabel(srv.GetTransport()))
	fmt.Fprintf(&b, "Status:    %s (enabled=%t)\n", statusLabel(srv.GetStatus()), srv.GetEnabled())
	if httpCfg := srv.GetStreamableHttp(); httpCfg != nil {
		fmt.Fprintf(&b, "URL:       %s\n", httpCfg.GetUrl())
	} else if stdioCfg := srv.GetStdio(); stdioCfg != nil {
		fmt.Fprintf(&b, "Workspace: %s\n", stdioCfg.GetWorkspaceId())
		fmt.Fprintf(&b, "Command:   %s\n", stdioCfg.GetCommand())
	}
	if srv.GetLastError() != "" {
		fmt.Fprintf(&b, "Error:     %s\n", srv.GetLastError())
	}
	if len(tools) > 0 {
		b.WriteString("\nTools:\n")
		for _, t := range tools {
			if t.GetDescription() != "" {
				fmt.Fprintf(&b, "  %s - %s\n", t.GetName(), t.GetDescription())
			} else {
				fmt.Fprintf(&b, "  %s\n", t.GetName())
			}
		}
	}
	return clikit.Message(strings.TrimRight(b.String(), "\n"))
}

func renderSingleTool(serverName string, tool *agentsessionv1.McpTool) clikit.Message {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: memoh tool %s %s [--args JSON | --file PATH]\n", serverName, tool.GetName())
	if tool.GetDescription() != "" {
		fmt.Fprintf(&b, "\n%s\n", tool.GetDescription())
	}
	if tool.GetInputSchemaJson() != "" {
		fmt.Fprintf(&b, "\nInput schema:\n%s\n", tool.GetInputSchemaJson())
	}
	if tool.GetOutputSchemaJson() != "" {
		fmt.Fprintf(&b, "\nOutput schema:\n%s\n", tool.GetOutputSchemaJson())
	}
	return clikit.Message(strings.TrimRight(b.String(), "\n"))
}

func renderToolCallResult(resp *agentsessionv1.CallMcpToolResponse) clikit.Message {
	var b strings.Builder
	if resp.GetIsError() {
		b.WriteString("[MCP tool error]\n")
	}
	b.WriteString(resp.GetContentJson())
	if resp.GetStructuredContentJson() != "" {
		b.WriteString("\n")
		b.WriteString(resp.GetStructuredContentJson())
	}
	return clikit.Message(b.String())
}

func scopeLabel(s agentsessionv1.McpOwnerScope) string {
	switch s {
	case agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_USER:
		return "user"
	case agentsessionv1.McpOwnerScope_MCP_OWNER_SCOPE_TENANT:
		return "tenant"
	default:
		return unspecified
	}
}

func transportLabel(t agentsessionv1.McpTransport) string {
	switch t {
	case agentsessionv1.McpTransport_MCP_TRANSPORT_STREAMABLE_HTTP:
		return "streamable_http"
	case agentsessionv1.McpTransport_MCP_TRANSPORT_STDIO:
		return "stdio"
	default:
		return unspecified
	}
}

func statusLabel(s agentsessionv1.McpServerStatus) string {
	switch s {
	case agentsessionv1.McpServerStatus_MCP_SERVER_STATUS_IDLE:
		return "idle"
	case agentsessionv1.McpServerStatus_MCP_SERVER_STATUS_HEALTHY:
		return "healthy"
	case agentsessionv1.McpServerStatus_MCP_SERVER_STATUS_FAILED:
		return "failed"
	case agentsessionv1.McpServerStatus_MCP_SERVER_STATUS_DISABLED:
		return "disabled"
	default:
		return unspecified
	}
}
