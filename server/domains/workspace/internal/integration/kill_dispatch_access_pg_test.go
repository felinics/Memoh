package integration_test

import (
	"context"
	"testing"
	"time"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// The credential is the last PostgreSQL row locked before the Redis stop.
func (p *workspaceCase) revokeDuringSourceLock(t *testing.T, stop func() error) {
	t.Helper()
	ctx := t.Context()
	tx, err := p.db.OpenSuperuser(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT id FROM public.ws_workspace_credentials WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, p.tenantID, p.credentialID.UUID()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- stop() }()
	awaitLockWait(ctx, t, p.db.OpenSuperuser(t))
	p.tenants.removeMember(p.tenantID, p.memberID)
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	_ = apperrtest.RequireCode(t, <-done, authctx.CodeForbidden)
}

func TestKillRechecksMembershipAfterRegistrationLock(t *testing.T) {
	for _, entry := range []string{"customer", "Go handle"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			member, cancel := context.WithTimeout(p.dispatchMember(t), 5*time.Second)
			defer cancel()
			info, err := p.svc.SpawnProcess(tenantMember(t.Context(), p.tenantID), p.ID, public.CommandSpec{Script: "cat"})
			if err != nil || len(p.daemon.spawns) != 1 {
				t.Fatalf("expected one dispatch: %v", err)
			}
			var kill func(context.Context) error
			if entry == "customer" {
				h := transport.NewHandler(p.svc, p.svc.processService)
				req := &pb.KillProcessRequest{WorkspaceId: p.ID.String(), ExecutionId: info.ExecutionID.String()}
				kill = func(ctx context.Context) error {
					reply, err := h.KillProcess(ctx, req)
					if reply != nil {
						t.Error("denied stop returned process details")
					}
					return err
				}
			} else {
				ws, err := p.svc.Open(member, p.ID)
				if err != nil {
					t.Fatal(err)
				}
				handle, err := ws.Attach(member, info.ExecutionID, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer handle.Detach()
				kill = handle.Kill
			}
			_ = apperrtest.RequireCode(t, kill(t.Context()), authctx.CodeUnauthenticated)
			p.removeDuringDispatch(t, func() error { return kill(member) })
			p.tenants.restoreMember(p.tenantID, p.memberID)
			p.revokeDuringSourceLock(t, func() error { return kill(member) })
			got := p.storedExecution(t, p.tenantID, p.daemon.spawns[0].ExecutionID)
			if got.Result != nil || p.terminalRecord(t, got.ID).ToolRevoked || len(p.daemon.kills) != 0 || p.events.Len() != 0 {
				t.Fatal("denied stop changed the execution or reached the daemon")
			}

			p.tenants.restoreMember(p.tenantID, p.memberID)
			p.daemon.onKill = func(req process.KillRequest) {
				if req.ExecutionID != info.ExecutionID || req.TenantID != got.TenantID || req.WorkspaceID != got.WorkspaceID ||
					req.CredentialID != got.CredentialID || req.BootSequence != got.BootSequence || !p.terminalRecord(t, req.ExecutionID).ToolRevoked {
					t.Error("stop was not committed before the notification")
				}
				p.tenants.removeMember(p.tenantID, p.memberID)
			}
			_ = apperrtest.RequireCode(t, kill(member), authctx.CodeForbidden)
			after := p.storedExecution(t, p.tenantID, info.ExecutionID)
			if !after.SameAttempt(got) || !after.ToolRevoked || after.Result != nil || len(p.daemon.kills) != 1 || p.events.Len() != 0 {
				t.Fatal("revocation during delivery lost, replayed or settled the pending stop")
			}
		})
	}
}

func TestRemovedMemberCannotCancelAnUnsentExecution(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	member, cancel := context.WithTimeout(p.dispatchMember(t), 5*time.Second)
	defer cancel()
	id := domain.NewExecutionID()
	p.storeUnsent(t, id)
	before := p.storedExecution(t, p.tenantID, id)
	stop := func() error {
		reply, err := p.svc.RequestKill(member, spi.ProcessKey{WorkspaceID: before.WorkspaceID, ExecutionID: before.ID})
		if reply != (spi.ProcessInfo{}) {
			t.Error("denied cancellation returned process details")
		}
		return err
	}
	p.removeDuringDispatch(t, stop)
	p.tenants.restoreMember(p.tenantID, p.memberID)
	p.revokeDuringSourceLock(t, stop)
	got := p.storedExecution(t, p.tenantID, id)
	if !got.SameAttempt(before) || got.SpawnMayHaveBeenSent || got.Result != nil || got.ToolRevoked || p.events.Len() != 0 || len(p.daemon.kills) != 0 {
		t.Fatal("revoked member canceled an unclaimed execution")
	}
}
