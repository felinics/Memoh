package inbox

import (
	"context"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// NewCommand builds the inbox command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	client := func(ctx context.Context, inv *clikit.Invocation) (notificationsv1connect.NotificationServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return notificationsv1connect.NewNotificationServiceClient(rpc.Conn()), nil
	}
	readOnlyAuth := clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true})

	cmd := &clikit.Command{
		Name:  "inbox",
		Short: "Read notifications and manage preferences",
	}
	cmd.Add(
		clikit.Unary("list", "List inbox items", client, notificationsv1connect.NotificationServiceClient.ListInboxItems, readOnlyAuth),
		clikit.Unary("unread", "Show unread notification count", client, notificationsv1connect.NotificationServiceClient.GetUnreadCount,
			clikit.Aliases("unread-count"), readOnlyAuth,
		),
		clikit.Unary("read", "Mark an inbox item as read", client, notificationsv1connect.NotificationServiceClient.MarkInboxItemRead,
			clikit.Args("item_id"),
			clikit.Annotate(clikit.Annotations{Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("read-all", "Mark all inbox items as read", client, notificationsv1connect.NotificationServiceClient.MarkAllInboxRead,
			clikit.Annotate(clikit.Annotations{Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("delete", "Delete an inbox item", client, notificationsv1connect.NotificationServiceClient.DeleteInboxItem,
			clikit.Args("item_id"),
			clikit.Annotate(clikit.Annotations{Destructive: true, Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("prefs", "Show notification preferences", client, notificationsv1connect.NotificationServiceClient.GetPreferences, readOnlyAuth),
		clikit.Unary("prefs-set", "Update notification preferences", client, notificationsv1connect.NotificationServiceClient.UpdatePreferences,
			clikit.Aliases("set-prefs"),
			clikit.Annotate(clikit.Annotations{Idempotent: true, RequiresAuth: true}),
		),
		clikit.Unary("prefs-reset", "Reset notification preference overrides", client, notificationsv1connect.NotificationServiceClient.ResetPreferences,
			clikit.Aliases("reset-prefs"),
			clikit.OptionalArgs("category"),
			clikit.Annotate(clikit.Annotations{Destructive: true, Idempotent: true, RequiresAuth: true}),
		),
	)
	return cmd
}
