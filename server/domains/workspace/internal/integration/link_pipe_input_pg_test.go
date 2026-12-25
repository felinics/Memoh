package integration_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestClosingInputRequiresTheBoundDaemonsConfirmation(t *testing.T) {
	for name, tc := range map[string]struct {
		reply linkv1.ReplyStatus
		want  error
	}{
		"confirmed":                 {linkv1.ReplyStatus_REPLY_STATUS_OK, nil},
		"disconnected before reply": {0, public.ErrOutcomeUnknown},
		"no pipe":                   {linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED, public.ErrUnsupported},
		"missing process":           {linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND, public.ErrProcessNotFound},
		"different run":             {linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT, public.ErrWorkspaceRestarted},
		"ambiguous failure":         {linkv1.ReplyStatus_REPLY_STATUS_ERROR, public.ErrOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			id := domain.NewTerminalID()
			var closes atomic.Int32
			connectLinkAnswering(t, srv, "pipes", func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
				if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN {
					if cmd.GetTerminalId() != id.String() || cmd.GetStartSequence() != 1 || len(cmd.GetData()) != 0 {
						t.Error("wrong target or bytes in close request")
					}
					closes.Add(1)
					return tc.reply, tc.reply != 0
				}
				return linkv1.ReplyStatus_REPLY_STATUS_OK, true
			})
			trm, err := srv.API.Launch(srv.Manager(t.Context()), process.LaunchInput{
				TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Argv: []string{"cat"}, Stdin: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			proc, err := srv.API.BindProcess(trm, nil, uuid.NewV7())
			if err != nil {
				t.Fatal(err)
			}
			defer proc.Detach()
			if err = proc.CloseStdin(t.Context()); !errors.Is(err, tc.want) || closes.Load() != 1 {
				t.Fatalf("close: %v, attempts %d", err, closes.Load())
			}
		})
	}
}
