package integration_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type countingStartAuthority struct {
	*startAuthority
	claims atomic.Int32
}

func (a *countingStartAuthority) ClaimDispatch(ctx context.Context, inv sessionpub.Invocation) error {
	if a.claims.Add(1) != 1 || inv != a.current.Load().request.Invocation {
		return shared.Forbidden()
	}
	return ctx.Err()
}

func TestWorkspaceOperationStartHealsWhenOfflineBeforeDispatch(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	registrar := srv.Member(t.Context())
	actor, _ := authctx.FromContext(registrar)
	ws, err := srv.API.RegisterMachine(registrar, registry.RegisterMachineInput{OwnerScope: "tenant", TenantID: srv.TenantID, Name: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	machine := srv.bindForUser(t, registrarID(registrar, t), ws.ID)
	id := public.NewExecutionID()
	r := reserveClientAttempt(srv.TenantID, ws.ID, id)
	r.intent.ActorID = actor.ActorID
	authority := &countingStartAuthority{startAuthority: newStartAuthority(r)}
	operations := holderOperations(srv.links, srv.executions, authority)
	operations.ReconnectWait = 3 * time.Second

	// Workspace starts offline, then reconnects on a fresh generation while
	// StartExecution is waiting before any claim has been consumed.
	peerReady := make(chan *linkPeer, 1)
	go func() {
		time.Sleep(80 * time.Millisecond)
		peer, _ := connectOperationPeer(t, srv, machine, "reconnect-start", linkDefaultReply, "pty", "exec_v1")
		peerReady <- peer
	}()

	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	got, err := operations.StartExecution(ctx, r.request)
	if err != nil || got.ExecutionID != id || got.Phase != public.ExecutionPhaseRunning {
		t.Fatalf("StartExecution after brief offline = (%+v, %v), want running", got, err)
	}
	peer := <-peerReady
	frame := peer.next(t)
	if frame.GetCommand().GetSpawn() == nil || frame.GetCommand().GetExecutionId() != id.String() {
		t.Fatalf("unexpected frame on replacement connection: %v", frame)
	}
	if authority.claims.Load() != 1 {
		t.Fatalf("claims = %d, want 1", authority.claims.Load())
	}
}

func TestWorkspaceOperationPatchHealsWhenOfflineBeforeDispatch(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	registrar := srv.Member(t.Context())
	actor, _ := authctx.FromContext(registrar)
	ws, err := srv.API.RegisterMachine(registrar, registry.RegisterMachineInput{OwnerScope: "tenant", TenantID: srv.TenantID, Name: "laptop-patch"})
	if err != nil {
		t.Fatal(err)
	}
	machine := srv.bindForUser(t, registrarID(registrar, t), ws.ID)
	authority := patchAuthority{clientLease: new(clientLease[patchReservation])}
	h := patchHolder{patchAuthority: authority}
	operations := clientops.New(srv.executions, srv.intercepted.Client, &h)
	operations.ReconnectWait = 3 * time.Second
	srv.links.SetClientChecks(operations)

	r := reservePatch(srv.TenantID, ws.ID, actor.ActorID)
	h.publish(r)

	want := []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 1},
		{Operation: "move", Status: patch.Conflict, Moved: true},
		{Operation: "delete", Status: patch.Unattempted},
	}

	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	done := runClientCall(ctx, operations.ApplyPatch, r.request)

	// Connect a fresh daemon generation shortly after ApplyPatch starts.
	time.Sleep(80 * time.Millisecond)
	peer, _ := connectOperationPeer(t, srv, machine, "reconnect-patch", nil, "pty", "exec_v1", "files_v3")
	select {
	case frame := <-peer.received:
		req := frame.GetFileRequest()
		if req == nil || req.GetApplyPatch() == nil {
			t.Fatalf("expected apply_patch frame, got %T", frame.GetBody())
		}
		peer.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_FileReply{FileReply: h.answerPatch(t, req)}})
	case reply := <-done:
		t.Fatalf("ApplyPatch finished before replacement connection arrived: %+v %v", reply.result, reply.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	reply := <-done
	if reply.err != nil || reply.result == nil || !slices.Equal(reply.result.Changes, want) || h.claims.Load() != 1 {
		t.Fatalf("ApplyPatch after reconnect = (%+v, %v, claims=%d), want applied once", reply.result, reply.err, h.claims.Load())
	}
}

func TestWorkspaceOperationPatchNeverReplaysAfterDisconnectMidFlight(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	registrar := srv.Member(t.Context())
	actor, _ := authctx.FromContext(registrar)
	ws, err := srv.API.RegisterMachine(registrar, registry.RegisterMachineInput{OwnerScope: "tenant", TenantID: srv.TenantID, Name: "laptop-midflight"})
	if err != nil {
		t.Fatal(err)
	}
	machine := srv.bindForUser(t, registrarID(registrar, t), ws.ID)
	authority := patchAuthority{clientLease: new(clientLease[patchReservation])}
	h := patchHolder{patchAuthority: authority}
	operations := clientops.New(srv.executions, srv.intercepted.Client, &h)
	operations.ReconnectWait = 3 * time.Second
	srv.links.SetClientChecks(operations)

	peer1, _ := connectOperationPeer(t, srv, machine, "drop-midflight-1", nil, "pty", "exec_v1", "files_v3")
	r := reservePatch(srv.TenantID, ws.ID, actor.ActorID)
	h.publish(r)

	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	done := runClientCall(ctx, operations.ApplyPatch, r.request)

	// Receive the already-dispatched patch on gen1, drop gen1 without replying,
	// and bring up gen2 immediately. The server must NOT replay on gen2.
	frame := peer1.next(t)
	if frame.GetFileRequest().GetApplyPatch() == nil {
		t.Fatalf("expected apply_patch on gen1, got %T", frame.GetBody())
	}
	_ = peer1.stream.Close()
	peer2, _ := connectOperationPeer(t, srv, machine, "drop-midflight-2", nil, "pty", "exec_v1", "files_v3")

	reply := <-done
	if !errors.Is(reply.err, public.ErrOutcomeUnknown) || reply.result != nil {
		t.Fatalf("ApplyPatch mid-flight disconnect = (%+v, %v), want ErrOutcomeUnknown", reply.result, reply.err)
	}
	if h.claims.Load() != 1 {
		t.Fatalf("claims = %d, want 1", h.claims.Load())
	}
	select {
	case extra := <-peer2.received:
		t.Fatalf("replayed patch onto replacement generation: %v", extra)
	case <-time.After(150 * time.Millisecond):
	}
}
