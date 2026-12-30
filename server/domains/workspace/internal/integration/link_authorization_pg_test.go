package integration_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type queuedMembers struct {
	spi.MemberReader
	locks     atomic.Int32
	occupied  chan struct{}
	release   chan struct{}
	preflight func()
}

func (m *queuedMembers) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	if m.locks.Add(1) == 1 {
		close(m.occupied)
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-m.release:
		}
	}
	return m.MemberReader.LockMemberForPermissionTx(ctx, tx, actor, required)
}

func (m *queuedMembers) HasMemberPermissionTx(ctx context.Context, r db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	allowed, err := m.MemberReader.HasMemberPermissionTx(ctx, r, actor, required)
	// Capture the successful preflight before allowing membership to change.
	// A stale write must still be refused under the send lock.
	if m.locks.Load() == 2 && err == nil && allowed {
		m.preflight()
	}
	return allowed, err
}

func TestQueuedForwardedInputLosesMembership(t *testing.T) {
	t.Parallel()
	var writes atomic.Int32
	srv, caller, peer := remoteOperations(t, func(p *linkPeer) {
		p.capabilities = []string{"pty", "exec_v1"}
		p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
			if cmd.GetWriteStdin() != nil {
				writes.Add(1)
				if string(cmd.GetWriteStdin().GetData()) != "first" {
					t.Error("a revoked write reached the daemon")
				}
			}
			return linkDefaultReply(cmd)
		}
	})
	ctx, cancel := context.WithTimeout(srv.Member(t.Context()), linkWaitTimeout)
	defer cancel()
	info, err := caller.SpawnProcess(ctx, srv.WorkspaceID, public.CommandSpec{Script: "cat"})
	if err != nil {
		t.Fatal(err)
	}
	original, err := caller.LookupProcess(ctx, info.ProcessKey)
	if err != nil {
		t.Fatal(err)
	}
	owner := srv.Member(ctx)
	other, err := srv.executions.SpawnProcess(owner, srv.WorkspaceID, public.CommandSpec{Script: "cat"})
	if err != nil || other.Initiator == original.Initiator {
		t.Fatal("expected a separate writer on the same link", err)
	}
	ready := make(chan struct{})
	gate := &queuedMembers{MemberReader: srv.executions.Members, occupied: make(chan struct{}), release: make(chan struct{}), preflight: sync.OnceFunc(func() { close(ready) })}
	srv.executions.Members = gate
	resume := sync.OnceFunc(func() { close(gate.release) })
	defer resume()
	first := make(chan error, 1)
	go func() { first <- srv.executions.SendInput(owner, other.ProcessKey, []byte("first"), false) }()
	select {
	case <-gate.occupied:
	case e := <-first:
		t.Fatal("first write did not hold the send lock", e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	calls := peer.calls
	queued := make(chan error, 1)
	go func() { queued <- caller.SendInput(ctx, info.ProcessKey, []byte("second"), false) }()
	select {
	case <-ready:
	case e := <-queued:
		t.Fatal("queued call missed holder preflight", e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	srv.tenants.removeMember(original.TenantID, original.Initiator)
	_, accessErr := caller.ForwardAccessFor(ctx, srv.TenantID, srv.WorkspaceID)
	_ = apperrtest.RequireCode(t, accessErr, authctx.CodeForbidden)
	if writes.Load() != 0 {
		t.Fatal("a write reached the daemon while the send lock was held")
	}
	resume()
	if e := <-first; e != nil {
		t.Fatal("authorized write failed", e)
	}
	if e := <-queued; !errors.Is(e, public.ErrOutcomeUnknown) || peer.calls != calls+1 || peer.reply != nil || writes.Load() != 1 {
		t.Fatalf("revoked input: error=%v, calls=%d, writes=%d", e, peer.calls-calls, writes.Load())
	}
}

func TestQueuedLocalInputLosesMembershipPreservesForbidden(t *testing.T) {
	t.Parallel()
	var writes atomic.Int32
	srv, _, _ := remoteOperations(t, func(p *linkPeer) {
		p.capabilities = []string{"pty", "exec_v1"}
		p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
			if cmd.GetWriteStdin() != nil {
				writes.Add(1)
				if string(cmd.GetWriteStdin().GetData()) != "first" {
					t.Error("a revoked write reached the daemon")
				}
			}
			return linkDefaultReply(cmd)
		}
	})
	ctx, cancel := context.WithTimeout(srv.Member(t.Context()), linkWaitTimeout)
	defer cancel()
	info, err := srv.executions.SpawnProcess(ctx, srv.WorkspaceID, public.CommandSpec{Script: "cat"})
	if err != nil {
		t.Fatal(err)
	}
	original, err := srv.executions.LookupProcess(ctx, info.ProcessKey)
	if err != nil {
		t.Fatal(err)
	}
	owner := srv.Member(ctx)
	other, err := srv.executions.SpawnProcess(owner, srv.WorkspaceID, public.CommandSpec{Script: "cat"})
	if err != nil || other.Initiator == original.Initiator {
		t.Fatal("expected a separate writer on the same link", err)
	}
	ready := make(chan struct{})
	signalReady := sync.OnceFunc(func() { close(ready) })
	var armed atomic.Bool
	origTx := srv.executions.Tx
	srv.executions.Tx = afterAccessTx{
		TenantTransactor: origTx,
		onAccess: func() {
			if armed.Load() {
				signalReady()
			}
		},
	}
	gate := &queuedMembers{
		MemberReader: srv.executions.Members,
		occupied:     make(chan struct{}),
		release:      make(chan struct{}),
		preflight:    func() {},
	}
	srv.executions.Members = gate
	resume := sync.OnceFunc(func() { close(gate.release) })
	defer resume()
	first := make(chan error, 1)
	go func() { first <- srv.executions.SendInput(owner, other.ProcessKey, []byte("first"), false) }()
	select {
	case <-gate.occupied:
	case e := <-first:
		t.Fatal("first write did not hold the send lock", e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	armed.Store(true)
	queued := make(chan error, 1)
	go func() { queued <- srv.executions.SendInput(ctx, info.ProcessKey, []byte("second"), false) }()
	select {
	case <-ready:
	case e := <-queued:
		t.Fatal("queued call missed preflight", e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	srv.tenants.removeMember(original.TenantID, original.Initiator)
	resume()
	if e := <-first; e != nil {
		t.Fatal("authorized write failed", e)
	}
	e := <-queued
	srv.executions.Tx = origTx
	_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
	if errors.Is(e, public.ErrWorkspaceOffline) || writes.Load() != 1 {
		t.Fatalf("revoked local input: error=%v, writes=%d", e, writes.Load())
	}
}

func TestMachineSpawnReceiptAfterRevocation(t *testing.T) {
	for _, mode := range []string{"ok", "failed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			n, in := connectSpawnNetwork(t, mode)
			srv := n.caller
			ctx := srv.Member(t.Context())
			peer := &observedPeer{HolderServiceClient: n.client(n.secret)}
			caller := srv.RemoteCaller(n.routes, link.Forwarder{Keyring: srv.keyring, RouteCurrent: n.routes.Current, Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{n.target.Holder: peer}})
			var before domain.Execution
			peer.after = func(err error) error {
				if mode == "failed" {
					rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeStartFailed)
				} else if err != nil {
					t.Fatal(err)
				}
				before = linkGetExecutionRecord(t, srv, srv.WorkspaceID, in.ExecutionID)
				if !before.SpawnMayHaveBeenSent || before.Result != nil || n.sends.Load() != 1 {
					t.Fatal("expected one claimed start")
				}
				srv.tenants.removeMember(before.TenantID, before.Initiator)
				return err
			}
			got, err := caller.Launch(ctx, in)
			_, accessErr := caller.ForwardAccessFor(ctx, srv.TenantID, srv.WorkspaceID)
			_ = apperrtest.RequireCode(t, accessErr, authctx.CodeForbidden)
			if ae := apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown); ae.Retryable || errors.Is(err, public.ErrStartFailed) || errors.Is(err, process.ErrNotSent) {
				t.Fatal("revoked caller received a definite or retryable verdict")
			}
			if peer.calls != 1 || n.sends.Load() != 1 || !got.SpawnMayHaveBeenSent || !got.SameAttempt(before) || linkGetExecutionRecord(t, srv, srv.WorkspaceID, in.ExecutionID) != before {
				t.Fatal("late receipt changed dispatch evidence or retried the start")
			}
		})
	}
}

func TestMachineHolderDropsRevokedStartReply(t *testing.T) {
	for _, path := range []string{"local", "forwarded"} {
		for _, status := range []linkv1.ReplyStatus{linkv1.ReplyStatus_REPLY_STATUS_OK, linkv1.ReplyStatus_REPLY_STATUS_START_FAILED} {
			t.Run(path+"/"+status.String(), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
				defer cancel()
				dispatched, resume := make(chan struct{}), make(chan struct{})
				var sends atomic.Int32
				srv, caller, peer := remoteOperations(t, func(p *linkPeer) {
					p.capabilities = []string{"pty", "exec_v1"}
					p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
						if cmd.GetSpawn() == nil {
							return linkDefaultReply(cmd)
						}
						if sends.Add(1) == 1 {
							close(dispatched)
						}
						select {
						case <-ctx.Done():
							return nil
						case <-resume:
							return linkStatusReply(status)
						}
					}
				})
				var verdict error
				observer := &observedPeer{HolderServiceClient: peer.HolderServiceClient, after: func(err error) error { verdict = err; return err }}
				if path == "local" {
					caller = srv.executions
				} else {
					peer.HolderServiceClient = observer
				}
				in := srv.Attempt("once")
				done := make(chan error, 1)
				go func() { _, err := caller.Launch(srv.Member(ctx), in); done <- err }()
				select {
				case <-dispatched:
				case err := <-done:
					t.Fatal("no start reached the daemon", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				before := linkGetExecutionRecord(t, srv, srv.WorkspaceID, in.ExecutionID)
				srv.tenants.removeMember(before.TenantID, before.Initiator)
				close(resume)
				err := <-done
				if ae := apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown); ae.Retryable || errors.Is(err, public.ErrStartFailed) || errors.Is(err, process.ErrNotSent) {
					t.Fatal("lost access disclosed a definite start result")
				}
				if path == "forwarded" {
					rpckittest.RequireCode(t, verdict, connect.CodeFailedPrecondition, public.CodeOutcomeUnknown)
					if observer.calls != 1 {
						t.Fatal("unexpected forwarding count", observer.calls)
					}
				}
				if sends.Load() != 1 || !before.SpawnMayHaveBeenSent || before.Result != nil || linkGetExecutionRecord(t, srv, srv.WorkspaceID, in.ExecutionID) != before {
					t.Fatal("unexpected retry or change to the original attempt")
				}
			})
		}
	}
}
