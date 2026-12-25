package linktest_test

import (
	"os"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const waitTimeout = 10 * time.Second

// peer is a scripted daemon. It answers every command and keeps the other
// messages for the test.
type peer struct {
	failureMessage string
	supportsPTY    bool
	viewerReply    func(*linkv1.Command) *linkv1.ViewerDelta
	// answer returns the status of a reply, or false to end the connection
	// without one. If nil, every command succeeds. Set it before the handshake.
	answer   func(*linkv1.Command) (linkv1.ReplyStatus, bool)
	stream   linkv1connect.LinkServiceConnectClientStream
	sendMu   sync.Mutex
	received chan *linkv1.ConnectResponse
	ended    chan error
}

func TestMain(m *testing.M) { os.Exit(linktest.RunMain(m)) }

func TestFinalEventForAnotherWorkspaceIsNotRecordedOrAcknowledged(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	owner, other := srv.NewWorkspace(t), srv.NewWorkspace(t)
	connectDaemon(t, srv, owner)
	attacker := connectDaemon(t, srv, other)
	terminal := createTerminal(t, srv, owner.WorkspaceID)

	attacker.sendExit(t, terminal.ID)
	attacker.requireEventReject(t, terminal.ID, linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE)
	if got := getTerminal(t, srv, terminal.ID); got.Result != nil {
		t.Fatalf("another Workspace wrote the terminal result: %+v", got.Result)
	}
}

func TestFinalEventForAnotherWorkspacesFinishedTerminalIsNotAcknowledged(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	owner, other := srv.NewWorkspace(t), srv.NewWorkspace(t)
	ownerPeer := connectDaemon(t, srv, owner)
	attacker := connectDaemon(t, srv, other)
	terminal := createTerminal(t, srv, owner.WorkspaceID)
	ownerPeer.sendExit(t, terminal.ID)
	if ack := ownerPeer.next(t).GetEventAck(); ack == nil {
		t.Fatal("the owning Workspace's event was not acknowledged")
	}

	attacker.sendExit(t, terminal.ID)
	attacker.requireEventReject(t, terminal.ID, linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE)
}

func TestOutputForAnotherWorkspaceIsNotCached(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	owner, other := srv.NewWorkspace(t), srv.NewWorkspace(t)
	ownerPeer := connectDaemon(t, srv, owner)
	attacker := connectDaemon(t, srv, other)
	terminal := createTerminal(t, srv, owner.WorkspaceID)

	attacker.sendOutput(t, terminal.ID, "forged")
	attacker.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE)
	if got := srv.Output.Read(t.Context(), terminal, domain.ChannelStdout, 0, 64); got != nil {
		t.Fatalf("another Workspace wrote terminal output: %q", got)
	}
	ownerPeer.sendOutput(t, terminal.ID, "real")
	if ack := ownerPeer.next(t).GetOutputAck(); !ack.GetAccepted() || ack.GetLength() != 4 {
		t.Fatalf("owner output ack = %+v, want accepted with length 4", ack)
	}
}

func TestCreateTerminalWithAnIDUsedByAnotherWorkspaceIsRejected(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	first, second := srv.NewWorkspace(t), srv.NewWorkspace(t)
	connectDaemon(t, srv, first)
	connectDaemon(t, srv, second)
	terminal := createTerminal(t, srv, first.WorkspaceID)

	_, err := srv.API.Launch(srv.Manager(t.Context()), domain.LaunchInput{
		TenantID: srv.TenantID, TerminalID: terminal.ID, WorkspaceID: second.WorkspaceID, Argv: []string{"true"},
	})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
}

func open(t *testing.T, srv *linktest.Server, w linktest.Workspace) *peer {
	t.Helper()
	client := linkv1connect.NewLinkServiceClient(rpckit.NewClient(w.HTTPClient(), srv.URL, connecthttp.WithWebSocket()))
	stream, err := client.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	p := &peer{stream: stream, received: make(chan *linkv1.ConnectResponse, 16), ended: make(chan error, 1)}
	t.Cleanup(func() { _ = stream.Close() })
	return p
}

// handshake sends the instance handshake and starts receiving.
func (p *peer) handshake(t *testing.T, workspaceID public.WorkspaceID, instanceID string) {
	t.Helper()
	if err := p.tryHandshake(workspaceID, instanceID); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
}

// tryHandshake is handshake for a connection the server may refuse.
func (p *peer) tryHandshake(workspaceID public.WorkspaceID, instanceID string) error {
	sendErr := p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: workspaceID.String(), InstanceId: instanceID, SupportsPty: p.supportsPTY,
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT,
	}}})
	go func() {
		for {
			msg, err := p.stream.Receive()
			if err != nil {
				p.ended <- err
				close(p.received)
				return
			}
			if command := msg.GetCommand(); command != nil {
				status, reply := linkv1.ReplyStatus_REPLY_STATUS_OK, true
				if p.answer != nil {
					status, reply = p.answer(command)
				}
				if !reply {
					_ = p.stream.Close()
					continue
				}
				var delta *linkv1.ViewerDelta
				if p.viewerReply != nil && command.GetKind() == linkv1.CommandKind_COMMAND_KIND_READ_VIEWER {
					delta = p.viewerReply(command)
				}
				_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &linkv1.CommandReply{
					CommandId: command.GetId(), Status: status, ViewerDelta: delta, Output: []byte(p.failureMessage),
				}}})
				continue
			}
			p.received <- msg
		}
	}()
	return sendErr
}

// connectDaemon returns a daemon whose route has been adopted.
func connectDaemon(t *testing.T, srv *linktest.Server, w linktest.Workspace) *peer {
	t.Helper()
	p := open(t, srv, w)
	p.handshake(t, w.WorkspaceID, "instance")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForRoute(t, srv, w.WorkspaceID)
	return p
}

func waitForRoute(t *testing.T, srv *linktest.Server, workspaceID public.WorkspaceID) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for {
		if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, workspaceID); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("route was not adopted")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// trySend sends for the test and for the goroutine that answers commands.
func (p *peer) trySend(msg *linkv1.ConnectRequest) error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	return p.stream.Send(msg)
}

func (p *peer) send(t *testing.T, msg *linkv1.ConnectRequest) {
	t.Helper()
	if err := p.trySend(msg); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func (p *peer) hello(t *testing.T, startSequence uint64) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: startSequence}}})
}

func (p *peer) sendExit(t *testing.T, id domain.TerminalID) {
	t.Helper()
	p.sendEvent(t, exitEvent(id))
}

func (p *peer) sendEvent(t *testing.T, event *linkv1.FinalEvent) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: event}})
}

func exitEvent(id domain.TerminalID) *linkv1.FinalEvent {
	return &linkv1.FinalEvent{
		EventId: "event-" + id.String(), TerminalId: id.String(), Result: linkv1.ResultKind_RESULT_KIND_EXIT, ExitCode: new(int32),
	}
}

func (p *peer) sendOutput(t *testing.T, id domain.TerminalID, data string) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Output{Output: &linkv1.OutputChunk{
		TerminalId: id.String(), Channel: linkv1.Channel_CHANNEL_STDOUT, Data: []byte(data), RequestId: 41,
	}}})
}

func (p *peer) next(t *testing.T) *linkv1.ConnectResponse {
	t.Helper()
	select {
	case msg, ok := <-p.received:
		if !ok {
			t.Fatalf("connection ended while waiting for a message: %v", <-p.ended)
		}
		return msg
	case <-time.After(waitTimeout):
		t.Fatal("no message received")
	}
	return nil
}

// requireEndedWithout waits for the server to end the connection and fails
// on any message that matches forbidden. It returns the terminating error.
func (p *peer) requireEndedWithout(t *testing.T, forbidden func(*linkv1.ConnectResponse) bool) error {
	t.Helper()
	timeout := time.After(waitTimeout)
	for {
		select {
		case msg, ok := <-p.received:
			if !ok {
				return <-p.ended
			}
			if forbidden(msg) {
				t.Fatalf("unexpected message: %+v", msg)
			}
		case <-timeout:
			t.Fatal("connection was not closed")
		}
	}
}

func createTerminal(t *testing.T, srv *linktest.Server, workspaceID public.WorkspaceID) domain.Terminal {
	t.Helper()
	terminal, err := srv.API.Launch(srv.Manager(t.Context()), domain.LaunchInput{
		TenantID: srv.TenantID, TerminalID: domain.NewTerminalID(), WorkspaceID: workspaceID, Argv: []string{"true"},
	})
	if err != nil {
		t.Fatalf("CreateTerminal: %v", err)
	}
	return terminal
}

func getTerminal(t *testing.T, srv *linktest.Server, id domain.TerminalID) domain.Terminal {
	t.Helper()
	terminal, err := srv.API.GetTerminal(t.Context(), domain.GetTerminalInput{TenantID: srv.TenantID, TerminalID: id})
	if err != nil {
		t.Fatalf("GetTerminal: %v", err)
	}
	return terminal
}
