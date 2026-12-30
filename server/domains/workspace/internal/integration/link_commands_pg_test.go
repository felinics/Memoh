package integration_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

func TestWriteReachesTheDaemonWithItsBoundBoot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status     linkv1.ReplyStatus
		disconnect bool
		wantErr    error
	}{
		"applied":                   {status: linkv1.ReplyStatus_REPLY_STATUS_OK, wantErr: nil},
		"not applied":               {status: linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED, wantErr: io.ErrClosedPipe},
		"unknown":                   {status: linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME, wantErr: public.ErrOutcomeUnknown},
		"earlier run":               {status: linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT, wantErr: public.ErrOutcomeUnknown},
		"internal error":            {status: linkv1.ReplyStatus_REPLY_STATUS_ERROR, wantErr: public.ErrOutcomeUnknown},
		"disconnected before reply": {disconnect: true, wantErr: public.ErrOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			writes := make(chan *linkv1.Command, 8)
			connectLinkAnswering(t, srv, "instance", func(command *linkv1.Command) *linkv1.CommandReply {
				if command.GetWriteStdin() == nil {
					return linkDefaultReply(command)
				}
				writes <- command
				if tc.disconnect {
					return nil
				}
				return linkStatusReply(tc.status)
			})
			ctx, execution := linkLaunchPTY(t, srv)
			key := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: execution.ID}
			err := srv.API.SendInput(ctx, key, []byte("yes\n"), false)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("SendInput = %v, want nil", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("SendInput = %v, want %v", err, tc.wantErr)
			}
			if len(writes) != 1 {
				t.Fatalf("%s: got %d attempts, want 1", name, len(writes))
			}
			got := <-writes
			write := got.GetWriteStdin()
			if string(write.GetData()) != "yes\n" || write.GetWriteId() == "" ||
				got.GetStartSequence() != execution.BootSequence || got.GetExecutionId() != execution.ID.String() {
				t.Fatal("write identity, data or target changed")
			}
		})
	}
}

func TestWriteWhileOfflineOrToALaterRunIsRejected(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkAnswering(t, srv, "instance", nil)
	ctx, execution := linkLaunchPTY(t, srv)
	key := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: execution.ID}
	srv.Restart(t)
	if err := srv.API.SendInput(ctx, key, []byte("yes\n"), false); !errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatalf("offline SendInput = %v, want ErrWorkspaceOffline", err)
	}
	connectLinkAnswering(t, srv, "restarted", func(command *linkv1.Command) *linkv1.CommandReply {
		if command.GetWriteStdin() != nil {
			t.Error("input was sent to a run the execution is not bound to")
		}
		return linkDefaultReply(command)
	})
	if err := srv.API.SendInput(ctx, key, []byte("yes\n"), false); !errors.Is(err, public.ErrWorkspaceRestarted) {
		t.Fatalf("SendInput after restart = %v, want ErrWorkspaceRestarted", err)
	}
}

func TestFailedOutputReadDoesNotExposeDaemonText(t *testing.T) {
	const text = "sensitive-command-argument"
	for name, reply := range map[string]*linkv1.CommandReply{
		"daemon error":   linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_ERROR),
		"missing result": {},
		"unspecified":    linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_UNSPECIFIED),
		"unknown":        linkStatusReply(linkv1.ReplyStatus(999)),
		"bare OK":        linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_OK),
		"oversized data": linkOutputReply([]byte(text), 0, false),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := readLinkOutput(t, 0, reply)
			if err == nil || strings.Contains(err.Error(), text) || len(got.Data) != 0 {
				t.Fatalf("expected a sanitized read failure, got %d bytes, %v", len(got.Data), err)
			}
		})
	}
}

func TestExplicitEmptyOutputAndGapPreserveOffset(t *testing.T) {
	t.Parallel()
	got, err := readLinkOutput(t, 7, linkOutputReply([]byte{}, 7, false))
	if err != nil || len(got.Data) != 0 || got.Offset != 7 || got.NextOffset != 7 || got.EOF {
		t.Fatalf("empty read: %+v, %v", got, err)
	}
	gap, err := readLinkOutput(t, 3, linkOutputReply([]byte("tail"), 9, true))
	if err != nil || string(gap.Data) != "tail" || gap.Offset != 9 || gap.NextOffset != 13 || !gap.EOF {
		t.Fatalf("gap read: %+v, %v", gap, err)
	}
}

func readLinkOutput(t *testing.T, offset int64, reply *linkv1.CommandReply) (domain.OutputChunk, error) {
	t.Helper()
	srv := newLinkServer(t)
	var reads atomic.Int32
	connectLinkAnswering(t, srv, "run", func(cmd *linkv1.Command) *linkv1.CommandReply {
		if read := cmd.GetReadOutput(); read != nil {
			reads.Add(1)
			if read.GetOffset() != offset || read.GetLimit() != 20 {
				t.Errorf("read = %v, want offset %d with limit 20", read, offset)
			}
			return reply
		}
		return linkDefaultReply(cmd)
	})
	execution := linkLaunchExecution(t, srv, srv.WorkspaceID)
	got, err := srv.Daemon.ReadOutput(t.Context(), process.ReadOutputRequest{
		CredentialID: execution.CredentialID, TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID,
		ExecutionID: execution.ID, BootSequence: execution.BootSequence, Offset: offset, Limit: 20,
	})
	if n := reads.Load(); n != 1 {
		t.Fatalf("got %d output reads, want one: %v", n, err)
	}
	return got, err
}

func linkLaunchPTY(t *testing.T, srv *linkServer) (context.Context, domain.Execution) {
	t.Helper()
	ctx := srv.Member(t.Context())
	record, err := srv.API.Launch(ctx, process.LaunchInput{
		ExecutionID: domain.NewExecutionID(), TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID,
		Script: "sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, record
}
