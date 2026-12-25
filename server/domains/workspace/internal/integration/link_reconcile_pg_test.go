package integration_test

import (
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
)

func TestOnlyUnreportedTerminalsOfEarlierRunsAreLost(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	connectLinkDaemon(t, srv, other)
	create := func() domain.TerminalID { return linkCreateTerminal(t, srv, srv.WorkspaceID).ID }
	gone, live, pending, quarantined, unsent, unresolved := create(), create(), create(), create(), create(), create()
	foreign := linkCreateTerminal(t, srv, other.WorkspaceID).ID
	srv.SetSpawnSent(t, unsent, false)
	srv.MarkUnresolved(t, unresolved)

	p, boot := linkNewRun(t, srv, "second")
	p.sendHello(t, &linkv1.Hello{
		StartSequence: boot, Complete: true, LiveTerminalIds: []string{live.String()},
		PendingEvents:     []*linkv1.PendingEvent{{EventId: "pending", TerminalId: pending.String()}},
		QuarantinedEvents: []*linkv1.PendingEvent{{EventId: "quarantined", TerminalId: quarantined.String()}},
	})
	linkRequireEventually(t, "the unreported terminal to be lost", func() bool { return linkResultOf(t, srv, gone) == domain.ResultLost })
	current := linkCreateTerminal(t, srv, srv.WorkspaceID).ID
	for name, id := range map[string]domain.TerminalID{
		"live": live, "pending": pending, "quarantined": quarantined, "never sent": unsent, "unresolved": unresolved, "another Workspace's": foreign, "current run's": current,
	} {
		if got := linkResultOf(t, srv, id); got != "" {
			t.Errorf("the %s terminal has the result %q", name, got)
		}
	}
	if srv.Events.Len() != 1 {
		t.Fatalf("published events = %d, want 1", srv.Events.Len())
	}
}

func TestHandshakeWithoutHelloDoesNotStopTheReconciliationOfTheRoute(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	killed, gone := linkCreateTerminal(t, srv, srv.WorkspaceID).ID, linkCreateTerminal(t, srv, srv.WorkspaceID).ID
	srv.Restart(t)
	linkKill(t, srv, killed)
	kills := make(chan string, 4)
	p, boot := linkNewRunAnswering(t, srv, "second", linkRecordKills(kills))
	abandoned := openLinkPeer(t, srv, srv.linkWorkspace)
	abandoned.handshake(t, srv.WorkspaceID, "second")
	if abandoned.next(t).GetWelcome() == nil {
		t.Fatal("the abandoned connection got no Welcome")
	}
	p.sendHello(t, &linkv1.Hello{StartSequence: boot, Complete: true, LiveTerminalIds: []string{killed.String()}})
	linkRequireKill(t, kills, killed)
	if got := linkResultOf(t, srv, gone); got != domain.ResultLost {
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
			srv := newLinkServer(t)
			connectLinkDaemon(t, srv, srv.linkWorkspace)
			gone, killed := linkCreateTerminal(t, srv, srv.WorkspaceID).ID, linkCreateTerminal(t, srv, srv.WorkspaceID).ID
			srv.Restart(t)
			linkKill(t, srv, killed)
			kills := make(chan string, 4)
			p, boot := linkNewRunAnswering(t, srv, "second", linkRecordKills(kills))
			hello.StartSequence = boot
			p.sendHello(t, hello)
			linkRequireKill(t, kills, killed)
			if got := linkResultOf(t, srv, gone); got != "" {
				t.Fatalf("result = %q, want none", got)
			}
		})
	}
}

func TestDaemonIsToldAboutKillsAndResultsItMissed(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	killed, finished, running := linkCreateTerminal(t, srv, srv.WorkspaceID).ID, linkCreateTerminal(t, srv, srv.WorkspaceID).ID, linkCreateTerminal(t, srv, srv.WorkspaceID).ID
	srv.Restart(t)
	linkKill(t, srv, killed)
	srv.Finish(t, finished, domain.ResultLost)

	kills := make(chan string, 4)
	p, boot := linkNewRunAnswering(t, srv, "instance", linkRecordKills(kills))
	p.sendHello(t, &linkv1.Hello{StartSequence: boot, Complete: true, LiveTerminalIds: []string{finished.String(), running.String()}})
	linkRequireKill(t, kills, killed, finished)
	select {
	case id := <-kills:
		t.Fatalf("the daemon was also asked to kill %s", id)
	case <-time.After(200 * time.Millisecond):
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
			srv := newLinkServer(t)
			other := srv.NewWorkspace(t)
			connectLinkDaemon(t, srv, srv.linkWorkspace)
			connectLinkDaemon(t, srv, other)
			pending := linkCreateTerminal(t, srv, srv.WorkspaceID).ID
			sibling := linkCreateTerminal(t, srv, srv.WorkspaceID).ID
			foreign := linkCreateTerminal(t, srv, other.WorkspaceID).ID
			srv.Restart(t)
			a, boot := linkNewRun(t, srv, "instance")
			hello := &linkv1.Hello{StartSequence: boot, Complete: complete}
			for _, id := range []domain.TerminalID{pending, foreign, domain.NewTerminalID()} {
				event := linkExitEvent(id)
				hello.PendingEvents = append(hello.PendingEvents, &linkv1.PendingEvent{EventId: event.GetEventId(), TerminalId: event.GetTerminalId()})
			}
			a.sendHello(t, hello)
			a.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
			if msg := a.next(t); msg.GetHeartbeat() == nil {
				t.Fatalf("unexpected response to pending IDs: %v", msg)
			}
			srv.Restart(t)
			if srv.Events.Len() != 0 || linkGetTerminal(t, srv, foreign).UnresolvedReported {
				t.Fatal("pending IDs published a result or marked another Workspace")
			}
			b, nextBoot := linkNewRun(t, srv, "empty-directory")
			b.sendHello(t, &linkv1.Hello{StartSequence: nextBoot, Complete: true})
			linkRequireEventually(t, "the empty snapshot to be reconciled", func() bool { return linkResultOf(t, srv, sibling) == domain.ResultLost })
			if got := linkGetTerminal(t, srv, pending); got.Result != nil || !got.UnresolvedReported || srv.Events.Len() != 1 {
				t.Fatalf("pending result after reconnect = %+v, recorded = %t, publications = %d", got.Result, got.UnresolvedReported, srv.Events.Len())
			}
			for range 2 {
				b.sendExit(t, pending)
				b.requireEventAck(t, pending)
			}
			if got := linkResultOf(t, srv, pending); got != domain.ResultExit || srv.Events.Len() != 2 {
				t.Fatalf("result = %s, publications = %d, want one exit after the sibling", got, srv.Events.Len())
			}
		})
	}
}

func TestDelayedHelloCannotRegisterPendingResults(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	id := linkCreateTerminal(t, srv, srv.WorkspaceID).ID
	delayed, boot := linkNewRun(t, srv, "instance")
	current, currentBoot := linkNewRun(t, srv, "instance")
	current.hello(t, currentBoot)
	current.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	if current.next(t).GetHeartbeat() == nil {
		t.Fatal("latest Hello was not processed")
	}
	delayed.sendHello(t, &linkv1.Hello{StartSequence: boot, PendingEvents: []*linkv1.PendingEvent{{EventId: "delayed", TerminalId: id.String()}}})
	_ = delayed.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetEventAck() != nil })
	if got := linkGetTerminal(t, srv, id); got.UnresolvedReported || got.Result != nil {
		t.Fatal("delayed Hello changed the terminal")
	}
}

func TestLateHelloFromAnOlderEpochDoesNotReplaceTheCurrentRoute(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	client := linkServiceClient(srv, srv.linkWorkspace)
	older, olderWelcome := openRawLinkHandshake(t, client, srv, "shared-instance")
	defer func() { _ = older.Close() }()
	newer, newerWelcome := openRawLinkHandshake(t, client, srv, "shared-instance")
	defer func() { _ = newer.Close() }()
	if olderWelcome.GetStartSequence() != newerWelcome.GetStartSequence() || olderWelcome.GetEpoch() >= newerWelcome.GetEpoch() {
		t.Fatalf("unexpected assignments: older %+v newer %+v", olderWelcome, newerWelcome)
	}
	sendRawLinkHello(t, newer, newerWelcome.GetStartSequence())
	createAndAnswerRawLink(t, srv, newer)

	sendRawLinkHello(t, older, olderWelcome.GetStartSequence())
	createAndAnswerRawLink(t, srv, newer)
	if msg, err := older.Receive(); err == nil && msg.GetClose() == nil {
		t.Fatalf("older connection remained usable after its stale Hello: %+v", msg)
	}
}

func openRawLinkHandshake(t *testing.T, client linkv1connect.LinkServiceClient, srv *linkServer, instanceID string) (linkv1connect.LinkServiceConnectClientStream, *linkv1.Welcome) {
	t.Helper()
	stream, err := client.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: srv.WorkspaceID.String(), InstanceId: instanceID,
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT,
	}}}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	msg, err := stream.Receive()
	if err != nil {
		t.Fatalf("receive Welcome: %v", err)
	}
	welcome := msg.GetWelcome()
	if welcome == nil {
		t.Fatalf("first server message = %+v, want Welcome", msg)
	}
	return stream, welcome
}

func sendRawLinkHello(t *testing.T, stream linkv1connect.LinkServiceConnectClientStream, startSequence uint64) {
	t.Helper()
	if err := stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: startSequence}}}); err != nil {
		t.Fatalf("send Hello: %v", err)
	}
}

func createAndAnswerRawLink(t *testing.T, srv *linkServer, stream linkv1connect.LinkServiceConnectClientStream) {
	t.Helper()
	waitForLinkRoute(t, srv, srv.WorkspaceID)
	id := domain.NewTerminalID()
	created := make(chan error, 1)
	go func() {
		_, err := srv.API.Launch(srv.Manager(t.Context()), process.LaunchInput{
			TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Argv: []string{"/bin/true"},
		})
		created <- err
	}()
	type received struct {
		msg *linkv1.ConnectResponse
		err error
	}
	reply := make(chan received, 1)
	go func() {
		msg, err := stream.Receive()
		reply <- received{msg: msg, err: err}
	}()
	var command *linkv1.Command
	select {
	case err := <-created:
		t.Fatalf("Launch returned before a spawn command: %v", err)
	case got := <-reply:
		if got.err != nil {
			t.Fatalf("receive command on the current route: %v", got.err)
		}
		command = got.msg.GetCommand()
		if command.GetKind() != linkv1.CommandKind_COMMAND_KIND_SPAWN || command.GetTerminalId() != id.String() {
			t.Fatalf("current route received %+v instead of a spawn command", got.msg)
		}
	case <-time.After(linkWaitTimeout):
		t.Fatal("timed out waiting for a spawn command")
	}
	if err := stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &linkv1.CommandReply{
		CommandId: command.GetId(), Status: linkv1.ReplyStatus_REPLY_STATUS_OK,
	}}}); err != nil {
		t.Fatalf("reply to spawn: %v", err)
	}
	if err := <-created; err != nil {
		t.Fatalf("Launch: %v", err)
	}
}

func linkNewRun(t *testing.T, srv *linkServer, instanceID string) (*linkPeer, uint64) {
	t.Helper()
	return linkNewRunAnswering(t, srv, instanceID, nil)
}

func linkNewRunAnswering(t *testing.T, srv *linkServer, instanceID string, answer func(*linkv1.Command) (linkv1.ReplyStatus, bool)) (*linkPeer, uint64) {
	t.Helper()
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, instanceID)
	return p, p.next(t).GetWelcome().GetStartSequence()
}

func linkRecordKills(kills chan<- string) func(*linkv1.Command) (linkv1.ReplyStatus, bool) {
	return func(command *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if command.GetKind() == linkv1.CommandKind_COMMAND_KIND_KILL {
			kills <- command.GetTerminalId()
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
}

func linkRequireKill(t *testing.T, kills <-chan string, want ...domain.TerminalID) {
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
		case <-time.After(linkWaitTimeout):
			t.Fatalf("the daemon was not told about %v", left)
		}
	}
}

func linkKill(t *testing.T, srv *linkServer, id domain.TerminalID) {
	t.Helper()
	if _, err := srv.API.KillProcess(t.Context(), linkGetTerminal(t, srv, id)); err != nil {
		t.Fatalf("KillProcess: %v", err)
	}
}

func linkResultOf(t *testing.T, srv *linkServer, id domain.TerminalID) domain.Result {
	t.Helper()
	if result := linkGetTerminal(t, srv, id).Result; result != nil {
		return result.Result
	}
	return ""
}
