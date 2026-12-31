package transport_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolcli"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type commandTool struct {
	*managedTool
	client       workspacev1connect.ToolServiceClient
	read, write  bool
	commands     int
	received     authctx.AuthContext
	requested    op.ManagedRequest
	afterCommand func() error
}

type mcpCommandTool struct {
	*commandTool
	mcpNames []string
	mcpErr   error
	mcpCalls int
	afterMCP func()
}

func (m *mcpCommandTool) ListManagedMCPNames(_ context.Context, caller op.ManagedAskCaller) ([]string, error) {
	m.mcpCalls++
	if caller != m.bound {
		return nil, shared.Forbidden()
	}
	if m.afterMCP != nil {
		m.afterMCP()
	}
	if m.mcpErr != nil {
		return nil, m.mcpErr
	}
	return slices.Clone(m.mcpNames), nil
}

func newCommandTool() *commandTool {
	m := &commandTool{managedTool: newManagedTool()}
	m.handler.SetToolAuthorizer(m)
	m.handler.SetManagedAsks(m)
	server := connect.NewServer()
	workspacev1connect.RegisterToolServiceHandler(server, m.handler)
	m.client = workspacev1connect.NewToolServiceClient(connect.NewClient(connectinprocess.New(server)))
	return m
}

func (m *commandTool) AgentProviderPermissions(_ context.Context, tenant, actor uuid.UUID) (bool, bool, error) {
	if tenant != m.bound.TenantID || actor != m.bound.ActorID {
		return false, false, shared.Forbidden()
	}
	return m.read, m.write, m.check("providers")
}

func (m *commandTool) ManagedCommand(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedRequest) ([]byte, error) {
	m.commands++
	m.received, _ = authctx.FromContext(ctx)
	m.requested = req
	if caller != m.bound {
		return nil, shared.Forbidden()
	}
	if m.afterCommand != nil {
		if err := m.afterCommand(); err != nil {
			return nil, err
		}
	}
	if req.Path == "provider test" {
		return []byte(`{"provider_id":"` + req.Provider + `","ok":true}`), nil
	}
	return []byte(`{"count":1}`), nil
}

func (m *commandTool) call(ctx context.Context, versions []string, args ...string) (*pb.RunResponse, error) {
	ctx, info := connect.NewClientContext(authctx.WithContext(ctx, m.auth))
	info.RequestHeader().Set(toolipc.AskCapabilityHeader, "1")
	for _, value := range versions {
		info.RequestHeader().Add(toolipc.AgentCapabilityHeader, value)
	}
	return m.client.Run(ctx, m.request(args...))
}

func TestCommandRegistrationAndClientSupportAreNotAuthority(t *testing.T) {
	t.Parallel()
	m := newCommandTool()
	m.read, m.write = true, true
	old := toolcli.Result{Stdout: []byte("ask\nhelp\nlist\n")}
	for _, versions := range [][]string{nil, {"0"}, {"1", "1"}, {"1, 1"}} {
		resp, err := m.call(t.Context(), versions, "list")
		requireToolResult(t, resp, err, old)
		resp, err = m.call(t.Context(), versions, "session", "list")
		requireToolResult(t, resp, err, toolcli.Denied())
	}
	m.handler.SetManagedAsks(m.managedTool)
	if m.handler.ManagedCommandsEnabled() {
		t.Fatal("ask-only registration advertised agent commands")
	}
	resp, err := m.call(t.Context(), []string{"1"}, "list")
	requireToolResult(t, resp, err, old)
	m.handler.SetManagedAsks(m)
	if !m.handler.ManagedCommandsEnabled() {
		t.Fatal("missing registered command port")
	}
	for _, stage := range []string{"chat", "session"} {
		m.probe = func(check string) error {
			if check == stage {
				return shared.Forbidden()
			}
			return nil
		}
		resp, err = m.call(t.Context(), []string{"1"}, "list")
		requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte("help\nlist\n")})
		resp, err = m.call(t.Context(), []string{"1"}, "provider", "list")
		requireToolResult(t, resp, err, toolcli.Denied())
	}
	m.probe = nil
	m.caller.Origin, m.caller.AgentSessionID = "session", ""
	resp, err = m.call(t.Context(), []string{"1"}, "agent", "status")
	requireToolResult(t, resp, err, toolcli.Denied())
	if m.commands != 0 || m.runs != 0 {
		t.Fatal("a client header granted command access")
	}
}

func TestManagedCommandsKeepExecutionIdentityAndOneGrant(t *testing.T) {
	t.Parallel()
	m := newCommandTool()
	provider := llm.NewProviderID().String()
	for _, tc := range []struct {
		args []string
		perm authctx.Permission
	}{
		{[]string{"agent", "status"}, public.PermTool},
		{[]string{"schedule", "list"}, public.PermTool},
		{[]string{"session", "archive", "self"}, public.PermTool},
		{[]string{"provider", "list"}, sessionpub.PermProvidersRead},
		{[]string{"provider", "test", "--provider", provider}, sessionpub.PermProvidersWrite},
	} {
		m.read, m.write = tc.perm == sessionpub.PermProvidersRead, tc.perm == sessionpub.PermProvidersWrite
		before := m.commands
		resp, err := m.call(t.Context(), []string{"1"}, tc.args...)
		want := m.auth
		want.Permissions = []authctx.Permission{tc.perm}
		if err != nil || resp == nil || resp.GetExitCode() != 0 || m.commands != before+1 ||
			m.requested.Path != strings.Join(tc.args[:2], " ") || !reflect.DeepEqual(m.received, want) ||
			!slices.Equal(m.auth.Permissions, []authctx.Permission{public.PermTool}) {
			t.Fatal("command changed the execution identity or reused a grant")
		}
		if m.read || m.write {
			m.read, m.write = m.write, m.read
			resp, err = m.call(t.Context(), []string{"1"}, tc.args...)
			requireToolResult(t, resp, err, toolcli.Denied())
			if m.commands != before+1 {
				t.Fatal("provider read and write grants were interchangeable")
			}
		}
	}
}

func TestCommandDirectoryTracksProviderGrants(t *testing.T) {
	t.Parallel()
	m := newCommandTool()
	ctx, info := connect.NewClientContext(authctx.WithContext(t.Context(), m.auth))
	info.RequestHeader().Set(toolipc.AgentCapabilityHeader, "1")
	resp, err := m.client.Run(ctx, m.request("list"))
	requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte("agent\nevent\nhelp\nlist\nmcp\nschedule\nsession\n")})
	for _, tc := range []struct{ read, write bool }{{true, false}, {false, true}, {false, false}} {
		m.read, m.write = tc.read, tc.write
		resp, err := m.call(t.Context(), []string{"1"}, "help")
		text := string(resp.GetStdout())
		if err != nil || resp.GetExitCode() != 0 || !strings.Contains(text, "memoh agent status") ||
			!strings.Contains(text, "memoh event await") ||
			!strings.Contains(text, "memoh schedule list") || !strings.Contains(text, "memoh ask create") ||
			strings.Contains(text, "memoh provider list") != tc.read || strings.Contains(text, "memoh provider test") != tc.write {
			t.Fatal("help did not reflect the current grants")
		}
	}
	if m.commands != 0 || m.runs != 0 {
		t.Fatal("discovery ran a command")
	}
}

func TestManagedCommandRechecksBeforeDeliveryWithoutReplay(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"session", "providers", "unknown"} {
		m := newCommandTool()
		m.read = true
		m.afterCommand = func() error {
			if stage == "unknown" {
				return apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "private detail")
			}
			m.probe = func(check string) error {
				if check == stage {
					return shared.Forbidden()
				}
				return nil
			}
			return nil
		}
		args := []string{"provider", "list"}
		if stage == "unknown" {
			args = []string{"agent", "submit", "--message-id", uuid.NewV7().String(), "--message", "private input"}
		}
		resp, err := m.call(t.Context(), []string{"1"}, args...)
		if stage == "unknown" {
			if err != nil || resp.GetExitCode() != 69 || len(resp.GetStdout()) != 0 || strings.Contains(string(resp.GetStderr()), "private") {
				t.Fatal("unknown result was exposed or confirmed")
			}
		} else {
			requireToolResult(t, resp, err, toolcli.Denied())
		}
		if m.commands != 1 || m.calls != 4 {
			t.Fatal("command replayed or execution not rechecked")
		}
	}
}

func TestManagedDiscoveryQueriesMCPForHelpAndPropagatesMCPErrors(t *testing.T) {
	t.Parallel()
	m := &mcpCommandTool{
		commandTool: newCommandTool(),
		mcpNames:    []string{"github", "linear"},
	}
	m.handler.SetManagedAsks(m)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list", "--json"}, `["agent","ask","event","github","help","linear","list","mcp","schedule","session"]` + "\n"},
		{[]string{"--help"}, "Dynamic MCP servers: github, linear\n"},
		{[]string{"help"}, "Dynamic MCP servers: github, linear\n"},
		{[]string{"help", "help"}, "github|linear"},
		{[]string{"help", "github"}, "Usage: memoh tool github --help"},
		{[]string{"help", "ask", "create"}, "Usage: memoh ask create "},
		{[]string{"help", "agent", "sql"}, "memoh agent sql (--query SQL | --file PATH | --schema)\n"},
	} {
		before := m.mcpCalls
		resp, err := m.call(t.Context(), []string{"1"}, tc.args...)
		if err != nil || resp == nil || resp.GetExitCode() != 0 || !strings.Contains(string(resp.GetStdout()), tc.want) {
			t.Fatalf("%v: resp=%v err=%v want %q", tc.args, resp, err, tc.want)
		}
		if m.mcpCalls != before+1 {
			t.Fatalf("%v did not query MCP directory: calls=%d before=%d", tc.args, m.mcpCalls, before)
		}
	}

	// Stdin topic help also sees dynamic MCP servers.
	ctx, info := connect.NewClientContext(authctx.WithContext(t.Context(), m.auth))
	info.RequestHeader().Set(toolipc.AskCapabilityHeader, "1")
	info.RequestHeader().Set(toolipc.AgentCapabilityHeader, "1")
	stdinReq := m.request("help", "--stdin")
	stdinReq.Stdin = []byte("github\n")
	stdinResp, err := m.client.Run(ctx, stdinReq)
	if err != nil || stdinResp == nil || stdinResp.GetExitCode() != 0 || !strings.Contains(string(stdinResp.GetStdout()), "Usage: memoh tool github --help") {
		t.Fatalf("help --stdin github failed: resp=%v err=%v", stdinResp, err)
	}
	if m.commands != 0 || m.runs != 0 {
		t.Fatal("discovery/help had unexpected business side effects")
	}

	// Dependency failure on MCP lookup must never be swallowed as an empty list.
	m.mcpErr = apperr.Wrap(errors.New("mcp store down"), apperr.KindDependency, public.CodeDaemonFailed, "private-mcp-detail")
	for _, args := range [][]string{{"list"}, {"list", "--json"}, {"--help"}, {"help"}, {"help", "github"}, {"help", "agent"}} {
		resp, callErr := m.call(t.Context(), []string{"1"}, args...)
		requireToolResult(t, resp, callErr, toolcli.Unavailable())
	}

	// Permission failure on MCP lookup must return denied, never an empty list.
	m.mcpErr = shared.Forbidden()
	for _, args := range [][]string{{"list"}, {"--help"}, {"help", "github"}} {
		resp, callErr := m.call(t.Context(), []string{"1"}, args...)
		requireToolResult(t, resp, callErr, toolcli.Denied())
	}

	// Delivery recheck after MCP lookup must withhold output if session access is revoked mid-call.
	m.mcpErr = nil
	m.afterMCP = func() {
		m.probe = func(stage string) error {
			if stage == "session" {
				return shared.Forbidden()
			}
			return nil
		}
	}
	resp, err := m.call(t.Context(), []string{"1"}, "--help")
	requireToolResult(t, resp, err, toolcli.Denied())
	m.afterMCP, m.probe = nil, nil

	// Non-agent origin must not query MCP or expose dynamic servers.
	beforeNonAgent := m.mcpCalls
	m.caller.Origin, m.caller.AgentSessionID = "session", ""
	resp, err = m.call(t.Context(), []string{"1"}, "--help")
	requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte(toolcli.ManagedUsage(false))})
	if m.mcpCalls != beforeNonAgent || m.commands != 0 || m.runs != 0 {
		t.Fatalf("non-agent origin queried MCP or ran commands: mcpCalls=%d commands=%d runs=%d", m.mcpCalls, m.commands, m.runs)
	}
}
