//go:build linux || darwin

package connect_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestPipeInputSurvivesUnconfirmedStartAndClosesAtTheProcess(t *testing.T) {
	t.Parallel()
	for _, dropStartReply := range []bool{false, true} {
		name := "initial"
		if dropStartReply {
			name = "start reply lost"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newTestLinkServer(t)
			dialer := &dropReply{Dialer: srv.NewDialer(), server: srv}
			stop := runWithDialer(t, srv.testWorkspace, t.TempDir(), dialer)
			defer stop()
			srv.AwaitRoute(t, srv.WorkspaceID)

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			id := "trm_" + uuid.NewV7().String()
			cmd := &linkv1.Command{
				Kind:       linkv1.CommandKind_COMMAND_KIND_SPAWN,
				TerminalId: id,
				Argv:       []string{"sh", "-c", `cat; printf '|eof'`},
				Stdin:      true,
			}
			if dropStartReply {
				dialer.armed.Store(true)
				if _, err := srv.CallCommand(ctx, srv.WorkspaceID, cmd); err == nil || dialer.armed.Load() {
					t.Fatalf("expected dropped spawn reply, got err=%v", err)
				}
				srv.SetOffline(false)
				srv.AwaitRoute(t, srv.WorkspaceID)
			} else {
				reply, err := srv.CallCommand(ctx, srv.WorkspaceID, cmd)
				if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
					t.Fatalf("spawn = (%v, %v)", reply, err)
				}
			}

			const input = "hello\x00world\n"
			writeReply, err := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
				Kind:       linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN,
				TerminalId: id,
				WriteId:    uuid.NewV7().String(),
				Data:       []byte(input),
			})
			if err != nil || writeReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
				t.Fatalf("write stdin = (%v, %v)", writeReply, err)
			}

			for range 2 {
				closeReply, closeErr := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
					Kind:       linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN,
					TerminalId: id,
				})
				if closeErr != nil || closeReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
					t.Fatalf("close stdin = (%v, %v)", closeReply, closeErr)
				}
			}

			lateReply, err := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
				Kind:       linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN,
				TerminalId: id,
				WriteId:    uuid.NewV7().String(),
				Data:       []byte("late"),
			})
			if err != nil || lateReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED {
				t.Fatalf("write after close = (%v, %v), want NOT_APPLIED", lateReply, err)
			}

			ev := srv.WaitResult(t, id)
			if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 0 {
				t.Fatalf("exit = %+v", ev)
			}
			var got strings.Builder
			var offset int64
			for {
				readReply, readErr := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
					Kind:       linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
					TerminalId: id,
					Channel:    linkv1.Channel_CHANNEL_STDOUT,
					Offset:     offset,
					Limit:      1024,
				})
				if readErr != nil || readReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
					t.Fatalf("read output = (%v, %v)", readReply, readErr)
				}
				if len(readReply.GetOutput()) == 0 {
					break
				}
				got.Write(readReply.GetOutput())
				offset += int64(len(readReply.GetOutput()))
			}
			if got.String() != input+"|eof" || dialer.spawns.Load() != 1 {
				t.Fatalf("output %q, spawns %d", got.String(), dialer.spawns.Load())
			}
		})
	}
}
