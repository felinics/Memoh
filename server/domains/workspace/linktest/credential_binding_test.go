package linktest_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestOfflineAttachPinsTheOriginalCredentialEvenOnTheSameBoot(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), srv.TenantID, public.PermRead, public.PermExecute, public.PermTeam))
	connectAnswering(t, srv, "same-run", nil)
	record := launchPTY(t, srv)
	srv.Restart(t)
	ws, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	cmd := ws.Command("true")
	attached, err := ws.Attach(ctx, record.Ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer attached.Detach()
	if err = srv.Revoke(ctx); err != nil {
		t.Fatal(err)
	}
	srv.Workspace = srv.IssueCredential(t, srv.WorkspaceID)
	var leaked atomic.Int32
	connectAnswering(t, srv, "same-run", func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if cmd.GetKind() != linkv1.CommandKind_COMMAND_KIND_KILL {
			leaked.Add(1)
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	})
	boot, err := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
	if err != nil || boot.Sequence != record.BootSequence || boot.CredentialID != srv.CredentialID {
		t.Fatalf("replacement boot: %+v, %v", boot, err)
	}
	if _, err = cmd.Spawn(ctx); !errors.Is(err, public.ErrWorkspaceRestarted) {
		t.Errorf("old view followed a new credential: %v", err)
	}
	if err = attached.SendInput(ctx, []byte("private")); !errors.Is(err, public.ErrAccessRevoked) {
		t.Errorf("attached process after revocation: %v", err)
	}
	// An input retry already has the pre-revocation record. Its last route
	// check must still reject a replacement just before writing the bytes.
	if outcome, e := srv.API.SendPTYInput(ctx, record, uuid.NewV7(), []byte("private")); e != nil || outcome != domain.WriteUnknown {
		t.Errorf("stale attempt: %q %v", outcome, e)
	}
	if leaked.Load() != 0 {
		t.Fatalf("%d stale commands reached the replacement credential", leaked.Load())
	}
	fresh, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := fresh.Command("true").Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Detach()
	if leaked.Load() != 1 {
		t.Fatal("fresh view could not use the replacement credential")
	}
}

func TestOutputAfterRemoteRevocationKeepsTheOriginalPrefix(t *testing.T) {
	for _, name := range []string{"running", "finished"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			p := connectDaemon(t, srv, srv.Workspace)
			record := createTerminal(t, srv, srv.WorkspaceID)
			p.sendOutput(t, record.ID, "first")
			if ack := p.next(t).GetOutputAck(); !ack.GetAccepted() || ack.GetLength() != 5 {
				t.Fatalf("initial output: %v", ack)
			}
			if name == "finished" {
				event := exitEvent(record.ID)
				event.StdoutOffset, event.StderrOffset = new(int64(9)), new(int64)
				p.sendEvent(t, event)
				p.requireEventAck(t, record.ID)
			}
			// The other holder commits before this chunk, without a wakeup.
			srv.RevokeElsewhere(t)
			p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Output{Output: &linkv1.OutputChunk{
				TerminalId: record.ID.String(), Channel: linkv1.Channel_CHANNEL_STDOUT, Offset: 5, Data: []byte("late"), RequestId: 41,
			}}})
			p.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE)
			if got := srv.Output.Read(t.Context(), record, domain.ChannelStdout, 0, 9); string(got) != "first" {
				t.Fatalf("cached output after revocation: %q", got)
			}
			got := getTerminal(t, srv, record.ID)
			if name == "finished" {
				if got.Result == nil || got.Result.Result != domain.ResultExit || got.Result.StdoutOffset == nil || *got.Result.StdoutOffset != 9 || got.AccessRevokedAt != nil {
					t.Fatal("revocation changed the stored exit")
				}
			} else if got.Result != nil || got.AccessRevokedAt == nil || !got.KillRequested {
				t.Fatal("expected interrupted access without an exit")
			}
		})
	}
}

func TestReplacementCredentialCannotSupplyOriginalHistory(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	first := connectDaemon(t, srv, srv.Workspace)
	record := createTerminal(t, srv, srv.WorkspaceID)
	first.sendExit(t, record.ID)
	first.requireEventAck(t, record.ID)
	first.sendExit(t, record.ID)
	first.requireEventAck(t, record.ID)
	revoke(t, srv, srv.Workspace)
	next := connectDaemon(t, srv, srv.IssueCredential(t, srv.WorkspaceID))
	next.sendExit(t, record.ID)
	if answer := next.next(t); answer.GetEventReject().GetReason() != linkv1.EventRejectReason_EVENT_REJECT_REASON_RESULT_CONFLICT {
		t.Errorf("acknowledged another credential's event: %v", answer)
	}
	next.sendOutput(t, record.ID, "unrelated")
	if answer := next.next(t); answer.GetOutputReject().GetReason() != linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE {
		t.Errorf("accepted another credential's output: %v", answer)
	}
	if got := srv.Output.Read(t.Context(), record, domain.ChannelStdout, 0, 9); len(got) != 0 {
		t.Errorf("cached untrusted bytes %q", got)
	}
}
