package integration_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func unansweredLinkSpawn(t *testing.T, srv *linkServer) domain.TerminalID {
	t.Helper()
	id := domain.NewTerminalID()
	_, err := srv.API.Launch(srv.Manager(t.Context()), process.LaunchInput{
		TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Argv: []string{"true"},
	})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	return id
}

func TestUndeliveredResultStopsSpawnOnSameRunReconnect(t *testing.T) {
	for _, name := range []string{"pending", "quarantined"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			connectLinkDaemon(t, srv, srv.linkWorkspace)
			srv.InterceptSpawn(func(send func() error) error {
				if err := send(); err != nil {
					return err
				}
				return errors.New("reply lost")
			})
			id := unansweredLinkSpawn(t, srv)
			other := unansweredLinkSpawn(t, srv)
			srv.Restart(t)
			var repeats atomic.Int32
			p, boot := linkNewRunAnswering(t, srv, "instance", func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
				if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_SPAWN && cmd.GetTerminalId() == id.String() {
					repeats.Add(1)
				}
				return linkv1.ReplyStatus_REPLY_STATUS_OK, true
			})
			hello := &linkv1.Hello{StartSequence: boot}
			pending := &linkv1.PendingEvent{EventId: linkExitEvent(id).GetEventId(), TerminalId: id.String()}
			if name == "pending" {
				hello.PendingEvents = []*linkv1.PendingEvent{pending}
			} else {
				hello.QuarantinedEvents = []*linkv1.PendingEvent{pending}
			}
			p.sendHello(t, hello)
			waitForLinkRoute(t, srv, srv.WorkspaceID)
			fresh := linkCreateTerminal(t, srv, srv.WorkspaceID)
			if !fresh.SpawnMayHaveBeenSent || !linkGetTerminal(t, srv, other).SpawnMayHaveBeenSent || srv.SpawnCount(other) != 1 {
				t.Fatal("reconnect replayed old work or blocked a new command")
			}
			if repeats.Load() != 0 {
				t.Fatalf("the daemon got %d spawns despite reporting the result", repeats.Load())
			}
			requireRecoveredLinkResult(t, srv, p, id)
		})
	}
}

func TestRejectedEventCannotRelaunchAProcess(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)

	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	id := linkCreateTerminal(t, srv, srv.WorkspaceID).ID
	invalid := linkExitEvent(id)
	invalid.StdoutOffset = new(int64(-1))
	p.sendEvent(t, invalid)
	p.requireEventReject(t, id, linkv1.EventRejectReason_EVENT_REJECT_REASON_INVALID_EVENT)
	srv.SetSpawnSent(t, id, true)
	time.Sleep(350 * time.Millisecond)
	other := linkCreateTerminal(t, srv, srv.WorkspaceID)
	if !other.SpawnMayHaveBeenSent || srv.SpawnCount(id) != 1 {
		t.Fatal("lost reply caused an extra send or blocked new work")
	}
	requireRecoveredLinkResult(t, srv, p, id)
}

func requireRecoveredLinkResult(t *testing.T, srv *linkServer, p *linkPeer, id domain.TerminalID) {
	t.Helper()
	if got := linkGetTerminal(t, srv, id); !got.SpawnMayHaveBeenSent || !got.UnresolvedReported || got.Result != nil || srv.Events.Len() != 0 {
		t.Fatalf("report changed the spawn or supplied a result: %+v", got)
	}
	for range 2 {
		p.sendExit(t, id)
		p.requireEventAck(t, id)
	}
	if got := linkGetTerminal(t, srv, id); got.Result == nil || got.Result.Result != domain.ResultExit || got.FinalEventID != linkExitEvent(id).GetEventId() || srv.Events.Len() != 1 {
		t.Fatalf("recovered record = %+v, notifications = %d", got, srv.Events.Len())
	}
}
