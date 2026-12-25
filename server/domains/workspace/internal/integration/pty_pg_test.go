package integration_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestInteractiveSpawnKeepsItsModeWithoutRedelivery(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	snapshot := p.connectRun(t, "interactive")
	p.daemon.bootSequence = snapshot.StartSequence
	id := domain.NewTerminalID()
	size := domain.PTYSize{Rows: 24, Cols: 80}
	in := process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"sh"}, PTY: size}
	ctx := t.Context()
	_, err := p.svc.Launch(teamManager(ctx, p.tenantID), in)
	_ = apperrtest.RequireCode(t, err, public.CodeProtocolUnsupported)
	p.requireNoJobs(t)
	if len(p.daemon.spawns) != 0 {
		t.Fatal("an incompatible daemon received a command")
	}
	p.daemon.pty = true
	p.daemon.spawnErr = errors.New("lost reply")
	_, err = p.svc.Launch(teamManager(ctx, p.tenantID), in)
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)

	p.requireForwardRejected(t, snapshot.Epoch)
	p.daemon.spawnErr = nil
	p.daemon.pty = false
	p.now = p.now.Add(time.Minute)
	in.PTY = domain.PTYSize{}
	for _, supportsPTY := range []bool{false, true} {
		p.daemon.pty = supportsPTY
		record, err := p.svc.GetTerminal(ctx, process.GetTerminalInput{TenantID: p.tenantID, TerminalID: in.TerminalID})
		if err != nil || record.PTY != size || !record.SpawnMayHaveBeenSent || len(p.daemon.spawns) != 1 || p.daemon.spawns[0].PTY != size {
			t.Fatalf("same ID did not return original PTY: %v, %v", record, err)
		}
	}
	p.requireNoJobs(t)
	p.now = p.now.Add(time.Hour)

	requireResult(t, p.storedTerminal(t, p.tenantID, id), "")
	p.finish(t, id)
	if got := p.storedTerminal(t, p.tenantID, id); got.PTY != size {
		t.Fatal("finalization lost PTY metadata")
	}
}

func TestPipeCompletionOrCancellationLeavesPTYRunning(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "completed"
		if canceled {
			name = "canceled before send"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			p.daemon.pty = true
			in := process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: domain.NewTerminalID(), Argv: []string{"sh"}, PTY: domain.PTYSize{Rows: 24, Cols: 80}}
			cmd := domain.NewTerminalID()
			if canceled {
				p.storeUnsent(t, cmd)
			} else {
				p.createTerminal(t, p.tenantID, p.ID, cmd)
			}

			if _, err := p.svc.Launch(teamManager(t.Context(), p.tenantID), in); err != nil {
				t.Fatal(err)
			}
			if canceled {
				if _, err := p.svc.KillProcess(t.Context(), p.storedTerminal(t, p.tenantID, cmd)); err != nil {
					t.Fatal(err)
				}
				requireResult(t, p.storedTerminal(t, p.tenantID, cmd), domain.ResultCanceled)
			} else {
				p.finish(t, cmd)
			}

			requireResult(t, p.storedTerminal(t, p.tenantID, in.TerminalID), "")
			p.finish(t, in.TerminalID)
		})
	}
}

// A lost reply cannot authorize a second delivery through the forwarding path.
func (p *workspaceCase) requireForwardRejected(t *testing.T, epoch uint64) {
	t.Helper()
	if len(p.daemon.spawns) != 1 {
		t.Fatalf("expected one send, got %d", len(p.daemon.spawns))
	}
	sent := p.daemon.spawns[0]
	boot, err := p.daemon.CurrentBoot(t.Context(), p.tenantID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	target := shared.Route{Start: boot.Sequence, Epoch: epoch, Holder: uuid.NewV7(), Credential: boot.CredentialID}
	args, err := sent.Seal(p.keyring, p.tenantID, sent.TerminalID, sent.PTY, p.ID, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.svc.PrepareForwardedSpawn(t.Context(), args, p.ID, target, boot.SupportsPTY); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("forwarding an already sent command: %v", err)
	}
}
