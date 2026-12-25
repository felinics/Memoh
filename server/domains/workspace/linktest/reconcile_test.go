package linktest_test

import (
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
)

func TestOnlyUnreportedTerminalsOfEarlierRunsAreLost(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	other := srv.NewWorkspace(t)
	connectDaemon(t, srv, srv.Workspace)
	connectDaemon(t, srv, other)
	create := func() domain.TerminalID { return createTerminal(t, srv, srv.WorkspaceID).ID }
	gone, live, pending, quarantined, unsent, unresolved := create(), create(), create(), create(), create(), create()
	foreign := createTerminal(t, srv, other.WorkspaceID).ID
	srv.SetSpawnSent(t, unsent, false)
	srv.MarkUnresolved(t, unresolved)

	p, boot := newRun(t, srv, "second")
	p.sendHello(t, &linkv1.Hello{
		StartSequence: boot, Complete: true, LiveTerminalIds: []string{live.String()},
		PendingEvents:     []*linkv1.PendingEvent{{EventId: "pending", TerminalId: pending.String()}},
		QuarantinedEvents: []*linkv1.PendingEvent{{EventId: "quarantined", TerminalId: quarantined.String()}},
	})
	requireEventually(t, "the unreported terminal to be lost", func() bool { return resultOf(t, srv, gone) == domain.ResultLost })
	current := createTerminal(t, srv, srv.WorkspaceID).ID
	for name, id := range map[string]domain.TerminalID{
		"live": live, "pending": pending, "quarantined": quarantined, "never sent": unsent, "unresolved": unresolved, "another Workspace's": foreign, "current run's": current,
	} {
		if got := resultOf(t, srv, id); got != "" {
			t.Errorf("the %s terminal has the result %q", name, got)
		}
	}
	if srv.Events.Len() != 1 {
		t.Fatalf("published events = %d, want 1", srv.Events.Len())
	}
}

// An abandoned dial may be accepted late and never send its Hello.
func TestHandshakeWithoutHelloDoesNotStopTheReconciliationOfTheRoute(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectDaemon(t, srv, srv.Workspace)
	killed, gone := createTerminal(t, srv, srv.WorkspaceID).ID, createTerminal(t, srv, srv.WorkspaceID).ID
	srv.Restart(t)
	kill(t, srv, killed)
	kills := make(chan string, 4)
	p, boot := newRunAnswering(t, srv, "second", recordKills(kills))
	abandoned := open(t, srv, srv.Workspace)
	abandoned.handshake(t, srv.WorkspaceID, "second")
	if abandoned.next(t).GetWelcome() == nil {
		t.Fatal("the abandoned connection got no Welcome")
	}
	p.sendHello(t, &linkv1.Hello{StartSequence: boot, Complete: true, LiveTerminalIds: []string{killed.String()}})
	requireKill(t, kills, killed)
	if got := resultOf(t, srv, gone); got != domain.ResultLost {
		t.Fatalf("result = %q, want %q", got, domain.ResultLost)
	}
}

func TestIncompleteSnapshotLosesNothing(t *testing.T) {
	t.Parallel()
	for name, hello := range map[string]*linkv1.Hello{
		"not declared complete": {},
		"unreadable live ID":    {Complete: true, LiveTerminalIds: []string{"not-a-terminal"}},
		"unreadable event":      {Complete: true, PendingEvents: []*linkv1.PendingEvent{{EventId: "e", TerminalId: "?"}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			connectDaemon(t, srv, srv.Workspace)
			gone, killed := createTerminal(t, srv, srv.WorkspaceID).ID, createTerminal(t, srv, srv.WorkspaceID).ID
			srv.Restart(t)
			kill(t, srv, killed)
			kills := make(chan string, 4)
			p, boot := newRunAnswering(t, srv, "second", recordKills(kills))
			hello.StartSequence = boot
			p.sendHello(t, hello)
			// The kill is sent after the snapshot was evaluated.
			requireKill(t, kills, killed)
			if got := resultOf(t, srv, gone); got != "" {
				t.Fatalf("result = %q, want none", got)
			}
		})
	}
}

func TestDaemonIsToldAboutKillsAndResultsItMissed(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectDaemon(t, srv, srv.Workspace)
	killed, finished, running := createTerminal(t, srv, srv.WorkspaceID).ID, createTerminal(t, srv, srv.WorkspaceID).ID, createTerminal(t, srv, srv.WorkspaceID).ID
	srv.Restart(t)
	kill(t, srv, killed)
	srv.Finish(t, finished, domain.ResultLost)

	kills := make(chan string, 4)
	p, boot := newRunAnswering(t, srv, "instance", recordKills(kills))
	p.sendHello(t, &linkv1.Hello{StartSequence: boot, Complete: true, LiveTerminalIds: []string{finished.String(), running.String()}})
	requireKill(t, kills, killed, finished)
	select {
	case id := <-kills:
		t.Fatalf("the daemon was also asked to kill %s", id)
	case <-time.After(200 * time.Millisecond):
	}
}

// newRun performs the handshake of a daemon instance and returns its start
// sequence. The caller sends the Hello.
func newRun(t *testing.T, srv *linktest.Server, instanceID string) (*peer, uint64) {
	t.Helper()
	return newRunAnswering(t, srv, instanceID, nil)
}

func newRunAnswering(t *testing.T, srv *linktest.Server, instanceID string, answer func(*linkv1.Command) (linkv1.ReplyStatus, bool)) (*peer, uint64) {
	t.Helper()
	p := open(t, srv, srv.Workspace)
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, instanceID)
	return p, p.next(t).GetWelcome().GetStartSequence()
}

func (p *peer) sendHello(t *testing.T, hello *linkv1.Hello) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: hello}})
}

func recordKills(kills chan<- string) func(*linkv1.Command) (linkv1.ReplyStatus, bool) {
	return func(command *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if command.GetKind() == linkv1.CommandKind_COMMAND_KIND_KILL {
			kills <- command.GetTerminalId()
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
}

func requireKill(t *testing.T, kills <-chan string, want ...domain.TerminalID) {
	t.Helper()
	left := make(map[string]bool, len(want))
	for _, id := range want {
		left[id.String()] = true
	}
	for len(left) > 0 {
		select {
		case id := <-kills:
			if !left[id] {
				t.Fatalf("the daemon was asked to kill %s, want one of %v", id, left)
			}
			delete(left, id)
		case <-time.After(waitTimeout):
			t.Fatalf("the daemon was not told about %v", left)
		}
	}
}

func kill(t *testing.T, srv *linktest.Server, id domain.TerminalID) {
	t.Helper()
	if _, err := srv.API.KillProcess(t.Context(), getTerminal(t, srv, id)); err != nil {
		t.Fatalf("KillTerminal: %v", err)
	}
}

func resultOf(t *testing.T, srv *linktest.Server, id domain.TerminalID) domain.Result {
	t.Helper()
	if result := getTerminal(t, srv, id).Result; result != nil {
		return result.Result
	}
	return ""
}

func requireEventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPendingResultSurvivesDisconnectAndEmptySnapshot(t *testing.T) {
	t.Parallel()
	for _, complete := range []bool{true, false} {
		name := "incomplete"
		if complete {
			name = "complete"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			other := srv.NewWorkspace(t)
			connectDaemon(t, srv, srv.Workspace)
			connectDaemon(t, srv, other)
			pending := createTerminal(t, srv, srv.WorkspaceID).ID
			sibling := createTerminal(t, srv, srv.WorkspaceID).ID
			foreign := createTerminal(t, srv, other.WorkspaceID).ID
			srv.Restart(t)
			a, boot := newRun(t, srv, "instance")
			hello := &linkv1.Hello{StartSequence: boot, Complete: complete}
			for _, id := range []domain.TerminalID{pending, foreign, domain.NewTerminalID()} {
				event := exitEvent(id)
				hello.PendingEvents = append(hello.PendingEvents, &linkv1.PendingEvent{EventId: event.GetEventId(), TerminalId: event.GetTerminalId()})
			}
			a.sendHello(t, hello)
			// A heartbeat response proves that the Hello committed. No event payload
			// has been sent and the server must not acknowledge any reported ID.
			a.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
			if msg := a.next(t); msg.GetHeartbeat() == nil {
				t.Fatalf("unexpected response to pending IDs: %v", msg)
			}
			srv.Restart(t)
			if srv.Events.Len() != 0 || getTerminal(t, srv, foreign).UnresolvedReported {
				t.Fatal("pending IDs published a result or marked another Workspace")
			}
			b, nextBoot := newRun(t, srv, "empty-directory")
			b.sendHello(t, &linkv1.Hello{StartSequence: nextBoot, Complete: true})
			// The sibling changes in the same reconciliation transaction.
			requireEventually(t, "the empty snapshot to be reconciled", func() bool { return resultOf(t, srv, sibling) == domain.ResultLost })
			if got := getTerminal(t, srv, pending); got.Result != nil || !got.UnresolvedReported || srv.Events.Len() != 1 {
				t.Fatalf("pending result after reconnect = %+v, recorded = %t, publications = %d", got.Result, got.UnresolvedReported, srv.Events.Len())
			}
			for range 2 {
				b.sendExit(t, pending)
				b.requireEventAck(t, pending)
			}
			if got := resultOf(t, srv, pending); got != domain.ResultExit || srv.Events.Len() != 2 {
				t.Fatalf("result = %s, publications = %d, want one exit after the sibling", got, srv.Events.Len())
			}
		})
	}
}

func TestDelayedHelloCannotRegisterPendingResults(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectDaemon(t, srv, srv.Workspace)
	id := createTerminal(t, srv, srv.WorkspaceID).ID
	delayed, boot := newRun(t, srv, "instance")
	current, currentBoot := newRun(t, srv, "instance")
	current.hello(t, currentBoot)
	current.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	if current.next(t).GetHeartbeat() == nil {
		t.Fatal("latest Hello was not processed")
	}
	delayed.sendHello(t, &linkv1.Hello{StartSequence: boot, PendingEvents: []*linkv1.PendingEvent{{EventId: "delayed", TerminalId: id.String()}}})
	_ = delayed.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetEventAck() != nil })
	if got := getTerminal(t, srv, id); got.UnresolvedReported || got.Result != nil {
		t.Fatal("delayed Hello changed the terminal")
	}
}
