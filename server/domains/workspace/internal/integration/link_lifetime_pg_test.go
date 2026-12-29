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

func (s slowExits) RecordExit(ctx context.Context, in process.RecordExitInput) (domain.Execution, error) {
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
	execution := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	exits := slowExits{api: f.svc, started: make(chan struct{}), release: make(chan struct{})}
	allocator := connection.New(shared.New(shared.Deps{TenantTx: f.pools.App, Store: f.store, Flags: enabledFlags()}), f.events)
	server := connect.NewServer()
	linkSvc := link.NewService(allocator, exits, nil, link.Timing{})
	linkSvc.TerminalsEnabled = true
	linkv1connect.RegisterLinkServiceHandler(server, linkSvc)

	stream := &scriptedStream{incoming: make(chan *linkv1.ConnectRequest, 3), sent: make(chan *linkv1.ConnectResponse, 8)}
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: w.ID.String(), InstanceId: "first",
		MinProtocolVersion: uint32(linkVersion), ProtocolVersion: linkVersion,
	}}}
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
	if welcome.GetWelcome().GetStartSequence() != execution.BootSequence {
		t.Fatal("the final event must come from the boot that started the process")
	}
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: welcome.GetWelcome().GetStartSequence()}}}
	code := int32(0)
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: &linkv1.FinalEvent{
		EventId: "event", ExecutionId: execution.ID.String(), Result: linkv1.ResultKind_RESULT_KIND_EXIT, ExitCode: &code,
	}}}
	<-exits.started
	cancel()
	<-returned
	close(exits.release)
	deadline := time.Now().Add(5 * time.Second)
	for f.storedExecution(t, tenantID, w.ID, execution.ID).Result == nil {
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
	unsent, unanswered := domain.NewExecutionID(), domain.NewExecutionID()
	p.storeUnsent(t, unsent)
	p.daemon.spawnErr = context.DeadlineExceeded
	_, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: unanswered, Script: "once"})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	p.daemon.spawnErr = nil

	server := connect.NewServer()
	linkSvc := link.NewService(p.connections, p.svc, nil, link.Timing{})
	linkSvc.TerminalsEnabled = true
	linkv1connect.RegisterLinkServiceHandler(server, linkSvc)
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
		WorkspaceId: p.ID.String(), InstanceId: "instance",
		MinProtocolVersion: uint32(linkVersion), ProtocolVersion: linkVersion,
	}}}
	welcome := receive().GetWelcome()
	if welcome.GetStartSequence() != first.StartSequence || welcome.GetEpoch() <= first.Epoch {
		t.Fatal("the reconnect did not replace the connection of the same instance")
	}
	stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: first.StartSequence}}}
	for i := range 3 {
		stream.incoming <- &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}}
		if receive().GetHeartbeat() == nil {
			t.Fatalf("unexpected message instead of heartbeat at cycle %d", i)
		}
	}
	for _, id := range []domain.ExecutionID{unsent, unanswered} {
		got := p.storedExecution(t, p.tenantID, id)
		if got.SpawnMayHaveBeenSent != (id == unanswered) || got.Result != nil || got.BootSequence != first.StartSequence {
			t.Fatalf("reconnect changed the command: %+v", got)
		}
	}
	if len(p.daemon.spawns) != 1 || p.daemon.spawns[0].ExecutionID != unanswered || p.daemon.bootCalls != 1 {
		t.Fatal("a retained command was dispatched again")
	}
	p.requireNoJobs(t)
}
