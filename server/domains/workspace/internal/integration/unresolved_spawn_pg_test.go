package integration_test

import (
	"context"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestUndeliveredResultLeavesUnconfirmedSpawnProtected(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	id := domain.NewTerminalID()
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	p.daemon.spawnErr = context.DeadlineExceeded
	_, err := p.svc.Launch(teamManager(ctx, p.tenantID), process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"once"}})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	if err = p.connections.ReportUnresolved(ctx, connection.ReportUnresolvedInput{TenantID: p.tenantID, CredentialID: p.credentialID, TerminalIDs: []domain.TerminalID{id}}); err != nil {
		t.Fatal(err)
	}
	if _, err = p.connections.Reconcile(ctx, p.connectRun(t, "replacement")); err != nil {
		t.Fatal(err)
	}
	p.daemon.spawnErr = nil
	got := p.storedTerminal(t, p.tenantID, id)
	if !got.UnresolvedReported || !got.SpawnMayHaveBeenSent || got.Result != nil || len(p.daemon.spawns) != 1 {
		t.Fatalf("pending result led to %d sends,  result %+v", len(p.daemon.spawns), got.Result)
	}
	p.requireNoJobs(t)

	if got, err := p.svc.KillProcess(ctx, p.storedTerminal(t, p.tenantID, id)); err != nil || !got.KillRequested || got.Result != nil || len(p.daemon.kills) != 1 {
		t.Fatalf("kill with an undelivered result = %+v, %v", got, err)
	}
	p.finish(t, id)

	requireResult(t, p.storedTerminal(t, p.tenantID, id), domain.ResultKill)
}

func TestReportedResultBeforeClaimIsNotReplacedByCancellation(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := domain.NewTerminalID()
	p.storeUnsent(t, id)
	if err := p.connections.ReportUnresolved(t.Context(), connection.ReportUnresolvedInput{TenantID: p.tenantID, CredentialID: p.credentialID, TerminalIDs: []domain.TerminalID{id}}); err != nil {
		t.Fatal(err)
	}
	got, err := p.svc.KillProcess(t.Context(), p.storedTerminal(t, p.tenantID, id))
	if err != nil || !got.UnresolvedReported || !got.KillRequested || got.SpawnMayHaveBeenSent || got.Result != nil || len(p.daemon.spawns) != 0 || len(p.daemon.kills) != 0 || p.events.Len() != 0 {
		t.Fatalf("unresolved evidence: %+v %v", got, err)
	}

	p.finish(t, id)

	requireResult(t, p.storedTerminal(t, p.tenantID, id), domain.ResultKill)
}
