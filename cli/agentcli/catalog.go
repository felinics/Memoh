// Package agentcli defines the argument grammar and discovery surface shared
// by managed terminals and their server. It never executes a business command.
package agentcli

import (
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const (
	sessionList      = "session list"
	sessionHistory   = "session history"
	sessionStatus    = "session status"
	sessionConfigGet = "session config get"
	sessionConfigSet = "session config set"
	sessionUsage     = "session usage"
	sessionDelegate  = "session delegate"
	sessionSend      = "session send"
	sessionResume    = "session resume"
	sessionCompact   = "session compact"
	sessionSelector  = "UUID|SESSION_ID|self"

	// ProviderTest runs a live probe and can return a completed negative result.
	ProviderTest = "provider test"
	// SessionSubmit submits text or a workspace media/file reference to a session.
	SessionSubmit = "session submit"
	// SessionSQL discovers or queries the member's persisted session data.
	SessionSQL = "session sql"
	// AgentSubmit is the agent-namespace alias for SessionSubmit.
	AgentSubmit = "agent submit"
	// EventAwait is the managed event-driven wait command path.
	EventAwait = "event await"
	// MCPList lists configured personal and team MCP servers.
	MCPList = "mcp list"
	// MCPStatus inspects one MCP server and its discovered tools.
	MCPStatus = "mcp status"
	// MCPAdd registers a Streamable HTTP or Workspace Stdio MCP server.
	MCPAdd = "mcp add"
	// MCPRemove permanently deletes an MCP server.
	MCPRemove = "mcp remove"
	// MCPEnable enables an MCP server.
	MCPEnable = "mcp enable"
	// MCPDisable disables an MCP server.
	MCPDisable = "mcp disable"
	// MCPReconnect reconnects to an MCP server and refreshes its discovered tools.
	MCPReconnect = "mcp reconnect"
	// MCPTransferScope moves an MCP server between user and tenant scopes.
	MCPTransferScope = "mcp transfer-scope"
	// MCPToolHelp inspects cached tools or one tool's JSON schema on an MCP server.
	MCPToolHelp = "mcp tool help"
	// MCPToolCall invokes one tool on an enabled MCP server on demand.
	MCPToolCall = "mcp tool call"

	secondsValue    = "SECONDS"
	workspacePrefix = "wks"
	workspaceValue  = "WORKSPACE_ID"
	nameValue       = "NAME"
	dirValue        = "DIR"

	sessionNew  = "session new"
	sessionNote = "session note"
	sessionFail = "session fail"
	sessionStop = "session stop"

	agentList         = "agent list"
	agentSpawn        = "agent spawn"
	agentRead         = "agent read"
	agentUsage        = "agent usage"
	agentConfigSet    = "agent config set"
	agentResume       = "agent resume"
	agentCompact      = "agent compact"
	agentThrow        = "agent throw"
	agentSQL          = "agent sql"
	sqlCommand        = "sql"
	spawn             = "session spawn"
	submit            = AgentSubmit
	sessionCommit     = "session commit"
	commit            = "agent commit"
	stop              = "agent stop"
	modelsList        = "provider models list"
	acpEnvs           = "acp envs"
	acpClientList     = "acp client list"
	acpClientAdd      = "acp client add"
	acpClientProbe    = "acp client probe"
	acpClientUsage    = "acp client usage"
	acpClientDelete   = "acp client delete"
	acpClientTransfer = "acp client transfer-scope"
	scheduleCreate    = "schedule create"
	scheduleList      = "schedule list"
	scheduleUpdate    = "schedule update"
	scheduleDelete    = "schedule delete"

	agentFlag       = "agent"
	sessionFlag     = "session"
	parentFlag      = "parent"
	rootFlag        = "root"
	roleFlag        = "role"
	workspaceFlag   = "workspace"
	workdirFlag     = "workdir"
	archivedFlag    = "include-archived"
	messageFlag     = "message"
	fileFlag        = "file"
	mediaFlag       = "media"
	detailFlag      = "detail"
	providerFlag    = "provider"
	acpClientFlag   = "acp-client"
	acpConfigFlag   = "acp-config"
	replaceACPFlag  = "replace-acp-config"
	modelFlag       = "model"
	nameFlag        = "name"
	envFlag         = "env"
	commandFlag     = "command"
	argFlag         = "arg"
	cwdFlag         = "cwd"
	probeFlag       = "probe"
	scopeFlag       = "scope"
	targetScopeFlag = "target-scope"
	scopeValue      = "user|tenant"
	keyValue        = "KEY=VALUE"
	cachedFlag      = "cached"
	maxAgeFlag      = "max-age"
	descriptionFlag = "description"
	revertFlag      = "revert-clock"
	bodyFlag        = "body"
	agentRevert     = "agent revert"
	checkFlag       = "check-message-id"
	firstFlag       = "first"
	lastFlag        = "last"
	fromPartFlag    = "from-part"
	toPartFlag      = "to-part"
	afterFlag       = "after"
	tierFlag        = "service-tier"
	delayFlag       = "delay-seconds"
	cronFlag        = "cron"
	timeoutFlag     = "timeout"
	eventFlag       = "event"
	urlFlag         = "url"
	bearerFlag      = "bearer"
	headerFlag      = "header"
	envVarFlag      = "env-var"
	disabledFlag    = "disabled"
	jsonFlag        = "json"
	serverFlag      = "server"
	toolFlag        = "tool"
	uuidValue       = "UUID"

	historyUsage = " [--revert-clock N] [--body COMMIT|NEXT_BODY | [--from N [--from-part N]] [--to N [--to-part N]] [--types KIND,...]... [--first N | --last N | --count]]"
	statusUsage  = " [(--check-message-id UUID,...)... | --compact-command UUID | --revert-command UUID] [--revert-clock N]"
)

var commands = catalog()

var customFlagUsage = map[string]string{
	SessionSQL:     " (--query SQL | --file PATH | --schema)",
	agentSQL:       " (--query SQL | --file PATH | --schema)",
	EventAwait:     " ((--event EVENT_ID)... [--timeout SECONDS] | --timeout SECONDS) [--message TEXT]",
	MCPAdd:         " (--url URL [--bearer BEARER_TOKEN] [--header KEY=VALUE]... | --env WORKSPACE_ID --command CMD [--arg ARG]... [--cwd DIR] [--env-var KEY=VALUE]...) [--description TEXT] [--disabled] [--scope user|tenant]",
	agentRead:      " [--agent UUID]" + historyUsage,
	sessionHistory: historyUsage,
	"agent status": " [--agent UUID]" + statusUsage,
	sessionStatus:  statusUsage,
	"agent index":  " [--agent UUID] [--revert-clock N [--before C:P]] [--limit N]",
	acpClientUsage: " --provider ID [--cached | --max-age SECONDS]",
}

// Access is the set of capabilities verified for this execution.
type Access struct {
	Session, ProvidersRead, ProvidersWrite bool
}

type command struct {
	path    string
	allowed func(Access) bool
	flags   []clikit.FlagSpec
}

func (c command) takesID() bool {
	return c.path == scheduleUpdate || c.path == scheduleDelete
}

func takesSessionTarget(path string) bool {
	return requiresSessionTarget(path) ||
		path == sessionHistory || path == sessionStatus || path == sessionConfigGet || path == sessionUsage
}

func requiresSessionTarget(path string) bool {
	switch path {
	case sessionStop, sessionSend, sessionResume, sessionCompact, sessionConfigSet:
		return true
	default:
		return false
	}
}

func isSchedulePath(path string) bool {
	switch path {
	case scheduleCreate, scheduleList, scheduleUpdate, scheduleDelete:
		return true
	default:
		return false
	}
}

func (c command) takesServer() bool {
	switch c.path {
	case MCPStatus, MCPAdd, MCPRemove, MCPEnable, MCPDisable, MCPReconnect, MCPTransferScope:
		return true
	default:
		return false
	}
}

func (c command) requiresTextInput() bool {
	return requiresTextInput(c.path)
}

func requiresTextInput(path string) bool {
	switch path {
	case sessionNew, sessionDelegate, sessionNote, sessionFail, spawn, agentSpawn, agentThrow, commit, sessionCommit, scheduleCreate:
		return true
	default:
		return false
	}
}

// IsSubmit reports whether path is session submit or agent submit.
func IsSubmit(path string) bool {
	return path == SessionSubmit || path == AgentSubmit
}

// IsEventAwait reports whether path is the managed event await command.
func IsEventAwait(path string) bool {
	return path == EventAwait
}

// IsMCPPath reports whether path belongs to the managed MCP management or dynamic tool invocation namespace.
func IsMCPPath(path string) bool {
	return strings.HasPrefix(path, "mcp ")
}

// IsMCPDynamicPath reports whether path is an internal dynamic MCP tool dispatch path (hidden from static usage).
func IsMCPDynamicPath(path string) bool {
	return path == MCPToolHelp || path == MCPToolCall
}

// IsMCPNetworkPath reports whether path performs live network or stdio MCP I/O requiring an extended timeout.
func IsMCPNetworkPath(path string) bool {
	switch path {
	case MCPAdd, MCPEnable, MCPReconnect, MCPToolCall:
		return true
	default:
		return false
	}
}

func catalog() []command {
	session := func(a Access) bool { return a.Session }
	read := func(a Access) bool { return a.ProvidersRead }
	write := func(a Access) bool { return a.ProvidersWrite }
	agent := clikit.FlagSpec{Name: agentFlag, Short: "a", ValueName: uuidValue}
	sessionTarget := clikit.FlagSpec{Name: sessionFlag, Short: "s", ValueName: uuidValue}
	id := clikit.FlagSpec{Name: "message-id", ValueName: uuidValue}
	clock := clikit.FlagSpec{Name: "expected-turn-clock", Type: clikit.FlagInt64, ValueName: "N"}
	provider, acpClient := clikit.FlagSpec{Name: providerFlag, ValueName: "ID"}, clikit.FlagSpec{Name: acpClientFlag, ValueName: "ID"}
	acpConfig, replaceACP := clikit.FlagSpec{Name: acpConfigFlag, Type: clikit.FlagStringList, ValueName: keyValue}, clikit.FlagSpec{Name: replaceACPFlag, Type: clikit.FlagBool}
	model, effort, tier := clikit.FlagSpec{Name: modelFlag, ValueName: "MODEL"}, clikit.FlagSpec{Name: "reasoning-effort", ValueName: "LEVEL"}, clikit.FlagSpec{Name: tierFlag, ValueName: "TIER"}
	budget, resume := clikit.FlagSpec{Name: "thinking-budget-tokens", Type: clikit.FlagInt32, ValueName: "N"}, clikit.FlagSpec{Name: "resume", Type: clikit.FlagExplicitBool, ValueName: "true|false"}
	message := clikit.FlagSpec{Name: messageFlag, Short: "m", ValueName: "TEXT"}
	file := clikit.FlagSpec{Name: fileFlag, ValueName: "PATH"}
	media, detail := clikit.FlagSpec{Name: mediaFlag, ValueName: "PATH"}, clikit.FlagSpec{Name: detailFlag, ValueName: "high|original"}
	limit := clikit.FlagSpec{Name: "limit", Type: clikit.FlagInt32, ValueName: "N"}
	page := clikit.FlagSpec{Name: "page-token", ValueName: "TOKEN"}
	revision, from, to := clikit.FlagSpec{Name: revertFlag, Type: clikit.FlagInt64, ValueName: "N"},
		clikit.FlagSpec{Name: "from", Type: clikit.FlagInt64, ValueName: "N"},
		clikit.FlagSpec{Name: "to", Type: clikit.FlagInt64, ValueName: "N"}
	enabled := clikit.FlagSpec{Name: "enabled", Type: clikit.FlagExplicitBool, ValueName: "true|false"}
	description := clikit.FlagSpec{Name: descriptionFlag, ValueName: "TEXT"}
	timeout := clikit.FlagSpec{Name: timeoutFlag, Type: clikit.FlagInt64, ValueName: secondsValue, Description: "Positive seconds; required without --event"}
	eventID := clikit.FlagSpec{Name: eventFlag, Type: clikit.FlagStringList, ValueName: "EVENT_ID"}
	historyFlags := sessionHistoryFlags(revision, from, to)
	statusFlags := sessionStatusFlags(revision)
	configFlags := []clikit.FlagSpec{{Name: "command-id", ValueName: uuidValue}, revision}
	return slices.Concat(
		sessionCatalog(session, agent, sessionTarget, id, clock, resume, provider, acpClient, model, acpConfig, replaceACP, effort, budget, tier, message, file, media, detail, limit, page, revision, from, to, statusFlags, historyFlags, configFlags),
		directoryCatalog(session),
		subagentCatalog(session, agent, id, provider, model, acpConfig, effort, tier, message, file, limit, page),
		[]command{
			{agentRead, session, append([]clikit.FlagSpec{agent}, historyFlags...)},
			{"agent status", session, append([]clikit.FlagSpec{agent}, statusFlags...)},
			{"agent index", session, []clikit.FlagSpec{agent, revision, {Name: "before", ValueName: "C:P"}, limit}},
			{agentUsage, session, []clikit.FlagSpec{agent, revision, from, to}},
			{agentSQL, session, sqlFlagSpecs(file)},
			{"agent config get", session, append([]clikit.FlagSpec{agent}, configFlags...)},
			{agentConfigSet, session, []clikit.FlagSpec{agent, id, clock, resume, provider, acpClient, model, acpConfig, replaceACP, effort, budget, tier}},
			{submit, session, []clikit.FlagSpec{agent, sessionTarget, id, clock, message, file, media, detail}},
			{commit, session, []clikit.FlagSpec{agent, id, clock, message, file}},
			{agentResume, session, []clikit.FlagSpec{agent, id, clock}},
			{stop, session, []clikit.FlagSpec{agent, id}},
			{agentThrow, session, []clikit.FlagSpec{message, file}},
			{agentCompact, session, []clikit.FlagSpec{agent, id, clock, resume}},
			{agentRevert, session, []clikit.FlagSpec{agent, id, revision, {Name: "until-exclusive", Type: clikit.FlagInt64, ValueName: "N", Required: true}, required(resume)}},
		},
		providerCatalog(read, write, provider, model, enabled, limit, page),
		[]command{{EventAwait, session, []clikit.FlagSpec{timeout, eventID, message}}},
		scheduleCatalog(session, agent, sessionTarget, id, clock, description, message, file, enabled),
		mcpCatalog(session, enabled, description, file),
	)
}

func sessionCatalog(
	session func(Access) bool,
	agent, sessionTarget, id, clock, resume, provider, acpClient, model, acpConfig, replaceACP, effort, budget, tier, message, file, media, detail, limit, page, revision, from, to clikit.FlagSpec,
	statusFlags, historyFlags, configFlags []clikit.FlagSpec,
) []command {
	return []command{
		{sessionList, session, []clikit.FlagSpec{{Name: parentFlag, ValueName: sessionSelector}, limit, page}},
		{sessionStatus, session, statusFlags},
		{sessionHistory, session, historyFlags},
		{sessionUsage, session, []clikit.FlagSpec{revision, from, to}},
		{sessionConfigGet, session, configFlags},
		{sessionConfigSet, session, []clikit.FlagSpec{id, clock, resume, provider, acpClient, model, acpConfig, replaceACP, effort, budget, tier}},
		{SessionSQL, session, sqlFlagSpecs(file)},
		{sessionNew, session, []clikit.FlagSpec{message, file, id, provider, acpClient, model}},
		{sessionDelegate, session, []clikit.FlagSpec{
			required(clikit.FlagSpec{Name: nameFlag, ValueName: nameValue}),
			{Name: roleFlag, ValueName: "ROLE"},
			message, file, agent, id, provider, acpClient, model, acpConfig, effort, tier,
			{Name: workspaceFlag, ValueName: workspaceValue},
			{Name: workdirFlag, ValueName: dirValue},
		}},
		{sessionSend, session, []clikit.FlagSpec{id, clock, required(message)}},
		{sessionResume, session, []clikit.FlagSpec{id, clock}},
		{sessionCompact, session, []clikit.FlagSpec{id, clock, resume}},
		{sessionNote, session, []clikit.FlagSpec{message, file, id}},
		{sessionFail, session, []clikit.FlagSpec{message, file}},
		{sessionStop, session, nil},
		{spawn, session, []clikit.FlagSpec{required(agent), id, provider, acpClient, message, file, clock, model, acpConfig, effort, tier}},
		{SessionSubmit, session, []clikit.FlagSpec{sessionTarget, agent, id, clock, message, file, media, detail}},
		{sessionCommit, session, []clikit.FlagSpec{sessionTarget, agent, id, clock, message, file}},
	}
}

func sqlFlagSpecs(file clikit.FlagSpec) []clikit.FlagSpec {
	return []clikit.FlagSpec{{Name: "schema", Type: clikit.FlagBool}, {Name: "query", ValueName: "SQL"}, file}
}

func sessionHistoryFlags(revision, from, to clikit.FlagSpec) []clikit.FlagSpec {
	fromPart := clikit.FlagSpec{Name: fromPartFlag, Type: clikit.FlagInt32, ValueName: "N"}
	toPart := clikit.FlagSpec{Name: toPartFlag, Type: clikit.FlagInt32, ValueName: "N"}
	return []clikit.FlagSpec{
		revision, from, fromPart, to, toPart,
		{Name: "types", Type: clikit.FlagStringList, ValueName: "KIND,..."},
		{Name: firstFlag, Type: clikit.FlagInt32, ValueName: "N"},
		{Name: lastFlag, Type: clikit.FlagInt32, ValueName: "N"},
		{Name: bodyFlag, ValueName: "COMMIT|NEXT_BODY"},
		{Name: "count", Type: clikit.FlagBool},
	}
}

func sessionStatusFlags(revision clikit.FlagSpec) []clikit.FlagSpec {
	return []clikit.FlagSpec{
		{Name: checkFlag, Type: clikit.FlagStringList, ValueName: "UUID,..."},
		{Name: "compact-command", ValueName: uuidValue},
		{Name: "revert-command", ValueName: uuidValue},
		revision,
	}
}

func scheduleCatalog(session func(Access) bool, agent, sessionTarget, id, clock, description, message, file, enabled clikit.FlagSpec) []command {
	delay, at, cron := clikit.FlagSpec{Name: delayFlag, Type: clikit.FlagInt64, ValueName: secondsValue},
		clikit.FlagSpec{Name: "at", ValueName: "INSTANT"},
		clikit.FlagSpec{Name: cronFlag, ValueName: "EXPR"}
	return []command{
		{scheduleCreate, session, []clikit.FlagSpec{agent, sessionTarget, id, clock, required(description), message, file, delay, at, cron}},
		{scheduleList, session, []clikit.FlagSpec{agent, sessionTarget, {Name: afterFlag, ValueName: "TOKEN"}}},
		{scheduleUpdate, session, []clikit.FlagSpec{agent, sessionTarget, id, clock, description, message, file, enabled, delay, at, cron}},
		{scheduleDelete, session, []clikit.FlagSpec{agent, sessionTarget, id, clock}},
	}
}

func subagentCatalog(
	session func(Access) bool,
	agent, id, provider, model, acpConfig, effort, tier, message, file, limit, page clikit.FlagSpec,
) []command {
	return []command{
		{agentList, session, []clikit.FlagSpec{
			{Name: parentFlag, ValueName: "ID"},
			{Name: archivedFlag, Type: clikit.FlagBool},
			limit, page,
		}},
		{agentSpawn, session, []clikit.FlagSpec{
			{Name: rootFlag, Type: clikit.FlagBool},
			{Name: nameFlag, ValueName: nameValue},
			{Name: roleFlag, ValueName: "ROLE"},
			message, file, agent, id, provider,
			{Name: acpClientFlag, ValueName: "ID"},
			model, acpConfig, effort, tier,
			{Name: workspaceFlag, ValueName: workspaceValue},
			{Name: workdirFlag, ValueName: dirValue},
		}},
	}
}

func mcpCatalog(session func(Access) bool, enabled, description, file clikit.FlagSpec) []command {
	scope := clikit.FlagSpec{Name: scopeFlag, ValueName: scopeValue}
	targetScope := clikit.FlagSpec{Name: targetScopeFlag, ValueName: scopeValue, Required: true}
	urlSpec := clikit.FlagSpec{Name: urlFlag, ValueName: "URL"}
	bearer := clikit.FlagSpec{Name: bearerFlag, ValueName: "BEARER_TOKEN"}
	header := clikit.FlagSpec{Name: headerFlag, Type: clikit.FlagStringList, ValueName: keyValue}
	envVar := clikit.FlagSpec{Name: envVarFlag, Type: clikit.FlagStringList, ValueName: keyValue}
	disabled := clikit.FlagSpec{Name: disabledFlag, Type: clikit.FlagBool}
	env := clikit.FlagSpec{Name: envFlag, ValueName: workspaceValue}
	cmdFlag := clikit.FlagSpec{Name: commandFlag, ValueName: "CMD"}
	arg := clikit.FlagSpec{Name: argFlag, Type: clikit.FlagStringList, ValueName: "ARG"}
	cwd := clikit.FlagSpec{Name: cwdFlag, ValueName: dirValue}
	jsonSpec := clikit.FlagSpec{Name: jsonFlag, ValueName: "JSON"}
	serverSpec := clikit.FlagSpec{Name: serverFlag, ValueName: "SERVER", Required: true}
	toolSpec := clikit.FlagSpec{Name: toolFlag, ValueName: "TOOL"}
	return []command{
		{MCPList, session, []clikit.FlagSpec{scope, enabled}},
		{MCPStatus, session, []clikit.FlagSpec{scope}},
		{MCPAdd, session, []clikit.FlagSpec{urlSpec, bearer, header, env, cmdFlag, arg, cwd, envVar, description, disabled, scope}},
		{MCPRemove, session, []clikit.FlagSpec{scope}},
		{MCPEnable, session, []clikit.FlagSpec{scope}},
		{MCPDisable, session, []clikit.FlagSpec{scope}},
		{MCPReconnect, session, []clikit.FlagSpec{scope}},
		{MCPTransferScope, session, []clikit.FlagSpec{scope, targetScope}},
		{MCPToolHelp, session, []clikit.FlagSpec{serverSpec, toolSpec, scope}},
		{MCPToolCall, session, []clikit.FlagSpec{serverSpec, required(toolSpec), jsonSpec, file, scope}},
	}
}

func providerCatalog(
	read, write func(Access) bool,
	provider, model, enabled, limit, page clikit.FlagSpec,
) []command {
	name := clikit.FlagSpec{Name: nameFlag, ValueName: nameValue}
	env := clikit.FlagSpec{Name: envFlag, ValueName: workspaceValue}
	cmdFlag := clikit.FlagSpec{Name: commandFlag, ValueName: "CMD"}
	arg := clikit.FlagSpec{Name: argFlag, Type: clikit.FlagStringList, ValueName: "ARG"}
	cwd := clikit.FlagSpec{Name: cwdFlag, ValueName: dirValue}
	probe := clikit.FlagSpec{Name: probeFlag, Type: clikit.FlagBool}
	scope := clikit.FlagSpec{Name: scopeFlag, ValueName: scopeValue}
	targetScope := clikit.FlagSpec{Name: targetScopeFlag, ValueName: scopeValue}
	cached := clikit.FlagSpec{Name: cachedFlag, Type: clikit.FlagBool}
	maxAge := clikit.FlagSpec{Name: maxAgeFlag, Type: clikit.FlagInt64, ValueName: secondsValue}
	return []command{
		{"provider list", read, []clikit.FlagSpec{{Name: "protocol", ValueName: "PROTOCOL"}, enabled, limit, page}},
		{"provider get", read, []clikit.FlagSpec{required(provider)}},
		{modelsList, read, []clikit.FlagSpec{required(provider)}},
		{ProviderTest, write, []clikit.FlagSpec{required(provider), model}},
		{acpEnvs, read, nil},
		{acpClientList, read, []clikit.FlagSpec{scope, enabled, limit, page}},
		{acpClientAdd, write, []clikit.FlagSpec{required(name), required(env), required(cmdFlag), arg, model, probe, cwd, scope}},
		{acpClientProbe, write, []clikit.FlagSpec{required(provider), cwd}},
		{acpClientUsage, read, []clikit.FlagSpec{required(provider), cached, maxAge}},
		{acpClientDelete, write, []clikit.FlagSpec{required(provider)}},
		{acpClientTransfer, write, []clikit.FlagSpec{required(provider), required(targetScope)}},
	}
}

func required(flag clikit.FlagSpec) clikit.FlagSpec {
	flag.Required = true
	return flag
}

// Allowed checks an exact leaf path, not an argument string or a domain prefix.
func Allowed(path string, access Access) bool {
	for _, c := range commands {
		if path == c.path {
			return c.allowed(access)
		}
	}
	return false
}

// Domains lists only groups containing at least one visible command.
func Domains(access Access) []string {
	var names []string
	for _, c := range commands {
		if IsMCPDynamicPath(c.path) {
			continue
		}
		name, _, _ := strings.Cut(c.path, " ")
		if c.allowed(access) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// Usage returns one invocation per line for the current execution.
func Usage(access Access) string { return Help(nil, access) }

// Help accepts a command path or group and never interpolates caller data.
func Help(args []string, access Access) string {
	return renderHelp(args, access, false)
}

// SharedHelp renders only commands and flags shared with older managed CLIs.
func SharedHelp(args []string, access Access) string {
	return renderHelp(args, access, true)
}

func renderHelp(args []string, access Access, shared bool) string {
	var out strings.Builder
	for _, c := range commands {
		if IsMCPDynamicPath(c.path) || (shared && c.skipShared()) {
			continue
		}
		path := strings.Fields(c.path)
		if c.allowed(access) && len(args) <= len(path) && slices.Equal(args, path[:len(args)]) {
			c.writeHelp(&out, shared)
		}
	}
	return out.String()
}

func (c command) skipShared() bool {
	switch c.path {
	case sessionHistory, sessionStatus, sessionConfigGet, sessionConfigSet,
		sessionUsage, sessionDelegate, sessionSend, sessionResume, sessionCompact:
		return true
	default:
		return false
	}
}

func (c command) writeHelp(out *strings.Builder, shared bool) {
	out.WriteString("memoh " + c.path)
	switch {
	case requiresSessionTarget(c.path):
		out.WriteString(" " + sessionSelector)
	case takesSessionTarget(c.path):
		out.WriteString(" [" + sessionSelector + "]")
	case c.takesID():
		out.WriteString(" ID")
	case c.takesServer():
		out.WriteString(" SERVER")
	case isSessionDirectory(c.path):
		out.WriteString(" " + uuidValue + "|" + self)
	}
	c.writeFlags(out, shared)
	out.WriteByte('\n')
}

func (c command) writeFlags(out *strings.Builder, shared bool) {
	if custom, ok := customFlagUsage[c.path]; ok {
		out.WriteString(custom)
		return
	}
	var triggers []string
	for _, flag := range c.flags {
		if flag.Hidden {
			continue
		}
		if flag.Name == delayFlag || flag.Name == "at" || flag.Name == cronFlag {
			triggers = append(triggers, formatFlagLabel(flag))
			continue
		}
		c.writeFlag(out, flag, shared)
	}
	if c.path == scheduleCreate {
		out.WriteString(" (" + strings.Join(triggers, " | ") + ")")
	} else if len(triggers) != 0 {
		out.WriteString(" [" + strings.Join(triggers, " | ") + "]")
	}
}

func (c command) hasFlag(name string) bool {
	for _, flag := range c.flags {
		if flag.Name == name {
			return true
		}
	}
	return false
}

func (c command) writeFlag(out *strings.Builder, flag clikit.FlagSpec, shared bool) {
	if c.skipFlag(flag, shared) {
		return
	}
	if label, ok := c.pairedFlagUsage(flag); ok {
		out.WriteString(label)
		return
	}
	switch {
	case flag.Required:
		out.WriteString(" " + formatFlagLabel(flag))
	case flag.Type == clikit.FlagStringList:
		out.WriteString(" [" + formatFlagLabel(flag) + "]...")
	default:
		out.WriteString(" [" + formatFlagLabel(flag) + "]")
	}
}

func (c command) skipFlag(flag clikit.FlagSpec, shared bool) bool {
	switch flag.Name {
	case fileFlag, mediaFlag, acpClientFlag:
		return true
	case parentFlag:
		return shared && c.path == sessionList
	case nameFlag:
		return c.path == agentSpawn
	case detailFlag:
		return IsSubmit(c.path)
	case sessionFlag:
		return c.path == AgentSubmit || (shared && isSchedulePath(c.path))
	case agentFlag:
		return c.path == SessionSubmit || c.path == sessionCommit
	default:
		return false
	}
}

func (c command) pairedFlagUsage(flag clikit.FlagSpec) (string, bool) {
	switch flag.Name {
	case rootFlag:
		if c.path == agentSpawn {
			return " (--root [--name NAME] | --name NAME)", true
		}
	case providerFlag:
		if !c.hasFlag(acpClientFlag) {
			return "", false
		}
		if c.path == spawn {
			return " (--provider ID | --acp-client ID)", true
		}
		return " [--provider ID | --acp-client ID]", true
	case messageFlag:
		if c.requiresTextInput() {
			return " (--message TEXT | --file PATH)", true
		}
		if IsSubmit(c.path) {
			return " (--message TEXT | [--message TEXT] (--file PATH | --media PATH) [--detail high|original])", true
		}
		if c.path == scheduleUpdate {
			return " [--message TEXT | --file PATH]", true
		}
	}
	return "", false
}

func formatFlagLabel(flag clikit.FlagSpec) string {
	if flag.ValueName != "" {
		return "--" + flag.Name + " " + flag.ValueName
	}
	return "--" + flag.Name
}
