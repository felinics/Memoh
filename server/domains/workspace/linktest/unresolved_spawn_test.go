package linktest_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

// The daemon got the spawn but its reply did not reach the creator.
func unansweredSpawn(t *testing.T, srv *linktest.Server) domain.TerminalID {
	t.Helper()
	id := domain.NewTerminalID()
	_, err := srv.API.Launch(srv.Manager(t.Context()), domain.LaunchInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Argv: []string{"true"}})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	return id
}

func TestUndeliveredResultStopsSpawnOnSameRunReconnect(t *testing.T) {
	for _, name := range []string{"pending", "quarantined"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			connectDaemon(t, srv, srv.Workspace)
			srv.InterceptSpawn(func(send func() error) error {
				if err := send(); err != nil {
					return err
				}
				return errors.New("reply lost")
			})
			id := unansweredSpawn(t, srv)
			other := unansweredSpawn(t, srv)
			srv.Restart(t)
			var repeats atomic.Int32
			p, boot := newRunAnswering(t, srv, "instance", func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
				if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_SPAWN && cmd.GetTerminalId() == id.String() {
					repeats.Add(1)
				}
				return linkv1.ReplyStatus_REPLY_STATUS_OK, true
			})
			hello := &linkv1.Hello{StartSequence: boot}
			pending := &linkv1.PendingEvent{EventId: exitEvent(id).GetEventId(), TerminalId: id.String()}
			if name == "pending" {
				hello.PendingEvents = []*linkv1.PendingEvent{pending}
			} else {
				hello.QuarantinedEvents = []*linkv1.PendingEvent{pending}
			}
			p.sendHello(t, hello)
			waitForRoute(t, srv, srv.WorkspaceID)
			fresh := createTerminal(t, srv, srv.WorkspaceID)
			if !fresh.SpawnMayHaveBeenSent || !getTerminal(t, srv, other).SpawnMayHaveBeenSent || srv.SpawnCount(other) != 1 {
				t.Fatal("reconnect replayed old work or blocked a new command")
			}
			if repeats.Load() != 0 {
				t.Fatalf("the daemon got %d spawns despite reporting the result", repeats.Load())
			}
			requireRecoveredResult(t, srv, p, id)
		})
	}
}

func TestRejectedEventCannotRelaunchAProcess(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)

	p := connectDaemon(t, srv, srv.Workspace)
	id := createTerminal(t, srv, srv.WorkspaceID).ID
	invalid := exitEvent(id)
	invalid.StdoutOffset = new(int64(-1))
	p.sendEvent(t, invalid)
	p.requireEventReject(t, id, linkv1.EventRejectReason_EVENT_REJECT_REASON_INVALID_EVENT)
	// Simulate a lost confirmation only after rejection, so a concurrent
	// delivery cannot already have claimed the terminal before the report.
	srv.SetSpawnSent(t, id, true)
	time.Sleep(350 * time.Millisecond)
	other := createTerminal(t, srv, srv.WorkspaceID)
	if !other.SpawnMayHaveBeenSent || srv.SpawnCount(id) != 1 {
		t.Fatal("lost reply caused an extra send or blocked new work")
	}
	requireRecoveredResult(t, srv, p, id)
}

func requireRecoveredResult(t *testing.T, srv *linktest.Server, p *peer, id domain.TerminalID) {
	t.Helper()
	if got := getTerminal(t, srv, id); !got.SpawnMayHaveBeenSent || !got.UnresolvedReported || got.Result != nil || srv.Events.Len() != 0 {
		t.Fatalf("report changed the spawn or supplied a result: %+v", got)
	}
	for range 2 {
		p.sendExit(t, id)
		p.requireEventAck(t, id)
	}
	if got := getTerminal(t, srv, id); got.Result == nil || got.Result.Result != domain.ResultExit || got.FinalEventID != exitEvent(id).GetEventId() || srv.Events.Len() != 1 {
		t.Fatalf("recovered record = %+v, notifications = %d", got, srv.Events.Len())
	}
}
