// Package event exposes authenticated, read-only dynamic event waits.
package event

import (
	"context"
	"math"
	"time"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// NewCommand constructs the event group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := &clikit.Command{Name: "event", Short: "Observe session events"}
	cmd.Add(&clikit.Command{
		Name: "await", Short: "Wait for any named event or a timer",
		Flags: []clikit.FlagSpec{
			{Name: "event", Type: clikit.FlagStringList, ValueName: "EVENT_ID", Description: "Canonical event ID (repeatable)"},
			{Name: "agent", Type: clikit.FlagString, Description: "Owning conversation UUID for ask or terminal events"},
			{Name: "timeout", Type: clikit.FlagInt64, ValueName: "SEC", Description: "Positive seconds; required without --event"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			req := &v1.AwaitEventRequest{Events: inv.Strings("event"), ConversationId: inv.String("agent")}
			var deadline time.Time
			if inv.FlagSet("timeout") || len(req.GetEvents()) == 0 {
				sec := inv.Int64("timeout")
				if sec <= 0 || sec > math.MaxInt64/int64(time.Second) {
					return clikit.Usagef("provide a positive --timeout in seconds or an explicit --event")
				}
				deadline = time.Now().Add(time.Duration(sec) * time.Second)
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			watchCtx, stop := rt.WatchRevision(ctx, inv)
			defer stop()
			client := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn())
			for {
				if !deadline.IsZero() {
					req.TimeoutSeconds = new(max(int64(1), int64(math.Ceil(time.Until(deadline).Seconds()))))
				}
				res, err := client.AwaitEvent(watchCtx, req)
				if err != nil {
					return runtime.WatchContextError(watchCtx, err)
				}
				if res.GetStatus() == "pending" {
					if deadline.IsZero() || time.Now().Before(deadline) {
						continue
					}
					res = &v1.AwaitEventResponse{Status: "timeout"}
				}
				return inv.Print(clikit.Result{Data: res, View: clikit.Fields{
					{Key: "status", Value: res.GetStatus()}, {Key: "event_id", Value: res.GetEventId()},
				}})
			}
		},
	})
	return cmd
}
