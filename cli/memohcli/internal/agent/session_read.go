package agent

import (
	"context"
	"slices"
	"strings"
	"uuid"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// SessionReadCommands builds the session status, history, usage, and config commands.
// They share handlers and options with the agent group but take the conversation
// as a required argument instead of --agent.
func SessionReadCommands(rt *runtime.Runtime) []*clikit.Command {
	history := withConversationArg(readCommand(rt))
	history.Name = "history"
	config := &clikit.Command{Name: "config", Short: "Inspect or update conversation model configuration"}
	config.Add(withConversationArg(configGetCommand(rt)), withConversationArg(configSetCommand(rt)))
	return []*clikit.Command{
		withConversationArg(statusCommand(rt)),
		history,
		withConversationArg(usageCommand(rt)),
		config,
	}
}

// SessionDelegateCommand builds `session delegate`, reusing the child-subagent spawn path.
func SessionDelegateCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := spawnCommand(rt)
	cmd.Name = "delegate"
	cmd.Run = func(ctx context.Context, inv *clikit.Invocation) error {
		if err := ValidateConversationID(strings.TrimSpace(inv.String("parent"))); err != nil {
			return err
		}
		if strings.TrimSpace(inv.String("name")) == "" {
			return clikit.Usagef("--name must not be empty")
		}
		return runSpawnSubagent(ctx, rt, inv)
	}
	return cmd
}

// SessionSendCommand builds `session send <uuid> (--message TEXT | --file PATH)` reusing the text submit handler.
func SessionSendCommand(rt *runtime.Runtime) *clikit.Command {
	return withConversationArg(textControlCommand(
		rt,
		"send",
		"Send a text message to an existing conversation",
		"Message text",
		func(text string, req *agentsessionv1.SubmitControlRequest) {
			req.Action = &agentsessionv1.SubmitControlRequest_Input{Input: &agentsessionv1.ChatInput{Text: text}}
		},
	))
}

// SessionResumeCommand builds `session resume <uuid>` reusing the agent resume handler.
func SessionResumeCommand(rt *runtime.Runtime) *clikit.Command {
	return withConversationArg(resumeCommand(rt))
}

// SessionCompactCommand builds `session compact <uuid>` reusing the agent compact handler.
func SessionCompactCommand(rt *runtime.Runtime) *clikit.Command {
	return withConversationArg(compactCommand(rt))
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
