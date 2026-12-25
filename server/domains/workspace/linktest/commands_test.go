package linktest_test

import (
	"strings"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestWriteReachesTheDaemonWithItsIDAndBoundBoot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status linkv1.ReplyStatus
		want   domain.WriteOutcome
	}{
		"applied":        {linkv1.ReplyStatus_REPLY_STATUS_OK, domain.WriteOK},
		"not applied":    {linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED, domain.WriteFailed},
		"unknown":        {linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME, domain.WriteUnknown},
		"earlier run":    {linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT, domain.WriteUnknown},
		"internal error": {linkv1.ReplyStatus_REPLY_STATUS_ERROR, domain.WriteUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			writes := make(chan *linkv1.Command, 8)
			connectAnswering(t, srv, "instance", func(command *linkv1.Command) (linkv1.ReplyStatus, bool) {
				if command.GetKind() != linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN {
					return linkv1.ReplyStatus_REPLY_STATUS_OK, true
				}
				writes <- command
				return tc.status, true
			})
			terminal := launchPTY(t, srv)
			id := uuid.NewV7()
			if got, err := write(t, srv, terminal, id); err != nil || got != tc.want {
				t.Fatalf("WriteStdin = (%q, %v), want %q", got, err, tc.want)
			}
			got := <-writes
			if got.GetWriteId() != id.String() || string(got.GetData()) != "yes\n" || got.GetStartSequence() != terminal.BootSequence || got.GetTerminalId() != terminal.ID.String() {
				t.Fatalf("command = %+v", got)
			}
		})
	}
}

func TestWriteWhoseConnectionEndsWithoutAReplyIsUnknown(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectAnswering(t, srv, "instance", func(command *linkv1.Command) (linkv1.ReplyStatus, bool) {
		return linkv1.ReplyStatus_REPLY_STATUS_OK, command.GetKind() != linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN
	})
	terminal := launchPTY(t, srv)
	if got, err := write(t, srv, terminal, uuid.NewV7()); err != nil || got != domain.WriteUnknown {
		t.Fatalf("WriteStdin = (%q, %v), want unknown", got, err)
	}
}

func TestWriteWhileOfflineIsAnErrorAndToALaterRunIsUnknown(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectAnswering(t, srv, "instance", nil)
	terminal := launchPTY(t, srv)
	srv.Restart(t)
	_, err := write(t, srv, terminal, uuid.NewV7())
	_ = apperrtest.RequireCode(t, err, public.CodeDaemonFailed)
	connectAnswering(t, srv, "restarted", func(command *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if command.GetKind() == linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN {
			t.Error("input was sent to a run the terminal is not bound to")
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	})
	if got, err := write(t, srv, terminal, uuid.NewV7()); err != nil || got != domain.WriteUnknown {
		t.Fatalf("WriteStdin = (%q, %v), want unknown", got, err)
	}
}

// connectAnswering connects a daemon run that answers commands with answer.
func connectAnswering(t *testing.T, srv *linktest.Server, instanceID string, answer func(*linkv1.Command) (linkv1.ReplyStatus, bool)) {
	t.Helper()
	p := open(t, srv, srv.Workspace)
	p.supportsPTY = true
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, instanceID)
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)
}

func write(t *testing.T, srv *linktest.Server, terminal domain.Terminal, writeID uuid.UUID) (domain.WriteOutcome, error) {
	t.Helper()
	return srv.API.SendPTYInput(t.Context(), terminal, writeID, []byte("yes\n"))
}

func TestFailedOutputReadDoesNotExposeDaemonText(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := open(t, srv, srv.Workspace)
	p.failureMessage = "sensitive-command-argument"
	p.answer = func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT {
			return linkv1.ReplyStatus_REPLY_STATUS_ERROR, true
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
	p.handshake(t, srv.WorkspaceID, "run")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)
	trm := createTerminal(t, srv, srv.WorkspaceID)
	_, err := srv.Daemon.ReadOutput(t.Context(), process.ReadOutputRequest{CredentialID: trm.CredentialID, TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: trm.ID, Channel: domain.ChannelStdout, Limit: 20})
	if err == nil || strings.Contains(err.Error(), p.failureMessage) {
		t.Fatalf("expected a sanitized read failure, got %v", err)
	}
}

func launchPTY(t *testing.T, srv *linktest.Server) domain.Terminal {
	t.Helper()
	record, err := srv.API.Launch(srv.Manager(t.Context()), domain.LaunchInput{TerminalID: domain.NewTerminalID(), TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, Argv: []string{"sh"}, PTY: domain.PTYSize{Rows: 24, Cols: 80}})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestRevokedCredentialCannotExtendFinishedOutputOnBackfill(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := open(t, srv, srv.Workspace)
	p.failureMessage = "late"
	p.handshake(t, srv.WorkspaceID, "readback")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)
	record := createTerminal(t, srv, srv.WorkspaceID)
	p.sendOutput(t, record.ID, "first")
	if ack := p.next(t).GetOutputAck(); !ack.GetAccepted() || ack.GetLength() != 5 {
		t.Fatal(ack)
	}
	e := exitEvent(record.ID)
	e.StdoutOffset, e.StderrOffset = new(int64(9)), new(int64)
	p.sendEvent(t, e)
	p.requireEventAck(t, record.ID)
	srv.RevokeElsewhere(t)
	req := process.ReadOutputRequest{CredentialID: record.CredentialID, TenantID: srv.TenantID, WorkspaceID: record.WorkspaceID, TerminalID: record.ID, Channel: domain.ChannelStdout, Limit: 5}
	cached, err := srv.Daemon.ReadOutput(t.Context(), req)
	if err != nil || string(cached.Data) != "first" {
		t.Fatal("lost authorized prefix", err)
	}
	req.Offset, req.Limit = 5, 4
	tail, err := srv.Daemon.ReadOutput(t.Context(), req)
	if err == nil || len(tail.Data) != 0 {
		t.Error("readback returned data from a revoked source")
	}
	if got := srv.Output.Read(t.Context(), record, domain.ChannelStdout, 0, 9); string(got) != "first" {
		t.Fatal("revoked readback extended prefix")
	}
}
