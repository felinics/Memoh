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

	spawn          = "session spawn"
	submit         = "agent submit"
	modelsList     = "provider models list"
	scheduleCreate = "schedule create"
	scheduleUpdate = "schedule update"
	scheduleDelete = "schedule delete"

	agentFlag       = "agent"
	messageFlag     = "message"
	fileFlag        = "file"
	providerFlag    = "provider"
	modelFlag       = "model"
	descriptionFlag = "description"
	revertFlag      = "revert-clock"
	checkFlag       = "check-message-id"
	firstFlag       = "first"
	lastFlag        = "last"
	afterFlag       = "after"
	tierFlag        = "service-tier"
	delayFlag       = "delay-seconds"
	cronFlag        = "cron"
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

func catalog() []command {
	session := func(a Access) bool { return a.Session }
	read := func(a Access) bool { return a.ProvidersRead }
	write := func(a Access) bool { return a.ProvidersWrite }
	agent := clikit.FlagSpec{Name: agentFlag, Short: "a", ValueName: "UUID"}
	id := clikit.FlagSpec{Name: "message-id", ValueName: "UUID", Required: true}
	clock := clikit.FlagSpec{Name: "expected-turn-clock", Type: clikit.FlagInt64, ValueName: "N"}
	provider := clikit.FlagSpec{Name: providerFlag, ValueName: "ID"}
	model := clikit.FlagSpec{Name: modelFlag, ValueName: "MODEL"}
	effort := clikit.FlagSpec{Name: "reasoning-effort", ValueName: "LEVEL"}
	tier := clikit.FlagSpec{Name: tierFlag, ValueName: "TIER"}
	budget := clikit.FlagSpec{Name: "thinking-budget-tokens", Type: clikit.FlagInt32, ValueName: "N"}
	resume := clikit.FlagSpec{Name: "resume", Type: clikit.FlagExplicitBool, ValueName: "true|false", Required: true}
	message := clikit.FlagSpec{Name: messageFlag, ValueName: "TEXT"}
	file := clikit.FlagSpec{Name: fileFlag, Hidden: true}
	limit := clikit.FlagSpec{Name: "limit", Type: clikit.FlagInt32, ValueName: "N"}
	page := clikit.FlagSpec{Name: "page-token", ValueName: "TOKEN"}
	revision := clikit.FlagSpec{Name: revertFlag, Type: clikit.FlagInt64, ValueName: "N"}
	from := clikit.FlagSpec{Name: "from", Type: clikit.FlagInt64, ValueName: "N"}
	to := clikit.FlagSpec{Name: "to", Type: clikit.FlagInt64, ValueName: "N"}
	enabled := clikit.FlagSpec{Name: "enabled", Type: clikit.FlagExplicitBool, ValueName: "true|false"}
	description := clikit.FlagSpec{Name: descriptionFlag, ValueName: "TEXT"}
	delay := clikit.FlagSpec{Name: delayFlag, Type: clikit.FlagInt64, ValueName: "SECONDS"}
	at := clikit.FlagSpec{Name: "at", ValueName: "INSTANT"}
	cron := clikit.FlagSpec{Name: cronFlag, ValueName: "EXPR"}
	return []command{
		{"session list", session, []clikit.FlagSpec{limit, page}},
		{spawn, session, []clikit.FlagSpec{required(agent), id, required(provider), message, file, clock, model, effort, tier}},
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
		{"agent config set", session, []clikit.FlagSpec{agent, id, clock, resume, provider, model, effort, budget, tier}},
		{submit, session, []clikit.FlagSpec{agent, id, clock, message, file}},
		{"agent commit", session, []clikit.FlagSpec{agent, id, clock, required(message)}},
		{"agent resume", session, []clikit.FlagSpec{agent, id, clock}},
		{"agent stop", session, []clikit.FlagSpec{agent, id}},
		{"agent compact", session, []clikit.FlagSpec{agent, id, clock, resume}},
		{"provider list", read, []clikit.FlagSpec{{Name: "protocol", ValueName: "PROTOCOL"}, enabled, limit, page}},
		{"provider get", read, []clikit.FlagSpec{required(provider)}},
		{modelsList, read, []clikit.FlagSpec{required(provider)}},
		{ProviderTest, write, []clikit.FlagSpec{required(provider), model}},
		{scheduleCreate, session, []clikit.FlagSpec{agent, id, clock, required(description), required(message), delay, at, cron}},
		{"schedule list", session, []clikit.FlagSpec{agent, {Name: afterFlag, ValueName: "TOKEN"}}},
		{scheduleUpdate, session, []clikit.FlagSpec{agent, id, clock, description, message, enabled, delay, at, cron}},
		{scheduleDelete, session, []clikit.FlagSpec{agent, id, clock}},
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
			if c.path == modelsList {
				out.WriteString("  # HTTP: ordered capabilities, default flags and counts. ACP: model option availability and count only. Positions are not IDs. For commands accepting --model, pass a known ID or omit the flag.")
			}
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func (c command) writeFlags(out *strings.Builder) {
	var triggers []string
	for _, flag := range c.flags {
		if flag.Hidden {
			continue
		}
		label := "--" + flag.Name
		if flag.ValueName != "" {
			label += " " + flag.ValueName
		}
		switch {
		case flag.Name == delayFlag || flag.Name == "at" || flag.Name == cronFlag:
			triggers = append(triggers, label)
		case flag.Required || flag.Name == messageFlag && (c.path == spawn || c.path == submit):
			out.WriteString(" " + label)
		default:
			out.WriteString(" [" + label + "]")
		}
	}
	if c.path == scheduleCreate {
		out.WriteString(" (" + strings.Join(triggers, " | ") + ")")
	} else if len(triggers) != 0 {
		out.WriteString(" [" + strings.Join(triggers, " | ") + "]")
	}
}
