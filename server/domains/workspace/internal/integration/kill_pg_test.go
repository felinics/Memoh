package integration_test

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	service "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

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
			f, tenantID := p.fixture, p.tenantID
			id := domain.NewTerminalID()
			if tc.sent {
				f.createTerminal(t, tenantID, p.ID, id)
				f.setSpawnState(t, id, true, false)
			} else {
				p.storeUnsent(t, id)
			}
			sends := len(f.daemon.spawns)
			f.daemon.killErr = tc.killErr
			got, err := f.svc.KillProcess(t.Context(), f.storedTerminal(t, tenantID, id))
			if err != nil || !got.KillRequested {
				t.Fatalf("KillTerminal = (%+v, %v), want a stored kill request", got, err)
			}
			requireResult(t, got, tc.wantResult)
			requireResult(t, f.storedTerminal(t, tenantID, id), tc.wantResult)
			if len(f.daemon.kills) != tc.wantKills || f.events.Len() != tc.wantEvents {
				t.Fatalf("kills = %d, events = %d, want %d and %d", len(f.daemon.kills), f.events.Len(), tc.wantKills, tc.wantEvents)
			}
			repeated := f.storedTerminal(t, tenantID, id)
			requireResult(t, repeated, tc.wantResult)
			if !repeated.KillRequested || len(f.daemon.spawns) != sends || f.events.Len() != tc.wantEvents {
				t.Fatal("a read changed the killed command")
			}
			f.requireNoJobs(t)
		})
	}
}

func TestKillRequestIsStoredBeforeTheDaemonIsAsked(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	id := domain.NewTerminalID()
	f.createTerminal(t, tenantID, w.ID, id)
	var stored bool
	f.daemon.onKill = func(req service.KillRequest) {
		stored = f.storedTerminal(t, tenantID, id).KillRequested
		if req.TerminalID != id || req.WorkspaceID != w.ID || req.BootSequence != f.daemon.bootSequence {
			t.Errorf("kill = %+v", req)
		}
	}
	if _, err := f.svc.KillProcess(t.Context(), f.storedTerminal(t, tenantID, id)); err != nil {
		t.Fatalf("KillTerminal: %v", err)
	}
	if !stored {
		t.Fatal("the daemon was asked before the kill request was stored")
	}
}

// While the first caller looks up the route, another caller stores the same ID
// and is canceled before it can send. The first caller must respect that result.
func TestKillBetweenBootLookupAndSendPreventsTheSpawn(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := domain.NewTerminalID()
	p.daemon.onBoot = func() {
		p.storeUnsent(t, id)
		if _, err := p.svc.KillProcess(t.Context(), p.storedTerminal(t, p.tenantID, id)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := p.svc.Launch(teamManager(t.Context(), p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"never"}})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if got.Ref != "" {
		t.Fatal("reused canceled identity")
	}
	requireResult(t, p.storedTerminal(t, p.tenantID, id), domain.ResultCanceled)
	if len(p.daemon.spawns) != 0 || len(p.daemon.kills) != 0 || p.events.Len() != 1 {
		t.Fatal("cancellation before dispatch must only publish one result")
	}

	p.requireNoJobs(t)
}

func TestRepeatedKillAsksAgainOnlyWhileThereIsNoResult(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	id := domain.NewTerminalID()
	f.createTerminal(t, tenantID, w.ID, id)
	kill := func() domain.Terminal {
		got, err := f.svc.KillProcess(t.Context(), f.storedTerminal(t, tenantID, id))
		if err != nil {
			t.Fatalf("KillTerminal: %v", err)
		}
		return got
	}
	kill()
	kill()
	if len(f.daemon.kills) != 2 {
		t.Fatalf("kills = %d, want 2", len(f.daemon.kills))
	}
	code := int32(0)
	if _, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{
		TenantID: tenantID, CredentialID: w.credentialID, TerminalID: id, EventID: "evt_exit",
		Result: domain.TerminalResult{Result: domain.ResultExit, ExitCode: &code},
	}); err != nil {
		t.Fatalf("RecordExit: %v", err)
	}
	requireResult(t, kill(), domain.ResultExit)
	if len(f.daemon.kills) != 2 {
		t.Fatal("a finished terminal was killed again")
	}
}

func TestKillIsScopedToTheTenant(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	id := domain.NewTerminalID()
	f.createTerminal(t, tenantID, w.ID, id)
	foreign := f.storedTerminal(t, tenantID, id)
	foreign.TenantID = uuid.NewV7()
	_, err := f.svc.KillProcess(t.Context(), foreign)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(f.daemon.kills) != 0 || f.storedTerminal(t, tenantID, id).KillRequested {
		t.Fatal("another tenant killed the terminal")
	}
}
