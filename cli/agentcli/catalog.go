// Package agentcli defines the argument grammar and discovery surface shared
// by managed terminals and their server. It never executes a business command.
package agentcli

import (
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const (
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

	secondsValue = "SECONDS"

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
	scheduleUpdate    = "schedule update"
	scheduleDelete    = "schedule delete"

	agentFlag       = "agent"
	sessionFlag     = "session"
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
	cachedFlag      = "cached"
	maxAgeFlag      = "max-age"
	descriptionFlag = "description"
	revertFlag      = "revert-clock"
	checkFlag       = "check-message-id"
	firstFlag       = "first"
	lastFlag        = "last"
	afterFlag       = "after"
	tierFlag        = "service-tier"
	delayFlag       = "delay-seconds"
	cronFlag        = "cron"
	timeoutFlag     = "timeout"
	eventFlag       = "event"
	uuidValue       = "UUID"
)

var commands = catalog()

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

func (c command) requiresTextInput() bool {
	return requiresTextInput(c.path)
}

func requiresTextInput(path string) bool {
	return path == spawn || path == commit || path == sessionCommit || path == scheduleCreate
}

// IsSubmit reports whether path is session submit or agent submit.
func IsSubmit(path string) bool {
	return path == SessionSubmit || path == AgentSubmit
}

// IsEventAwait reports whether path is the managed event await command.
func IsEventAwait(path string) bool {
	return path == EventAwait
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
	acpConfig, replaceACP := clikit.FlagSpec{Name: acpConfigFlag, Type: clikit.FlagStringList, ValueName: "KEY=VALUE"}, clikit.FlagSpec{Name: replaceACPFlag, Type: clikit.FlagBool}
	model, effort, tier := clikit.FlagSpec{Name: modelFlag, ValueName: "MODEL"}, clikit.FlagSpec{Name: "reasoning-effort", ValueName: "LEVEL"}, clikit.FlagSpec{Name: tierFlag, ValueName: "TIER"}
	budget, resume := clikit.FlagSpec{Name: "thinking-budget-tokens", Type: clikit.FlagInt32, ValueName: "N"}, clikit.FlagSpec{Name: "resume", Type: clikit.FlagExplicitBool, ValueName: "true|false", Required: true}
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
	delay, at, cron := clikit.FlagSpec{Name: delayFlag, Type: clikit.FlagInt64, ValueName: secondsValue},
		clikit.FlagSpec{Name: "at", ValueName: "INSTANT"},
		clikit.FlagSpec{Name: cronFlag, ValueName: "EXPR"}
	timeout := clikit.FlagSpec{Name: timeoutFlag, Type: clikit.FlagInt64, ValueName: secondsValue, Required: true}
	eventID := clikit.FlagSpec{Name: eventFlag, Type: clikit.FlagStringList, ValueName: "EVENT_ID"}
	base := []command{
		{"session list", session, []clikit.FlagSpec{limit, page}},
		{SessionSQL, session, []clikit.FlagSpec{{Name: "schema", Type: clikit.FlagBool}, {Name: "query", ValueName: "SQL"}, file}},
		{spawn, session, []clikit.FlagSpec{required(agent), id, provider, acpClient, message, file, clock, model, acpConfig, effort, tier}},
		{SessionSubmit, session, []clikit.FlagSpec{sessionTarget, agent, id, clock, message, file, media, detail}},
		{sessionCommit, session, []clikit.FlagSpec{sessionTarget, agent, id, clock, message, file}},
		{"agent read", session, []clikit.FlagSpec{
			agent, revision, from, to,
			{Name: "types", Type: clikit.FlagStringList, ValueName: "KIND,..."},
			{Name: firstFlag, Type: clikit.FlagInt32, ValueName: "N"},
			{Name: lastFlag, Type: clikit.FlagInt32, ValueName: "N"},
			{Name: "count", Type: clikit.FlagBool},
		}},
		{"agent status", session, []clikit.FlagSpec{agent, {Name: checkFlag, Type: clikit.FlagStringList, ValueName: "UUID,..."}}},
		{"agent index", session, []clikit.FlagSpec{agent, revision, {Name: "before", ValueName: "C:P"}, limit}},
		{"agent usage", session, []clikit.FlagSpec{agent, revision, from, to}},
		{"agent config get", session, []clikit.FlagSpec{agent}},
		{"agent config set", session, []clikit.FlagSpec{agent, id, clock, resume, provider, acpClient, model, acpConfig, replaceACP, effort, budget, tier}},
		{submit, session, []clikit.FlagSpec{agent, sessionTarget, id, clock, message, file, media, detail}},
		{commit, session, []clikit.FlagSpec{agent, id, clock, message, file}},
		{"agent resume", session, []clikit.FlagSpec{agent, id, clock}},
		{stop, session, []clikit.FlagSpec{agent, id}},
		{"agent compact", session, []clikit.FlagSpec{agent, id, clock, resume}},
		{EventAwait, session, []clikit.FlagSpec{timeout, eventID, message}},
		{scheduleCreate, session, []clikit.FlagSpec{agent, id, clock, required(description), message, file, delay, at, cron}},
		{"schedule list", session, []clikit.FlagSpec{agent, {Name: afterFlag, ValueName: "TOKEN"}}},
		{scheduleUpdate, session, []clikit.FlagSpec{agent, id, clock, description, message, file, enabled, delay, at, cron}},
		{scheduleDelete, session, []clikit.FlagSpec{agent, id, clock}},
	}
	return slices.Concat(base[:16], providerCatalog(read, write, provider, model, enabled, limit, page), base[16:])
}

func providerCatalog(
	read, write func(Access) bool,
	provider, model, enabled, limit, page clikit.FlagSpec,
) []command {
	name := clikit.FlagSpec{Name: nameFlag, ValueName: "NAME"}
	env := clikit.FlagSpec{Name: envFlag, ValueName: "WORKSPACE_ID"}
	cmdFlag := clikit.FlagSpec{Name: commandFlag, ValueName: "CMD"}
	arg := clikit.FlagSpec{Name: argFlag, Type: clikit.FlagStringList, ValueName: "ARG"}
	cwd := clikit.FlagSpec{Name: cwdFlag, ValueName: "DIR"}
	probe := clikit.FlagSpec{Name: probeFlag, Type: clikit.FlagBool}
	scope := clikit.FlagSpec{Name: scopeFlag, ValueName: "user|tenant"}
	targetScope := clikit.FlagSpec{Name: targetScopeFlag, ValueName: "user|tenant"}
	cached := clikit.FlagSpec{Name: cachedFlag, Type: clikit.FlagBool}
	maxAge := clikit.FlagSpec{Name: maxAgeFlag, Type: clikit.FlagInt64, ValueName: secondsValue}
	return []command{
		{"provider list", read, []clikit.FlagSpec{{Name: "protocol", ValueName: "PROTOCOL"}, enabled, limit, page}},
		{"provider get", read, []clikit.FlagSpec{required(provider)}},
		{modelsList, read, []clikit.FlagSpec{required(provider)}},
		{ProviderTest, write, []clikit.FlagSpec{required(provider), model}},
		{acpEnvs, read, nil},
		{acpClientList, read, []clikit.FlagSpec{scope, enabled, limit, page}},
		{acpClientAdd, write, []clikit.FlagSpec{required(name), required(env), required(cmdFlag), arg, model, probe, scope}},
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
	var out strings.Builder
	for _, c := range commands {
		path := strings.Fields(c.path)
		if c.allowed(access) && len(args) <= len(path) && slices.Equal(args, path[:len(args)]) {
			out.WriteString("memoh " + c.path)
			if c.takesID() {
				out.WriteString(" ID")
			}
			c.writeFlags(&out)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func (c command) writeFlags(out *strings.Builder) {
	if c.path == SessionSQL {
		out.WriteString(" [--schema | --query SQL | --file PATH]")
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
		c.writeFlag(out, flag)
	}
	if c.path == scheduleCreate {
		out.WriteString(" (" + strings.Join(triggers, " | ") + ")")
	} else if len(triggers) != 0 {
		out.WriteString(" [" + strings.Join(triggers, " | ") + "]")
	}
}

func (c command) writeFlag(out *strings.Builder, flag clikit.FlagSpec) {
	switch {
	case flag.Name == messageFlag && c.requiresTextInput():
		out.WriteString(" (--message TEXT | --file PATH)")
	case flag.Name == messageFlag && IsSubmit(c.path):
		out.WriteString(" [--message TEXT] [--file PATH | --media PATH]")
	case flag.Name == messageFlag && c.path == scheduleUpdate:
		out.WriteString(" [--message TEXT | --file PATH]")
	case flag.Name == fileFlag, flag.Name == mediaFlag:
	case flag.Name == sessionFlag && c.path == AgentSubmit:
	case flag.Name == agentFlag && (c.path == SessionSubmit || c.path == sessionCommit):
	case flag.Required:
		out.WriteString(" " + formatFlagLabel(flag))
	default:
		out.WriteString(" [" + formatFlagLabel(flag) + "]")
	}
}

func formatFlagLabel(flag clikit.FlagSpec) string {
	if flag.ValueName != "" {
		return "--" + flag.Name + " " + flag.ValueName
	}
	return "--" + flag.Name
}
