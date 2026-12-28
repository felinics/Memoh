package integration_test

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	service "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestKillWithoutCallerLeavesExecutionUnchanged(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	unsent := domain.NewExecutionID()
	p.storeUnsent(t, unsent)
	sent := p.start(t)
	for _, id := range []domain.ExecutionID{unsent, sent} {
		_, err := p.svc.RequestKill(t.Context(), spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: id})
		_ = apperrtest.RequireCode(t, err, authctx.CodeUnauthenticated)
		got := p.storedExecution(t, p.tenantID, id)
		if got.Result != nil || len(p.daemon.kills) != 0 || p.events.Len() != 0 {
			t.Fatalf("unauthenticated stop changed execution %s or reached the daemon", id)
		}
	}
}

func TestKillFollowsWhetherTheSpawnMayHaveBeenSent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sent       bool
		killErr    error
		wantKills  int
		wantResult domain.Result
		wantEvents int
	}{
		"never sent":            {wantResult: domain.ResultCanceled, wantEvents: 1},
		"may have been sent":    {sent: true, wantKills: 1},
		"daemon is not present": {sent: true, killErr: service.ErrNotConnected, wantKills: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			id := domain.NewExecutionID()
			if tc.sent {
				p.launchExecution(t, p.tenantID, p.ID, id)
			} else {
				p.storeUnsent(t, id)
			}
			before := p.storedExecution(t, p.tenantID, id)
			if before.SpawnMayHaveBeenSent != tc.sent {
				t.Fatal("unexpected dispatch evidence before the request")
			}
			sends := len(p.daemon.spawns)
			var revokedBeforeSend bool
			p.daemon.killErr = tc.killErr
			p.daemon.onKill = func(req service.KillRequest) {
				revokedBeforeSend = p.terminalRecord(t, id).ToolRevoked
				if req.ExecutionID != id || req.WorkspaceID != p.ID || req.BootSequence != p.daemon.bootSequence {
					t.Errorf("kill = %+v", req)
				}
			}
			key := spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: id}
			if _, err := p.svc.RequestKill(tenantMember(t.Context(), p.tenantID), key); err != nil {
				t.Fatalf("RequestKill: %v", err)
			}
			got := p.storedExecution(t, p.tenantID, id)
			requireResult(t, got, tc.wantResult)
			if tc.wantKills > 0 && !revokedBeforeSend {
				t.Fatal("tool access was not revoked before sending kill")
			}
			if len(p.daemon.spawns) != sends || len(p.daemon.kills) != tc.wantKills || p.events.Len() != tc.wantEvents {
				t.Fatalf("spawns=%d kills=%d events=%d, want %d/%d/%d",
					len(p.daemon.spawns), len(p.daemon.kills), p.events.Len(), sends, tc.wantKills, tc.wantEvents)
			}
			p.requireNoJobs(t)
		})
	}
}

func TestKillBetweenBootLookupAndSendPreventsTheSpawn(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := domain.NewExecutionID()
	p.daemon.onBoot = func() {
		p.storeUnsent(t, id)
		if _, err := p.svc.RequestKill(tenantMember(t.Context(), p.tenantID), spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: id}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), service.LaunchInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id, Script: "never",
	})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if got != (domain.Execution{}) {
		t.Fatal("reused canceled identity")
	}
	requireResult(t, p.storedExecution(t, p.tenantID, id), domain.ResultCanceled)
	if len(p.daemon.spawns) != 0 || len(p.daemon.kills) != 0 || p.events.Len() != 1 {
		t.Fatal("cancellation before dispatch must only publish one result")
	}
	p.requireNoJobs(t)
}

func TestRepeatedKillAsksAgainOnlyWhileThereIsNoResult(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := p.start(t)
	ctx := tenantMember(t.Context(), p.tenantID)
	key := spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: id}
	for range 2 {
		if _, err := p.svc.RequestKill(ctx, key); err != nil {
			t.Fatalf("RequestKill: %v", err)
		}
	}
	if len(p.daemon.kills) != 2 {
		t.Fatalf("kills = %d, want 2", len(p.daemon.kills))
	}
	code := int32(0)
	if _, err := p.svc.RecordExit(t.Context(), service.RecordExitInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: id, BootSequence: p.daemon.bootSequence, EventID: "evt_exit",
		Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &code},
	}); err != nil {
		t.Fatalf("RecordExit: %v", err)
	}
	if _, err := p.svc.RequestKill(ctx, key); err != nil {
		t.Fatalf("RequestKill after exit: %v", err)
	}
	requireResult(t, p.storedExecution(t, p.tenantID, id), domain.ResultExit)
	if len(p.daemon.kills) != 2 {
		t.Fatal("a finished execution was killed again")
	}
}

func TestKillIsScopedToTheTenant(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := p.start(t)
	_, err := p.svc.RequestKill(tenantMember(t.Context(), uuid.NewV7()), spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: id})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(p.daemon.kills) != 0 || p.terminalRecord(t, id).ToolRevoked {
		t.Fatal("another tenant killed the execution")
	}
}
