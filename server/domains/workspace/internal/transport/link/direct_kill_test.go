package link

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
)

func TestDirectKillSendsOnceWithoutRetryingOrClosing(t *testing.T) {
	t.Parallel()
	for _, status := range []linkv1.ReplyStatus{linkv1.ReplyStatus_REPLY_STATUS_OK, linkv1.ReplyStatus_REPLY_STATUS_ERROR} {
		t.Run(status.String(), func(t *testing.T) {
			withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
				t.Helper()
				d := daemon.NewClient(c.service.registry)
				req := process.KillRequest{
					TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID, CredentialID: c.entry.CredentialID,
					ExecutionID: domain.NewExecutionID(), BootSequence: c.entry.Assignment.StartSequence,
				}
				cmd, err := answerCommand(t, c, commands, statusReply(status), func() error { return d.Kill(t.Context(), req) })
				if cmd.GetKill() == nil || cmd.GetExecutionId() != req.ExecutionID.String() || cmd.GetStartSequence() != req.BootSequence || len(commands) != 0 {
					t.Fatal("expected one stop request on the original run")
				}
				failed := status == linkv1.ReplyStatus_REPLY_STATUS_ERROR
				if (err != nil) != failed || c.Closed() {
					t.Fatalf("kill: err=%v closed=%t", err, c.Closed())
				}
			})
		})
	}
}

func TestDirectKillTimeoutDoesNotRetryOrClose(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		id := domain.NewExecutionID()
		done := make(chan error, 1)
		go func() { done <- c.Kill(ctx, id, c.entry.Assignment.StartSequence) }()
		synctest.Wait()
		if len(commands) != 1 || (<-commands).GetExecutionId() != id.String() || c.Closed() {
			t.Fatal("expected a single pending kill before the reply deadline")
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) || c.Closed() || len(commands) != 0 {
			t.Fatalf("lost kill reply: err=%v closed=%t replays=%d", err, c.Closed(), len(commands))
		}
	})
}
