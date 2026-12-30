package integration_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type deliveryMemberWait struct {
	*fakeTenants
	armed    atomic.Bool
	timedOut atomic.Bool
}

type pausedClientCheck struct {
	remaining       atomic.Int32
	resolved        atomic.Bool
	entered, resume chan struct{}
}

type clientReply[T any] struct {
	result T
	err    error
}

func (w *deliveryMemberWait) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	if w.armed.Swap(false) {
		<-ctx.Done()
		w.timedOut.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
		return false, ctx.Err()
	}
	return w.fakeTenants.LockMemberForPermissionTx(ctx, tx, actor, required)
}

func pauseCheck(n int32) *pausedClientCheck {
	gate := &pausedClientCheck{entered: make(chan struct{}), resume: make(chan struct{})}
	gate.remaining.Store(n)
	return gate
}

func (a *pausedClientCheck) pause(ctx context.Context, matches func() bool) error {
	if a != nil && a.remaining.Add(-1) == 0 {
		close(a.entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.resume:
			a.resolved.Store(ctx.Err() == nil && matches())
		}
	}
	return ctx.Err()
}

func runClientCall[Q, R any](ctx context.Context, call func(context.Context, Q) (R, error), request Q) <-chan clientReply[R] {
	done := make(chan clientReply[R], 1)
	go func() {
		result, err := call(ctx, request)
		done <- clientReply[R]{result: result, err: err}
	}()
	return done
}

func pauseClientCall[Q, R any](t *testing.T, gate *pausedClientCheck, call func(context.Context, Q) (R, error), request Q) <-chan clientReply[R] {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	t.Cleanup(cancel)
	done := runClientCall(ctx, call, request)
	select {
	case <-gate.entered:
	case reply := <-done:
		t.Fatal("operation missed the session check", reply.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return done
}

func checkedReply[R any](t *testing.T, gate *pausedClientCheck, done <-chan clientReply[R]) clientReply[R] {
	t.Helper()
	reply := <-done
	if !gate.resolved.Load() {
		t.Fatal("session check timed out or lost the original dispatch")
	}
	return reply
}

// Keep the worker and command valid while the workspace changes under the send lock.
func pauseClientSend(t *testing.T, links *link.Service, holder, caller *process.Service, authority *startAuthority) (*clientops.Handler, <-chan clientReply[sessionpub.ExecutionResult]) {
	t.Helper()
	// Local resolution, post-probe verification and dispatch claim precede
	// the holder's verification under the send lock.
	if caller == holder {
		authority.gate = pauseCheck(4)
	} else {
		authority.gate = pauseCheck(1)
	}
	handler := holderOperations(links, holder, authority)
	operations := handler
	if caller != holder {
		operations = clientops.New(caller, nil, &startAuthority{clientLease: authority.clientLease})
	}
	return handler, pauseClientCall(t, authority.gate, operations.StartExecution, authority.current.Load().request)
}

func TestWorkspaceOperationLosesStartBehindExecutionLock(t *testing.T) {
	for _, path := range []string{"local", "forwarded"} {
		for _, change := range []string{"handoff", "drain"} {
			t.Run(path+"/"+change, func(t *testing.T) {
				t.Parallel()
				srv, remote, peer := startClientLink(t)
				caller := srv.executions
				if path == "forwarded" {
					caller = remote
				}
				observer := srv.db.OpenSuperuser(t)
				id := public.NewExecutionID()
				r := reserveClientAttempt(srv.TenantID, srv.WorkspaceID, id)
				authority := newStartAuthority(r)
				handler, done := pauseClientSend(t, srv.links, srv.executions, caller, authority)
				gate := authority.gate
				// Take the row after the first target check. Do not change the
				// worker until the holder has resolved it and is waiting again.
				err := srv.app.WithinTenantTx(t.Context(), srv.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
					if _, err := caller.Store.LockRegistration(ctx, tx, srv.TenantID, srv.WorkspaceID); err != nil {
						return err
					}
					close(gate.resume)
					awaitLockWait(ctx, t, observer)
					if change == "drain" {
						handler.Drain()
					} else {
						r.request.WorkerFence = strings.Repeat("b", 64)
						authority.publish(r)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				reply := checkedReply(t, gate, done)
				peer.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
				if peer.next(t).GetHeartbeat() == nil || !linkGetExecutionRecord(t, srv, srv.WorkspaceID, id).SpawnMayHaveBeenSent {
					t.Fatal("the stale holder sent a command or released its claim")
				}
				if path == "forwarded" && change == "drain" {
					// The requester is still authorized but has no proof of non-delivery.
					if reply.err != nil || reply.result != (sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseStartUnconfirmed}) {
						t.Fatalf("remote drain changed the uncertain outcome: %+v", reply)
					}
				} else if reply.err == nil || reply.result != (sessionpub.ExecutionResult{}) {
					t.Fatalf("inactive caller received evidence: %+v", reply)
				}
				if change == "handoff" && authority.rejected.Load() == 0 {
					t.Fatal("the old worker fence was never checked after the lock wait")
				}
			})
		}
	}
}

func TestWorkspaceOperationLosesAccessDuringSessionCheck(t *testing.T) {
	for _, path := range []string{"local", "forwarded"} {
		for _, change := range []string{"membership", "disable and enable"} {
			t.Run(path+"/"+change, func(t *testing.T) {
				t.Parallel()
				srv, remote, peer := startClientLink(t)
				caller := srv.executions
				if path == "forwarded" {
					caller = remote
				}
				id := public.NewExecutionID()
				r := reserveClientAttempt(srv.TenantID, srv.WorkspaceID, id)
				authority := newStartAuthority(r)
				_, done := pauseClientSend(t, srv.links, srv.executions, caller, authority)
				gate := authority.gate
				stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id)
				if !stored.SpawnMayHaveBeenSent {
					t.Fatal("holder did not claim the start before checking the session")
				}
				if change == "membership" {
					srv.tenants.removeMember(stored.TenantID, stored.Initiator)
				} else {
					for _, step := range []domain.Change{domain.Disable, domain.Enable} {
						if _, err := srv.API.ChangeWorkspace(srv.Member(t.Context()), srv.WorkspaceID, step, ""); err != nil {
							t.Fatal(err)
						}
					}
				}
				close(gate.resume)
				reply := checkedReply(t, gate, done)
				// Drain the ordered stream through a heartbeat, not a snapshot of the receive queue.
				peer.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
				if peer.next(t).GetHeartbeat() == nil || reply.err == nil || reply.result != (sessionpub.ExecutionResult{}) || !linkGetExecutionRecord(t, srv, srv.WorkspaceID, id).SpawnMayHaveBeenSent {
					t.Fatalf("revoked start reached the daemon, exposed evidence or lost its claim: %+v", reply)
				}
			})
		}
	}
}

func TestHolderDropsReplyAfterMemberRemovalWithoutClosingLink(t *testing.T) {
	t.Parallel()
	testHolderDropsReply(t, nil)
}

func TestHolderDropsReplyAfterMemberTimeoutWithoutClosingLink(t *testing.T) {
	t.Parallel()
	wait := &deliveryMemberWait{}
	testHolderDropsReply(t, wait)
	if !wait.timedOut.Load() {
		t.Fatal("holder did not time out waiting for membership at delivery")
	}
}

func testHolderDropsReply(t *testing.T, wait *deliveryMemberWait) {
	t.Helper()
	f, tenant := newFixture(t), uuid.NewV7()
	f.tenants.tenant.ID = iampub.TenantIDFromUUID(tenant)
	ws := f.registerWorkspace(t, tenant)
	id := ws.ID
	ctx := authctxtest.WithCustomer(t.Context(), f.memberID, tenant, public.PermUse)
	routes := terminalRouteTable(t)
	if wait != nil {
		wait.fakeTenants = f.tenants
		f.svc.processService.Members = wait
	}
	forward := f.terminalForwarder(routes)
	holder, peer, _ := startTerminalHolder(t, f, ws, routes, forward)
	guest := holder.connect(t, "shell", []string{"pty", "exec_v1", "files_v3"})
	execution, _ := linkCommand(t, guest, func() (domain.Execution, error) {
		return holder.Launch(ctx, process.LaunchInput{
			TenantID: tenant, WorkspaceID: id, ExecutionID: domain.NewExecutionID(), Script: "cat",
		})
	})
	route, ok, err := routes.Lookup(ctx, tenant, id)
	if err != nil || !ok {
		t.Fatal("missing route", err)
	}
	req := process.WriteRequest{TenantID: tenant, WorkspaceID: id, ExecutionID: execution.ID, BootSequence: execution.BootSequence, CredentialID: ws.credentialID, WriteID: uuid.NewV7(), Data: []byte("once")}
	done := make(chan error, 1)
	var outcome domain.WriteOutcome
	go func() {
		var e error
		outcome, e = forward.WriteStdin(ctx, route, req)
		done <- e
	}()
	cmd := guest.next(t).GetCommand()
	if cmd.GetWriteStdin().GetWriteId() != req.WriteID.String() || !bytes.Equal(cmd.GetWriteStdin().GetData(), req.Data) {
		t.Fatal("expected the original input")
	}
	if wait != nil {
		wait.armed.Store(true)
	} else {
		f.tenants.removeMember(tenant, f.memberID)
	}
	reply := linkDefaultReply(cmd)
	reply.CommandId = cmd.GetId()
	guest.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: reply}})
	select {
	case err = <-done:
		if err != nil || outcome != domain.WriteUnknown || peer.reply != nil || peer.calls != 1 {
			t.Fatal("holder returned a reply after a failed access check or replayed input", outcome, peer.calls, err)
		}
	case <-time.After(linkWaitTimeout):
		t.Fatal("forwarded input did not finish")
	}
	guest.barrier(t)
}
