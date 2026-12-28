package integration_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type stopReservation struct {
	request sessionpub.ExecutionRequest
	actor   uuid.UUID
}

type stopAuthority struct {
	clientLease[stopReservation]
	originalFence string
	gate          *pausedClientCheck
}

func reserveStop(execution domain.Execution) stopReservation {
	return stopReservation{
		request: sessionpub.ExecutionRequest{Invocation: clientInvocation(execution.TenantID, execution.WorkspaceID), ExecutionID: execution.ID},
		actor:   execution.Initiator,
	}
}

func newStopAuthority(r stopReservation) *stopAuthority {
	a := &stopAuthority{originalFence: r.request.WorkerFence}
	a.publish(r)
	return a
}

func (a *stopAuthority) ResolveStop(ctx context.Context, req sessionpub.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	if req.WorkerFence != a.originalFence {
		return uuid.Nil(), nil, shared.Forbidden()
	}
	return a.ResolveInspect(ctx, req)
}

func (a *stopAuthority) ResolveInspect(ctx context.Context, req sessionpub.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	r := a.current.Load()
	verify, err := a.check(ctx, r, req == r.request, a.gate)
	if err != nil {
		return uuid.Nil(), nil, err
	}
	return r.actor, verify, nil
}

func TestWorkspaceOperationStopAcrossHolders(t *testing.T) {
	t.Parallel()
	entered := make(chan *linkv1.Command, 1)
	release := make(chan struct{})
	var kills, starts atomic.Int32
	srv, caller, peer := remoteOperations(t, func(p *linkPeer) {
		p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
			switch {
			case cmd.GetSpawn() != nil:
				starts.Add(1)
			case cmd.GetKill() != nil:
				if kills.Add(1) == 1 {
					entered <- cmd
					select {
					case <-release:
					case <-t.Context().Done():
					}
				}
			default:
				t.Error("stop sent an unrelated command")
			}
			return linkDefaultReply(cmd)
		}
	})
	original := linkLaunchExecution(t, srv, srv.WorkspaceID)
	r := reserveStop(original)
	remote := clientops.New(caller, nil, newStopAuthority(r))
	// Race the same dispatch on the two holders while the first reply is lost.
	gate := pauseCheck(2)
	authority := newStopAuthority(r)
	authority.gate = gate
	local := clientops.New(srv.executions, nil, authority)
	done := pauseClientCall(t, gate, local.StopExecution, r.request)
	want := sessionpub.ExecutionResult{ExecutionID: original.ID, Phase: public.ExecutionPhaseRunning}
	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	peer.dropAfter = 1
	first := runClientCall(ctx, remote.StopExecution, r.request)
	select {
	case cmd := <-entered:
		if cmd.GetExecutionId() != want.ExecutionID.String() || cmd.GetStartSequence() != original.BootSequence {
			t.Fatal("stop targeted another process or daemon run")
		}
	case reply := <-first:
		t.Fatal("stop did not directly notify the holder", reply.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, original.ID)
	if stored.Result != nil || !stored.SameAttempt(original) {
		t.Fatal("stop changed the durable outcome or identity")
	}
	close(gate.resume)
	if reply := checkedReply(t, gate, done); reply.err != nil || reply.result != want {
		t.Fatalf("concurrent stop: %+v, %v", reply.result, reply.err)
	}
	close(release)
	if reply := <-first; reply.err != nil || reply.result != want {
		t.Fatalf("lost holder reply changed the durable evidence: %+v, %v", reply.result, reply.err)
	}
	if got, err := remote.StopExecution(ctx, r.request); err != nil || got != want {
		t.Fatalf("repeated stop: %+v, %v", got, err)
	}
	if peer.calls != 1 || peer.reply == nil || peer.last.GetTarget().GetHolderId() != srv.Receiver.Holder.String() || starts.Load() != 1 || kills.Load() != 1 {
		t.Fatalf("expected one direct stop: forwards=%d starts=%d stops=%d", peer.calls, starts.Load(), kills.Load())
	}
	// A new explicit stop has a different dispatch, not a retry of the first.
	next := r
	next.request.InstanceID, next.request.DispatchID = uuid.NewV7().String(), uuid.NewV7().String()
	authority.publish(next)
	if got, err := local.StopExecution(ctx, next.request); err != nil || got != want || kills.Load() != 2 || starts.Load() != 1 {
		t.Fatalf("new stop: result=%+v err=%v starts=%d kills=%d", got, err, starts.Load(), kills.Load())
	}
}

func TestWorkspaceOperationStopCannotChangeHolder(t *testing.T) {
	t.Parallel()
	var kills atomic.Int32
	srv, caller, peer := remoteOperations(t, func(p *linkPeer) {
		p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
			if cmd.GetKill() != nil {
				kills.Add(1)
			}
			return linkDefaultReply(cmd)
		}
	})
	original := linkLaunchExecution(t, srv, srv.WorkspaceID)
	r := reserveStop(original)
	peer.capture = true
	got, err := clientops.New(caller, nil, newStopAuthority(r)).StopExecution(t.Context(), r.request)
	want := sessionpub.ExecutionResult{ExecutionID: original.ID, Phase: public.ExecutionPhaseRunning}
	if err != nil || got != want || peer.calls != 1 || peer.last.GetTarget().GetHolderId() != srv.Receiver.Holder.String() {
		t.Fatalf("missing stop for the original holder: %+v, %v", got, err)
	}
	changed := proto.CloneOf(peer.last)
	changed.Target.HolderId = uuid.NewV7().String()
	_, err = peer.HolderServiceClient.ForwardCall(t.Context(), changed)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
	// Even the original envelope must recheck membership on arrival.
	srv.tenants.removeMember(original.TenantID, original.Initiator)
	_, err = peer.HolderServiceClient.ForwardCall(t.Context(), peer.last)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
	stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, original.ID)
	if kills.Load() != 0 || stored.Result != nil {
		t.Fatal("rejected forward reached the daemon or changed the committed outcome")
	}
}

func TestWorkspaceOperationStopPreservesExitAndOutput(t *testing.T) {
	for _, timing := range []string{"before exit", "after exit"} {
		t.Run(timing, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, false)
			r := reserveStop(p.execution)
			operations := clientops.New(p.svc, nil, newStopAuthority(r))
			ctx := t.Context()
			reads := 0
			p.link.onRead = func() { reads++ }
			wantKills := 0
			if timing == "before exit" {
				wantKills = 1
				got, err := operations.StopExecution(ctx, r.request)
				if err != nil || got != (sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseRunning}) {
					t.Fatalf("a stop request does not prove exit: %+v, %v", got, err)
				}
			}
			p.complete(t, domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(17)), StdoutOffset: new(int64(4))})
			checkExit := func(got sessionpub.ExecutionResult, err error) {
				t.Helper()
				if err != nil || got.ExecutionID != p.execution.ID || got.Phase != public.ExecutionPhaseFinished || got.ExitCode == nil || *got.ExitCode != 17 || got.Signal != "" {
					t.Fatalf("changed the confirmed outcome: %+v, %v", got, err)
				}
			}
			checkExit(operations.StopExecution(ctx, r.request))
			checkExit(operations.InspectExecution(ctx, r.request))
			if reads != 0 {
				t.Fatal("stop or inspection read output")
			}
			read := reserveOutput(r.request, r.actor, 2)
			var output outputAuthority
			output.publish(read)
			got, err := clientops.New(p.svc, nil, &output).ReadOutput(ctx, read.request)
			checkExit(got.Execution, err)
			if out := got.Output; !out.Valid() || !out.Stdout.EOF || string(out.Stdout.Data) != "cd" {
				t.Fatal("stop discarded the output or the read offset")
			}
			stored := p.storedExecution(t, p.tenantID, p.execution.ID)
			if !stored.SameAttempt(p.execution) || len(p.daemon.spawns) != 1 || len(p.daemon.kills) != wantKills {
				t.Fatal("a late stop replaced the execution or sent another command")
			}
		})
	}
}

func TestWorkspaceOperationStopHandoffAfterCommit(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, false)
	r := reserveStop(p.execution)
	authority := newStopAuthority(r)
	operations := clientops.New(p.svc, nil, authority)
	next := r

	next.request.WorkerFence = strings.Repeat("b", 64)
	p.daemon.onKill = func(req process.KillRequest) {
		if req.ExecutionID != p.execution.ID {
			t.Fatal("kill targeted another execution")
		}
		authority.publish(next)
	}
	if got, err := operations.StopExecution(t.Context(), r.request); err == nil || got != (sessionpub.ExecutionResult{}) {
		t.Fatal("the old worker received evidence after handoff")
	}
	got, err := operations.InspectExecution(t.Context(), next.request)
	want := sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseRunning}
	if err != nil || got != want || len(p.daemon.kills) != 1 || len(p.daemon.spawns) != 1 {
		t.Fatalf("handoff lost or replayed the stop: %+v, %v", got, err)
	}
}

func TestWorkspaceOperationStopRequiresCurrentAccess(t *testing.T) {
	for _, change := range []string{"different actor", "suspended tenant", "removed member", "revoked at dispatch", "lost worker"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, true)
			r := reserveStop(p.execution)
			authority := newStopAuthority(r)
			operations := clientops.New(p.svc, nil, authority)
			var reply clientReply[sessionpub.ExecutionResult]
			switch change {
			case "revoked at dispatch", "lost worker":
				gate := pauseCheck(2)
				authority.gate = gate
				done := pauseClientCall(t, gate, operations.StopExecution, r.request)
				if change == "lost worker" {
					r.request.WorkerFence = strings.Repeat("b", 64)
					authority.publish(r)
				} else {
					p.tenants.removeMember(p.execution.TenantID, p.execution.Initiator)
				}
				close(gate.resume)
				reply = <-done
			default:
				switch change {
				case "different actor":
					r.actor = uuid.NewV7()
				case "suspended tenant":
					p.tenants.tenant.SuspendedAt = &p.now
				case "removed member":
					p.tenants.removeMember(p.execution.TenantID, p.execution.Initiator)
				}
				authority.publish(r)
				reply.result, reply.err = operations.StopExecution(t.Context(), r.request)
			}
			stored := p.storedExecution(t, p.tenantID, p.execution.ID)
			_ = apperrtest.RequireCode(t, reply.err, authctx.CodeForbidden)
			if reply.result != (sessionpub.ExecutionResult{}) || stored.Result != nil || len(p.daemon.kills) != 0 {
				t.Fatal("unauthorized stop exposed evidence or reached the daemon")
			}
			if change == "removed member" || change == "revoked at dispatch" {
				got, err := operations.InspectExecution(t.Context(), r.request)
				_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
				if got != (sessionpub.ExecutionResult{}) {
					t.Fatal("inspection exposed evidence to a removed member")
				}
				read := reserveOutput(r.request, r.actor, 0)
				var output outputAuthority
				output.publish(read)
				ranges, err := clientops.New(p.svc, nil, &output).ReadOutput(t.Context(), read.request)
				_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
				if !emptyOutput(ranges) {
					t.Fatal("output exposed evidence to a removed member")
				}
				ctx := authctxtest.WithCustomer(t.Context(), stored.Initiator, p.tenantID, public.PermUse)
				_, err = p.workspaceCase.svc.GetExecution(ctx, p.ID, stored.ID.String())
				_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
				view, err := p.workspaceCase.svc.GetExecution(tenantMember(t.Context(), p.tenantID), p.ID, stored.ID.String())
				if err != nil || view.ID != stored.ID.String() || view.Phase != public.ExecutionPhaseRunning {
					t.Fatalf("another member lost summary access: %v", err)
				}
			}
		})
	}
}
