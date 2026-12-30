package integration_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type startReservation struct {
	originalFence string
	request       sessionpub.ExecutionRequest
	intent        sessionpub.StartIntent
}

type clientLease[T any] struct {
	sessionpub.ClientAuthority
	current  atomic.Pointer[T]
	rejected atomic.Int32
}

type startAuthority struct {
	*clientLease[startReservation]
	gate *pausedClientCheck
}

type operationMachine struct {
	*fakeDaemon
	os string
}

func clientInvocation(tenant uuid.UUID, workspace public.WorkspaceID) sessionpub.Invocation {
	return sessionpub.Invocation{
		TenantID: tenant, SessionID: sessionpub.NewSessionID(), WorkspaceID: workspace,
		InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(), WorkerFence: strings.Repeat("a", 64),
	}
}

func reserveClientAttempt(tenant uuid.UUID, workspace public.WorkspaceID, id public.ExecutionID) startReservation {
	call := clientInvocation(tenant, workspace)
	return startReservation{
		originalFence: call.WorkerFence,
		request:       sessionpub.ExecutionRequest{Invocation: call, ExecutionID: id},
		intent:        sessionpub.StartIntent{ActorID: uuid.NewV7(), Directory: "project with spaces", Script: "printf '%s' 'two words'", DisplayName: "Check"},
	}
}

func (a *clientLease[T]) publish(r T) { a.current.Store(&r) }

func (*clientLease[T]) ClaimDispatch(context.Context, sessionpub.Invocation) error { return nil }

func (a *clientLease[T]) check(ctx context.Context, version *T, matches bool, gate *pausedClientCheck) (func(context.Context) error, error) {
	verify := func(ctx context.Context) error {
		if err := gate.pause(ctx, func() bool { return matches && reflect.DeepEqual(*a.current.Load(), *version) }); err != nil {
			return err
		}
		if !matches || a.current.Load() != version {
			a.rejected.Add(1)
			return shared.Forbidden()
		}
		return ctx.Err()
	}
	if err := verify(ctx); err != nil {
		return nil, err
	}
	return verify, nil
}

func newStartAuthority(r startReservation) *startAuthority {
	a := &startAuthority{clientLease: new(clientLease[startReservation])}
	a.publish(r)
	return a
}

func (a *startAuthority) ResolveStart(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.StartIntent, func(context.Context) error, error) {
	r := a.current.Load()
	verify, err := a.check(ctx, r, req == r.request && req.WorkerFence == r.originalFence, a.gate)
	if err != nil {
		return sessionpub.StartIntent{}, nil, err
	}
	return r.intent, verify, nil
}

func (a *startAuthority) ResolveInspect(ctx context.Context, req sessionpub.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	r := a.current.Load()
	verify, err := a.check(ctx, r, req == r.request, a.gate)
	if err != nil {
		return uuid.Nil(), nil, err
	}
	return r.intent.ActorID, verify, nil
}

func holderOperations(links *link.Service, svc *process.Service, authority sessionpub.ClientAuthority) *clientops.Handler {
	handler := clientops.New(svc, nil, authority)
	links.SetClientChecks(handler)
	return handler
}

func (m *operationMachine) ClientMachine(ctx context.Context, id public.WorkspaceID, access shared.ForwardAccess) (shared.Machine, error) {
	if _, ok := authctx.FromContext(ctx); ok || !access.ValidClientScope() {
		return shared.Machine{}, shared.Forbidden()
	}
	boot, err := m.CurrentBoot(ctx, access.Tenant, id)
	if err != nil {
		return shared.Machine{}, err
	}
	target := spawnMachine(boot.Route(), access.Tenant, id, m.pty)
	target.Environment.OS = m.os
	return target, nil
}

func startClientLink(t *testing.T) (*linkServer, *process.Service, *linkPeer) {
	t.Helper()
	return startAnsweringClientLink(t, linkDefaultReply, "pty", "exec_v1")
}

func startAnsweringClientLink(t *testing.T, answer func(*linkv1.Command) *linkv1.CommandReply, capabilities ...string) (*linkServer, *process.Service, *linkPeer) {
	t.Helper()
	cfg, srv, routes := startSpawnHolder(t, "operations")
	peer, welcome := connectOperationPeer(t, srv, srv.linkWorkspace, "operation", answer, capabilities...)
	waitForSharedRoute(t, routes, srv, shared.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()})
	remote := srv.RemoteCaller(routes, link.Forwarder{Keyring: srv.keyring, RouteCurrent: routes.Current, Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{cfg.Holder: cfg.client(t)}})
	return srv, remote, peer
}

func connectOperationPeer(t *testing.T, srv *linkServer, w linkWorkspace, instance string, answer func(*linkv1.Command) *linkv1.CommandReply, capabilities ...string) (*linkPeer, *linkv1.Welcome) {
	t.Helper()
	peer := openLinkPeer(t, srv, w)
	peer.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: w.WorkspaceID.String(), InstanceId: instance, Os: "linux", Capabilities: capabilities,
		MinProtocolVersion: uint32(linkVersion), ProtocolVersion: linkVersion,
	}}})
	ctx := t.Context()
	go func() {
		for {
			msg, err := peer.stream.Receive()
			if err != nil {
				peer.ended <- err
				close(peer.received)
				return
			}
			if cmd := msg.GetCommand(); cmd != nil {
				reply := answer(cmd)
				reply.CommandId = cmd.GetId()
				if err := peer.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: reply}}); err != nil {
					peer.ended <- err
					close(peer.received)
					return
				}
			}
			select {
			case peer.received <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	welcome := peer.next(t).GetWelcome()
	if welcome.GetStartSequence() == 0 || welcome.GetEpoch() == 0 || !slices.Equal(welcome.GetCapabilities(), capabilities) {
		t.Fatal("unexpected workspace operation link negotiation")
	}
	peer.epoch = welcome.GetEpoch()
	peer.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, w.WorkspaceID)
	return peer, welcome
}

func TestWorkspaceOperationUsesTheSelectedLinkWithoutALogin(t *testing.T) {
	t.Parallel()
	srv, remote, peer := startAnsweringClientLink(t, linkDefaultReply, "pty", "exec_v1", "cli_v3")
	ctx := t.Context()
	authority := newStartAuthority(startReservation{})
	local := holderOperations(srv.links, srv.executions, authority)
	for _, caller := range []*process.Service{srv.executions, remote} {
		id := public.NewExecutionID()
		r := reserveClientAttempt(srv.TenantID, srv.WorkspaceID, id)
		authority.publish(r)
		operations := local
		if caller == remote {
			operations = clientops.New(remote, nil, authority)
		}
		got, err := operations.StartExecution(ctx, r.request)
		if err != nil || got.ExecutionID != r.request.ExecutionID || got.Phase != public.ExecutionPhaseRunning {
			t.Fatalf("unconfirmed link reply: %+v, %v", got, err)
		}
		cmd := peer.next(t).GetCommand()
		spawn := cmd.GetSpawn()
		if cmd.GetExecutionId() != id.String() || len(spawn.GetSpec().GetToolCredential()) != 32 || spawn.GetSpec().GetDir() != r.intent.Directory ||
			spawn.GetSpec().GetScript() != r.intent.Script {
			t.Fatal("the link received a different target, operation or command")
		}
		run := cliStart(cmd)
		requireToolAllowed(t, srv.executions, run.proof)
		stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id)
		run.requireAgentOrigin(t, stored, r)
		if stored.Initiator != r.intent.ActorID || stored.InitiatorType != string(authctx.PlaneCustomer) {
			t.Fatal("the holder changed the initiator")
		}

		inspected, err := operations.InspectExecution(ctx, r.request)
		if err != nil || !strings.HasPrefix(r.request.ExecutionID.String(), "exec_") || cmd.GetExecutionId() != r.request.ExecutionID.String() || stored.ID != id || inspected != got {
			t.Fatalf("start %q, command %q, receipt %+v, stored %s, inspection %+v: %v",
				r.request.ExecutionID, cmd.GetExecutionId(), got, stored.ID, inspected, err)
		}
		peer.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
		if peer.next(t).GetHeartbeat() == nil {
			t.Fatal("inspection sent another command to the daemon")
		}
		srv.tenants.removeMember(stored.TenantID, stored.Initiator)
		if result, err := operations.InspectExecution(t.Context(), r.request); err == nil || result != (sessionpub.ExecutionResult{}) {
			t.Fatal("the old actor could still inspect after losing execution access")
		}
	}
}

func TestWorkspaceOperationLostReplyOnlyInspectsOriginalAttempt(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := public.NewExecutionID()
	r := reserveClientAttempt(p.tenantID, p.ID, id)
	machine := &operationMachine{fakeDaemon: p.daemon, os: "darwin"}
	svc := process.New(process.Dependencies{
		Base: p.svc.processService.Base, Daemon: machine, Events: p.events,
		Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: machine.routeLookup,
	})
	authority := newStartAuthority(r)
	operations := clientops.New(svc, nil, authority)
	p.daemon.spawnErr = process.ErrNotConnected
	got, err := operations.StartExecution(t.Context(), r.request)
	if err != nil || got != (sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseStartUnconfirmed}) || len(p.daemon.spawns) != 1 {
		t.Fatalf("unconfirmed start: %+v, %v", got, err)
	}
	req := p.daemon.spawns[0]
	if req.ExecutionID != id || req.TenantID != p.tenantID || req.WorkspaceID != p.ID ||
		req.TimeoutNanos != 0 || len(req.Env)+len(req.Directories) != 0 || req.Dir != r.intent.Directory ||
		req.Script != r.intent.Script {
		t.Fatal("the reserved command changed or received additional capabilities")
	}
	stored := p.storedExecution(t, p.tenantID, id)
	if stored.Initiator != r.intent.ActorID || stored.InitiatorType != string(authctx.PlaneCustomer) || stored.DisplayName != r.intent.DisplayName || !stored.SpawnMayHaveBeenSent {
		t.Fatal("dispatch lost its original identity or claim")
	}
	duplicate, err := operations.StartExecution(t.Context(), r.request)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if duplicate != (sessionpub.ExecutionResult{}) || len(p.daemon.spawns) != 1 {
		t.Fatal("a duplicate start exposed or repeated the first attempt")
	}

	probes := p.daemon.bootCalls
	p.daemon.bootErr = process.ErrNotConnected
	if again, e := operations.InspectExecution(t.Context(), r.request); e != nil || again != got {
		t.Fatalf("offline inspection changed the receipt: %+v, %v", again, e)
	}
	p.expireAndSweepLost(t, id)
	got, err = operations.InspectExecution(t.Context(), r.request)
	if err != nil || got != (sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseOutcomeUnknown}) {
		t.Fatalf("loss must not supply an exit: %+v, %v", got, err)
	}
	p.tenants.removeMember(stored.TenantID, stored.Initiator)
	got, err = operations.InspectExecution(t.Context(), r.request)
	if err == nil || got != (sessionpub.ExecutionResult{}) || p.daemon.bootCalls != probes || len(p.daemon.reads)+len(p.daemon.kills)+len(p.daemon.writes) != 0 || len(p.daemon.spawns) != 1 {
		t.Fatal("inspection reached the daemon or returned a result after revocation")
	}
}

func TestWorkspaceOperationRejectsUntrustedOrUnboundStarts(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	r := reserveClientAttempt(p.tenantID, p.ID, public.NewExecutionID())
	machine := &operationMachine{fakeDaemon: p.daemon, os: "linux"}
	svc := process.New(process.Dependencies{
		Base: p.svc.processService.Base, Daemon: machine, Events: p.events,
		Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: machine.routeLookup,
	})
	authority := newStartAuthority(r)
	operations := clientops.New(svc, nil, authority)
	deny := func(ctx context.Context, req sessionpub.ExecutionRequest) {
		t.Helper()
		if result, err := operations.StartExecution(ctx, req); err == nil || result != (sessionpub.ExecutionResult{}) {
			t.Fatalf("unexpected dispatch result: %+v, %v", result, err)
		}
	}
	deny(tenantMember(t.Context(), p.tenantID), r.request)
	for _, change := range []func(*sessionpub.ExecutionRequest){
		func(e *sessionpub.ExecutionRequest) { e.WorkerFence = "" },
		func(e *sessionpub.ExecutionRequest) { e.WorkerFence = strings.Repeat("b", 64) },
		func(e *sessionpub.ExecutionRequest) { e.InstanceID = uuid.NewV7().String() },
		func(e *sessionpub.ExecutionRequest) { e.TenantID = uuid.NewV7() },
		func(e *sessionpub.ExecutionRequest) { e.DispatchID = uuid.NewV7().String() },
		func(e *sessionpub.ExecutionRequest) { e.WorkspaceID = public.NewWorkspaceID() },
		func(e *sessionpub.ExecutionRequest) { e.ExecutionID = public.ExecutionID{} },
		func(e *sessionpub.ExecutionRequest) { e.ExecutionID = public.NewExecutionID() },
		func(e *sessionpub.ExecutionRequest) { e.SessionID = sessionpub.NewSessionID() },
		func(e *sessionpub.ExecutionRequest) { e.InstanceID = "" },
	} {
		req := r.request
		change(&req)
		deny(t.Context(), req)
	}
	if _, err := public.ParseExecutionID(uuid.NewV7().String()); err == nil {
		t.Fatal("a bare UUID identified an execution")
	}
	valid := r.intent
	r.intent.Directory = ""
	authority.publish(r)
	deny(t.Context(), r.request)
	r.intent = valid
	r.intent.Script = " "
	authority.publish(r)
	deny(t.Context(), r.request)
	r.intent = valid
	authority.publish(r)
	p.tenants.tenant.SuspendedAt = &p.now
	deny(t.Context(), r.request)
	p.tenants.tenant.SuspendedAt = nil
	p.tenants.removeMember(p.tenantID, valid.ActorID)
	deny(t.Context(), r.request)
	if machine.bootCalls != 0 {
		t.Fatal("an unauthorized start probed the target")
	}
	p.tenants.restoreMember(p.tenantID, valid.ActorID)
	machine.pty = false
	if _, err := operations.StartExecution(t.Context(), r.request); !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("daemon without PTY support accepted start: %v", err)
	}
	if len(machine.spawns) != 0 {
		t.Fatal("rejected start reached the daemon")
	}
}

func TestWorkspaceOperationInspectsOnlyTheInitiator(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	r := reserveClientAttempt(p.tenantID, p.ID, p.execution.ID)
	result, err := clientops.New(p.svc, nil, newStartAuthority(r)).InspectExecution(t.Context(), r.request)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if result != (sessionpub.ExecutionResult{}) {
		t.Fatal("a foreign caller read another actor's execution result")
	}
}
