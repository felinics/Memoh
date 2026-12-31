// Package toolcli implements server-side commands whose results can be shared
// with all viewers of a managed execution. Clients submit argv to ToolService.
package toolcli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	exitUsage       = 64
	exitData        = 65
	exitUnavailable = 69
	exitNoPerm      = 77
)

const (
	list         = "list"
	help         = "help"
	ask          = "ask"
	flagJSON     = "--json"
	listUsage    = "Usage: memoh tool list [--json]\n"
	mcpToolUsage = "       memoh tool <server> [--help | <tool> [--help | --json JSON | --file PATH] [--scope user|tenant]]\n"
)

// Caller identifies the original operator and execution verified by the server
// for this call. Only agent starts carry an agent session ID.
type Caller struct {
	TenantID, WorkspaceID, ExecutionID uuid.UUID
	PrincipalID, MemberID              uuid.UUID
	Origin, AgentSessionID             string
}

// Result keeps command output separate from diagnostics.
type Result struct {
	Stdout, Stderr []byte
	ExitCode       int
}

type directory struct {
	canAsk     bool
	access     agentcli.Access
	mcpServers []string
}

func (c Caller) complete() bool {
	if c.TenantID == uuid.Nil() || c.WorkspaceID == uuid.Nil() || c.ExecutionID == uuid.Nil() ||
		c.PrincipalID == uuid.Nil() || c.MemberID == uuid.Nil() {
		return false
	}
	switch c.Origin {
	case "agent":
		return strings.TrimSpace(c.AgentSessionID) != ""
	case "session", "pat", "tenant_api_key":
		return c.AgentSessionID == ""
	default:
		return false
	}
}

// UsageError returns a short hint for a request rejected before dispatch.
func UsageError() Result {
	return Result{Stderr: []byte("Usage: memoh tool --help\n"), ExitCode: exitUsage}
}

// InputTooLarge reports that stdin exceeded the request limit.
func InputTooLarge() Result {
	return Result{Stderr: []byte("Input too large.\n"), ExitCode: exitData}
}

// Unavailable reports a failed call without implying access was revoked.
func Unavailable() Result {
	return Result{Stderr: []byte("Tool unavailable.\n"), ExitCode: exitUnavailable}
}

// Denied reports an access refusal without exposing the reason.
func Denied() Result {
	return Result{Stderr: []byte("Tool access denied.\n"), ExitCode: exitNoPerm}
}

// Run accepts managed wire arguments and a separately authorized caller.
func Run(ctx context.Context, caller Caller, args []string, stdin []byte) Result {
	return RunWithAsk(ctx, caller, args, stdin, nil)
}

// IsAsk distinguishes a session operation from optional command discovery.
func IsAsk(args []string) bool {
	return len(args) > 0 && args[0] == ask
}

// IsEventAwait reports whether args invoke a blocking managed event await command.
func IsEventAwait(args []string) bool {
	return len(args) >= 2 && args[0] == "event" && args[1] == "await"
}

// IsMCPNetwork reports whether args invoke a live MCP network/stdio operation needing an extended timeout.
func IsMCPNetwork(args []string) bool {
	if len(args) < 2 || args[0] != "mcp" {
		return false
	}
	if args[1] == "add" || args[1] == "enable" || args[1] == "reconnect" {
		return true
	}
	return len(args) >= 3 && args[1] == "tool" && args[2] == "call"
}

// RunWithAsk exposes the session commands only with a server-bound capability.
func RunWithAsk(ctx context.Context, caller Caller, args []string, stdin []byte, invoke AskFunc) Result {
	return RunManaged(ctx, caller, args, stdin, invoke, agentcli.Access{}, nil)
}

// RunManaged accepts only capabilities verified by ToolService for this call.
// The session operator checks the execution again before applying the command.
func RunManaged(ctx context.Context, caller Caller, args []string, stdin []byte, askFn AskFunc, access agentcli.Access, invoke func(context.Context, op.ManagedRequest) ([]byte, error)) Result {
	return RunManagedWithMCP(ctx, caller, args, stdin, askFn, access, nil, invoke)
}

// RunManagedWithMCP extends RunManaged with dynamic mountable MCP server names discovered for `tool list`.
func RunManagedWithMCP(
	ctx context.Context,
	caller Caller,
	args []string,
	stdin []byte,
	askFn AskFunc,
	access agentcli.Access,
	mcpServers []string,
	invoke func(context.Context, op.ManagedRequest) ([]byte, error),
) Result {
	if ctx.Err() != nil {
		return Unavailable()
	}
	if !caller.complete() {
		return Denied()
	}
	agent := caller.Origin == "agent" && caller.PrincipalID == caller.MemberID
	if !agent {
		invoke = nil
		mcpServers = nil
	}
	if invoke == nil {
		access = agentcli.Access{}
		mcpServers = nil
	}
	d := directory{canAsk: agent && askFn != nil, access: access, mcpServers: mcpServers}
	if IsAsk(args) {
		if !d.canAsk {
			return Denied()
		}
		return runAsk(ctx, args[1:], stdin, askFn)
	}
	if len(args) > 0 && !slices.Contains([]string{list, help, "--help"}, args[0]) {
		return runCommand(ctx, args, stdin, access, invoke)
	}
	return d.runShared(args, stdin)
}

func runCommand(ctx context.Context, args []string, stdin []byte, access agentcli.Access, invoke func(context.Context, op.ManagedRequest) ([]byte, error)) Result {
	req, err := agentcli.Parse(ctx, args)
	if err != nil {
		return invalidCommand()
	}
	if invoke == nil || !agentcli.Allowed(req.Path, access) {
		return Denied()
	}
	switch {
	case agentcli.IsSubmit(req.Path):
		if len(stdin) != 0 {
			return unexpectedInput()
		}
	case req.File != "":
		if !validFilePayload(stdin) {
			return unexpectedInput()
		}
		if req.Path == agentcli.SessionSQL {
			req.Query = string(stdin)
		} else {
			req.Message = string(stdin)
		}
	case len(stdin) != 0:
		return unexpectedInput()
	}
	data, err := invoke(ctx, toManagedRequest(req))
	if ctx.Err() != nil || err != nil {
		if reason := rejection(req.Path, err); reason != "" {
			return Result{Stderr: []byte(reason), ExitCode: exitData}
		}
		return commandFailure(ctx, err, unconfirmed(&req))
	}
	return commandReceipt(&req, data)
}

// rejection returns the fixed text for a refusal the caller can resolve.
func rejection(path string, err error) string {
	ae, ok := errors.AsType[*apperr.Error](err)
	switch {
	case !ok:
		return ""
	case path == agentcli.ProviderTest && ae.Kind == apperr.KindInvalidInput:
		return toolipc.ProviderModelRequired
	case path == agentcli.SessionArchive && ae.Code == public.CodeScheduleArchiveConflict:
		return toolipc.SessionHasSchedules
	default:
		return ""
	}
}

func toManagedRequest(req agentcli.Request) op.ManagedRequest {
	return op.ManagedRequest{
		CommandID: req.CommandID, CompactCommand: req.CompactCommand, RevertCommand: req.RevertCommand, UntilExclusive: req.UntilExclusive,
		Schema: req.Schema, Query: req.Query,
		Path: req.Path, Target: req.Target, MessageID: req.MessageID, Provider: req.Provider,
		Model: req.Model, Message: req.Message, File: req.File, Detail: req.Detail, Description: req.Description,
		ScheduleID: req.ScheduleID, At: req.At, Cron: req.Cron, PageToken: req.PageToken,
		CheckMessageID: req.CheckMessageID, Clock: req.Clock, From: req.From, To: req.To,
		FromPart: req.FromPart, ToPart: req.ToPart,
		DelaySeconds: req.DelaySeconds, Resume: req.Resume, Enabled: req.Enabled,
		Limit: req.Limit, First: req.First, Last: req.Last, Count: req.Count, Types: req.Types,
		ReasoningEffort: req.ReasoningEffort, ServiceTier: req.ServiceTier,
		ThinkingBudget: req.ThinkingBudget, Protocol: req.Protocol, Before: req.Before,
		RevertClock: req.RevertClock, CheckMessageIDs: req.CheckMessageIDs,
		Body:  req.Body,
		Label: req.Label,
		Env:   req.Env, Command: req.Command, Args: req.Args, Cwd: req.Cwd, Probe: req.Probe,
		Scope: req.Scope, TargetScope: req.TargetScope, Cached: req.Cached, MaxAgeSeconds: req.MaxAgeSeconds,
		ACPConfigOverrides: req.ACPConfigOverrides, ReplaceACPConfigOverrides: req.ReplaceACPConfigOverrides,
		Timeout: req.Timeout, Events: req.Events,
		MCPServer: req.MCPServer, MCPTool: req.MCPTool,
		MCPScope: req.MCPScope, MCPTargetScope: req.MCPTargetScope,
		MCPURL: req.MCPURL, MCPBearer: req.MCPBearer,
		MCPHeaders: req.MCPHeaders, MCPEnvVars: req.MCPEnvVars,
		MCPDisabled: req.MCPDisabled,
		Parent:      req.Parent, Root: req.Root, Name: req.Name, Role: req.Role,
		ACPClient: req.ACPClient, WorkspaceID: req.WorkspaceID, WorkingDirectory: req.WorkingDirectory,
		IncludeArchived: req.IncludeArchived,
	}
}

func unconfirmed(req *agentcli.Request) Result {
	if req.HasSideEffects() {
		return Result{Stderr: []byte(toolipc.CommandOutcomeUnknown), ExitCode: exitUnavailable}
	}
	return Unavailable()
}

func commandReceipt(req *agentcli.Request, data []byte) Result {
	// Trust only the operator's typed projection. Reject a broken or oversized
	// receipt as a whole; a partial result cannot confirm a mutation.
	if len(data) == 0 || len(data) >= toolipc.MaxStream || (data[0] != '{' && data[0] != '[') ||
		bytes.ContainsAny(data, "\r\n") || !jsontext.Value(data).IsValid() {
		return unconfirmed(req)
	}
	code := 0
	if req.Path == agentcli.SessionSQL {
		var result struct {
			Error jsontext.Value `json:"error"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return unconfirmed(req)
		}
		if result.Error != nil {
			code = 1
		}
	}
	if req.Path == agentcli.ProviderTest {
		var probe struct {
			ProviderID string `json:"provider_id"`
			OK         *bool  `json:"ok"`
		}
		if err := json.Unmarshal(data, &probe, json.RejectUnknownMembers(true)); err != nil || probe.ProviderID != req.Provider || probe.OK == nil {
			return unconfirmed(req)
		}
		if !*probe.OK {
			code = 1
		}
	}
	return Result{Stdout: append(data, '\n'), ExitCode: code}
}

func commandFailure(ctx context.Context, err error, unknown Result) Result {
	ae, ok := errors.AsType[*apperr.Error](err)
	if ok {
		if ae.Code == op.CodeManagedAskOutcomeUnknown {
			return unknown
		}
		switch ae.Kind {
		case apperr.KindPermissionDenied, apperr.KindUnauthenticated, apperr.KindNotFound:
			return Denied()
		case apperr.KindInvalidInput:
			if ae.Code == "workspace.invalid_file" {
				return unexpectedInput()
			}
			return UsageError()
		default:
		}
	}
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return unknown
	}
	return Unavailable()
}

func invalidCommand() Result {
	return Result{Stderr: []byte(ManagedUsage(false)), ExitCode: exitUsage}
}

func unexpectedInput() Result {
	return Result{Stderr: []byte("Unexpected input.\n"), ExitCode: exitData}
}

// Only exact command forms may select fixed responses. Never echo input or
// pass the caller's identity into shared output.
func (d directory) runShared(args []string, stdin []byte) Result {
	var output string
	switch {
	case slices.Equal(args, []string{list}), slices.Equal(args, []string{list, flagJSON}):
		output = d.list(len(args) == 2)
	case slices.Equal(args, []string{"--help"}), slices.Equal(args, []string{help}):
		output = d.usage()
	case slices.Equal(args, []string{help, "--stdin"}):
		return d.stdinHelp(string(stdin))
	case len(args) >= 2 && args[0] == help:
		output = d.topicHelp(args[1:])
	}
	if output == "" {
		return invalidCommand()
	}
	if len(stdin) != 0 {
		return unexpectedInput()
	}
	if len(output) > toolipc.MaxStream {
		return Unavailable()
	}
	return Result{Stdout: []byte(output)}
}

func (d directory) list(asJSON bool) string {
	names := d.names()
	slices.Sort(names)
	if !asJSON {
		return strings.Join(names, "\n") + "\n"
	}
	data, err := json.Marshal(names)
	if err != nil {
		return ""
	}
	return string(data) + "\n"
}

func (d directory) mountableMCPServers() []string {
	if !d.access.Session || len(d.mcpServers) == 0 {
		return nil
	}
	var servers []string
	for _, srv := range d.mcpServers {
		if agentcli.IsMountableMCPServerName(srv) && !slices.Contains(servers, srv) {
			servers = append(servers, srv)
		}
	}
	slices.Sort(servers)
	return servers
}

func (d directory) names() []string {
	names := []string{list, help}
	if d.canAsk {
		names = []string{ask, list, help}
	}
	return slices.Concat(names, agentcli.Domains(d.access), d.mountableMCPServers())
}

func (d directory) helpUsage() string {
	return "memoh tool help [" + strings.Join(d.names(), "|") + "]\n       memoh tool help --stdin\n"
}

func (d directory) stdinHelp(input string) Result {
	name, crlf := strings.CutSuffix(input, "\r\n")
	if !crlf {
		name = strings.TrimSuffix(name, "\n")
	}
	if text := d.topicHelp([]string{name}); text != "" && len(text) <= toolipc.MaxStream {
		return Result{Stdout: []byte(text)}
	}
	return Result{Stderr: []byte("Expected one command name on stdin.\n"), ExitCode: exitData}
}

func (d directory) topicHelp(path []string) string {
	switch {
	case slices.Equal(path, []string{list}):
		return listUsage + "List available commands, one per line or as a JSON array.\n"
	case slices.Equal(path, []string{help}):
		return "Usage: " + d.helpUsage() + "Read one command name from stdin with --stdin.\n"
	case d.canAsk && len(path) >= 1 && path[0] == ask:
		return askTopicHelp(path[1:])
	case len(path) == 1 && slices.Contains(d.mountableMCPServers(), path[0]):
		return mcpServerHelp(path[0])
	default:
		return agentcli.SharedHelp(path, d.access)
	}
}

func (d directory) usage() string {
	var b strings.Builder
	b.WriteString(listUsage)
	b.WriteString("       ")
	b.WriteString(d.helpUsage())
	b.WriteString("       memoh tool --help\n")
	if d.access.Session {
		b.WriteString(mcpToolUsage)
	}
	if d.canAsk {
		b.WriteString(askUsage)
	}
	b.WriteString(agentcli.SharedHelp(nil, d.access))
	if servers := d.mountableMCPServers(); len(servers) != 0 {
		b.WriteString("Dynamic MCP servers: ")
		b.WriteString(strings.Join(servers, ", "))
		b.WriteByte('\n')
		for _, srv := range servers {
			b.WriteString("memoh tool ")
			b.WriteString(srv)
			b.WriteString(" (--help | <tool> [--help | --json JSON | --file PATH]) [--scope user|tenant]\n")
		}
	}
	return b.String()
}

func askTopicHelp(sub []string) string {
	if len(sub) == 0 {
		return askHelp
	}
	if len(sub) != 1 {
		return ""
	}
	switch sub[0] {
	case askCreate:
		return "Usage: memoh ask create [--message-id <UUID>] (--json <AskForm> | --file <PATH>) [--wait]\n" +
			"AskForm fields: {\"questions\":[{\"id\":\"q1\",\"header\":\"Topic\",\"question\":\"Continue?\"," +
			"\"options\":[{\"label\":\"Yes\",\"description\":\"Proceed\"}],\"isMultiSelect\":false,\"isSecret\":false}]}\n" +
			"Snake-case aliases `is_multi_select` and `is_secret` are also accepted.\n" +
			`Example AskForm: {"questions":[{"id":"q1","question":"Continue?"}]}` + "\n" +
			"Omit --message-id to auto-generate a UUIDv7, or reuse the original UUID and payload to reconcile an uncertain outcome.\n" +
			"Pass --wait on create, run `memoh ask wait <id>`, or pass the returned `resolved_event_id` to `await_event` to wait until the user answers. Secret answers are redacted.\n"
	case askWait:
		return "Usage: memoh ask wait <id>\n" +
			"Block until the specified question in the current session is answered.\n"
	case askGet:
		return "Usage: memoh ask get (<id> | <child>:<id>)\n" +
			"Inspect one question and its redacted response in the current session or a direct child session.\n"
	case list:
		return "Usage: memoh ask list [--agent <child>] [--after <id>]\n" +
			"List questions for the current session and pending direct child questions.\n"
	case askAnswer:
		return "Usage: memoh ask answer <child>:<id> [--message-id <UUID>] (--json <AskResponse> | --file <PATH>) [--expected-revert-clock <N>]\n" +
			`Example AskResponse: {"answers":{"q1":{"answers":["Yes"],"user_note":"Proceed"}}}` + "\n" +
			"ask answer returns an admission receipt (`status: \"admitted\"`) once queued, not proof that the child has committed it; run `memoh ask get <child>:<id>` to confirm `answered` status.\n"
	default:
		return ""
	}
}

func mcpServerHelp(server string) string {
	return "Usage: memoh tool " + server + " --help [--scope user|tenant]\n" +
		"       memoh tool " + server + " <tool> --help [--scope user|tenant]\n" +
		"       memoh tool " + server + " <tool> [--json JSON | --file PATH] [--scope user|tenant]\n"
}

// ManagedUsage projects the managed command set without invoking a command.
// Clients without agent command discovery retain the original help surface.
func ManagedUsage(canAsk bool, access ...agentcli.Access) string {
	d := directory{canAsk: canAsk}
	if len(access) == 1 {
		d.access = access[0]
	}
	return d.usage()
}

// ManagedHint describes the optional managed memoh CLI available alongside regular shell commands.
func ManagedHint(canAsk bool) string {
	hint := "The managed `memoh` CLI is also available in this shell (run `memoh tool list` or `memoh tool help` for available `memoh` subcommands)."
	if canAsk {
		hint += " Use `memoh ask create` to ask the user in this session."
	}
	return hint
}
