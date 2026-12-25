package integration_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestUnconfirmedInteractiveSpawnIsNotRetriedWhenIdle(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)

	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.supportsPTY = true
	id := domain.NewTerminalID()
	var sends atomic.Int32
	p.answer = func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if cmd.GetKind() != linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY || cmd.GetTerminalId() != id.String() || cmd.GetPtySize().GetRows() != 24 || cmd.GetPtySize().GetCols() != 80 {
			t.Error("unexpected command or dimensions")
		}
		sends.Add(1)
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
	p.handshake(t, srv.WorkspaceID, "interactive")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForLinkRoute(t, srv, srv.WorkspaceID)
	var sent atomic.Bool
	srv.InterceptSpawn(func(send func() error) error {
		first := !sent.Swap(true)
		if err := send(); err != nil {
			return err
		}
		if first {
			return context.DeadlineExceeded
		}
		return nil
	})
	_, err := srv.API.Launch(srv.Manager(t.Context()), process.LaunchInput{
		TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id,
		Argv: []string{"sh"}, PTY: domain.PTYSize{Rows: 24, Cols: 80},
	})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)

	time.Sleep(350 * time.Millisecond)
	if !linkGetTerminal(t, srv, id).SpawnMayHaveBeenSent || sends.Load() != 1 {
		t.Fatalf("unconfirmed PTY was repeated or confirmed: %d", sends.Load())
	}
	p.sendExit(t, id)
	p.requireEventAck(t, id)
	if got := linkGetTerminal(t, srv, id); got.Result == nil || got.Result.Result != domain.ResultExit {
		t.Fatal("final event did not remain independent of the missing start reply")
	}
}

func TestViewerValidatesInitialSizeAndBindsCaller(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.supportsPTY = true
	updates := make(chan *linkv1.ViewerUpdate, 4)
	p.answer = func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if cmd.GetViewer() != nil {
			updates <- cmd.GetViewer()
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
	p.viewerReply = func(cmd *linkv1.Command) *linkv1.ViewerDelta {
		return &linkv1.ViewerDelta{Seq: cmd.GetAfterSeq() + 1, Size: &linkv1.PtySize{Rows: 33, Cols: 80}}
	}
	p.handshake(t, srv.WorkspaceID, "interactive")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForLinkRoute(t, srv, srv.WorkspaceID)
	id := domain.NewTerminalID()
	record, err := srv.API.Launch(srv.Manager(t.Context()), process.LaunchInput{
		TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id,
		Argv: []string{"sh"}, PTY: domain.PTYSize{Rows: 24, Cols: 80},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.API.ReadProcessViewer(srv.Manager(t.Context()), record, 0)
	_ = apperrtest.RequireCode(t, err, public.CodeDaemonFailed)
	frame, err := srv.API.ReadProcessViewer(srv.Manager(t.Context()), record, 1)
	if err != nil || frame.Size.Rows != 33 || frame.Seq != 2 {
		t.Fatalf("later resize: %+v %v", frame, err)
	}
	update := process.UpdateViewerInput{
		TenantID: srv.TenantID, TerminalID: id, PrincipalID: uuid.NewV7(), ViewerID: uuid.NewV7(),
		Session: 1, Seq: 1, Size: domain.PTYSize{Rows: 33, Cols: 80},
	}
	if err = srv.API.UpdateProcessViewer(t.Context(), record, update); err != nil {
		t.Fatal(err)
	}
	update.PrincipalID = uuid.NewV7()
	if err = srv.API.UpdateProcessViewer(t.Context(), record, update); err != nil {
		t.Fatal(err)
	}
	first, second := <-updates, <-updates
	if first.GetViewerId() == second.GetViewerId() {
		t.Fatal("two principals controlled the same viewer")
	}
}
