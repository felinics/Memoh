package agent

import (
	"slices"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// SessionReadCommands builds the session status, history and config get commands.
// They share handlers and options with the agent group but take the conversation
// as a required argument instead of --agent.
func SessionReadCommands(rt *runtime.Runtime) []*clikit.Command {
	history := withConversationArg(readCommand(rt))
	history.Name = "history"
	config := &clikit.Command{Name: "config", Short: "Inspect conversation model configuration"}
	config.Add(withConversationArg(configGetCommand(rt)))
	return []*clikit.Command{withConversationArg(statusCommand(rt)), history, config}
}

// ValidateConversationID accepts the nonzero UUIDs that the server accepts.
func ValidateConversationID(raw string) error {
	if id, err := uuid.Parse(raw); err != nil || id == uuid.Nil() {
		return clikit.Usagef("expected a nonzero conversation UUID, got %q", raw)
	}
	return nil
}

func withConversationArg(cmd *clikit.Command) *clikit.Command {
	cmd.Flags = slices.DeleteFunc(cmd.Flags, func(f clikit.FlagSpec) bool { return f.Name == flagAgent })
	cmd.Args = []clikit.ArgSpec{{Name: "uuid", Required: true, Description: descConversationUUID}}
	cmd.ValidateArgs = func(args []string) error { return ValidateConversationID(args[0]) }
	return cmd
}

// conversationID returns the session argument or the agent group's --agent flag.
func conversationID(inv *clikit.Invocation) string {
	if len(inv.Args) > 0 {
		return inv.Args[0]
	}
	return inv.String(flagAgent)
}
