package agent

import (
	"context"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// SessionStopCommand builds the session stop command. Unlike agent stop, it only
// requests cancellation and always takes the conversation as an argument.
func SessionStopCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:         "stop",
		Short:        "Request cancellation of a conversation's current turn",
		Args:         []clikit.ArgSpec{{Name: "uuid", Required: true, Description: descConversationUUID}},
		ValidateArgs: func(args []string) error { return ValidateConversationID(args[0]) },
		Annotations:  clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return stopTurn(ctx, rt, inv, &agentsessionv1.StopTurnRequest{ConversationId: inv.Args[0]})
		},
	}
}
