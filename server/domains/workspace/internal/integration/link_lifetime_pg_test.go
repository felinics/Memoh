package integration_test

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	link "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

// scriptedStream gives the server a fixed sequence of daemon messages.
type scriptedStream struct {
	incoming chan *linkv1.ConnectRequest
	sent     chan *linkv1.ConnectResponse
	returned atomic.Bool
	late     atomic.Bool
}

// slowExits holds RecordExit until release is closed.
type slowExits struct {
	api
	started, release chan struct{}
}

func (s *scriptedStream) Receive(msg any) error {
	next, ok := <-s.incoming
	if !ok {
		return io.EOF
	}
	request, ok := msg.(*linkv1.ConnectRequest)
	if !ok {
		return fmt.Errorf("unexpected request type %T", msg)
	}
	proto.Merge(request, next)
	return nil
}

func (s *scriptedStream) SendHeaders() error { return nil }

func (s *scriptedStream) Send(msg any) error {
	if s.returned.Load() {
		s.late.Store(true)
	}
	response, ok := msg.(*linkv1.ConnectResponse)
	if !ok {
		return fmt.Errorf("unexpected response type %T", msg)
	}
	s.sent <- response
	return nil
}

func (s slowExits) RecordExit(ctx context.Context, in process.RecordExitInput) (domain.Terminal, error) {
	close(s.started)
	<-s.release
	return s.api.RecordExit(ctx, in)
}

// TestNothingIsSentAfterTheConnectionReturned ends a connection while one of
// its events is being committed.
func TestNothingIsSentAfterTheConnectionReturned(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	exits := slowExits{api: f.svc, started: make(chan struct{}), release: make(chan struct{})}
	allocator := connection.New(shared.New(shared.Deps{TenantTx: f.pools.App, Store: f.store, Flags: enabledFlags()}), f.events)
	server := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(server, link.NewService(allocator, exits, nil, nil, link.Timing{}))

	stream := &scriptedStream{incoming: make(chan *linkv1.ConnectRequest, 3), sent: make(chan *linkv1.ConnectResponse, 8)}
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{WorkspaceId: w.ID.String(), InstanceId: "instance", ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT}}}
	principal := authctxtest.Machine(w.credentialID.UUID(), tenantID, authctx.CredentialMachine, public.PermConnect)
	ctx, cancel := context.WithCancel(authctx.WithContext(t.Context(), principal))
	defer cancel()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_ = server.Call(ctx, linkv1connect.LinkServiceConnectProcedure, &connect.CallInfo{}, stream)
		stream.returned.Store(true)
	}()
	welcome := <-stream.sent
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: welcome.GetWelcome().GetStartSequence()}}}
	code := int32(0)
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: &linkv1.FinalEvent{
		EventId: "event", TerminalId: terminal.ID.String(), Result: linkv1.ResultKind_RESULT_KIND_EXIT, ExitCode: &code,
	}}}
	<-exits.started
	cancel()
	<-returned
	close(exits.release)
	deadline := time.Now().Add(5 * time.Second)
	for f.storedTerminal(t, tenantID, terminal.ID).Result == nil {
		if time.Now().After(deadline) {
			t.Fatal("the event was not committed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if stream.late.Load() {
		t.Fatal("a message was sent on the stream after the RPC returned")
	}
}

func TestReconnectAndHeartbeatsNeverStartOldCommands(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	first := p.connectRun(t, "instance")
	p.daemon.bootSequence = first.StartSequence
	unsent, unanswered := domain.NewTerminalID(), domain.NewTerminalID()
	p.storeUnsent(t, unsent)
	p.daemon.spawnErr = context.DeadlineExceeded
	_, err := p.svc.Launch(teamManager(t.Context(), p.tenantID), process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: unanswered, Argv: []string{"once"}})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	p.daemon.spawnErr = nil

	server := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(server, link.NewService(p.connections, p.svc, nil, nil, link.Timing{}))
	stream := &scriptedStream{incoming: make(chan *linkv1.ConnectRequest, 4), sent: make(chan *linkv1.ConnectResponse, 8)}
	principal := authctxtest.Machine(p.credentialID.UUID(), p.tenantID, authctx.CredentialMachine, public.PermConnect)
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), principal), 5*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() {
		stopped <- server.Call(ctx, linkv1connect.LinkServiceConnectProcedure, &connect.CallInfo{}, stream)
	}()
	defer func() {
		close(stream.incoming)
		if err := <-stopped; err != nil {
			t.Errorf("link ended with error: %v", err)
		}
		if len(stream.sent) != 0 {
			t.Error("unexpected delivery on the reconnected link")
		}
	}()
	receive := func() *linkv1.ConnectResponse {
		t.Helper()
		select {
		case reply := <-stream.sent:
			return reply
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: p.ID.String(), InstanceId: "instance", ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT,
	}}}
	welcome := receive().GetWelcome()
	if welcome.GetStartSequence() != first.StartSequence || welcome.GetEpoch() <= first.Epoch {
		t.Fatal("the reconnect did not replace the connection of the same instance")
	}
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: first.StartSequence, Complete: true}}}
	for i := range 3 {
		stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}}
		if receive().GetHeartbeat() == nil {
			t.Fatalf("unexpected message instead of heartbeat at cycle %d", i)
		}
	}
	for _, id := range []domain.TerminalID{unsent, unanswered} {
		got := p.storedTerminal(t, p.tenantID, id)
		if got.SpawnMayHaveBeenSent != (id == unanswered) || got.Result != nil || got.BootSequence != first.StartSequence {
			t.Fatalf("reconnect changed the command: %+v", got)
		}
	}
	if len(p.daemon.spawns) != 1 || p.daemon.spawns[0].TerminalID != unanswered || p.daemon.bootCalls != 1 {
		t.Fatal("a retained command was dispatched again")
	}
	p.requireNoJobs(t)
}
