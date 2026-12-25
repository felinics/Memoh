package integration_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// createdAt is the clock of the fixture's services.
var createdAt = time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)

// workspaceCase is a Workspace whose daemon connections are controlled by the test.
type workspaceCase struct {
	fixture
	workspaceFixture
	tenantID    uuid.UUID
	now         time.Time
	connections *connection.Service
}

func newWorkspaceCase(t *testing.T) *workspaceCase {
	t.Helper()
	f, tenantID := newFixture(t), uuid.NewV7()
	p := &workspaceCase{fixture: f, workspaceFixture: f.createWorkspace(t, tenantID), tenantID: tenantID, now: createdAt}
	p.connections = connection.New(shared.New(shared.Deps{Members: f.tenants, TenantTx: f.pools.App, Store: f.store, Flags: enabledFlags(), Now: func() time.Time { return p.now }}), f.events)
	return p
}

// connect makes a new connection of the daemon the latest one.
func (p *workspaceCase) connect(t *testing.T) {
	t.Helper()
	epoch := p.allocate(t)
	if !p.activate(t, epoch) {
		t.Fatalf("connection %d was not activated", epoch)
	}
}

func (p *workspaceCase) allocate(t *testing.T) uint64 {
	t.Helper()
	assigned, err := p.connections.Allocate(t.Context(), connection.AllocateInput{
		TenantID: p.tenantID, CredentialID: p.credentialID, WorkspaceID: p.ID, InstanceID: "first",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	return assigned.Epoch
}

func (p *workspaceCase) activate(t *testing.T, epoch uint64) bool {
	t.Helper()
	activated, err := p.connections.Activate(t.Context(), connection.ActivateInput{
		TenantID: p.tenantID, CredentialID: p.credentialID, Epoch: epoch,
	})
	if err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if activated {
		p.daemon.epoch = epoch
	}
	return activated
}

func (p *workspaceCase) start(t *testing.T) domain.TerminalID {
	t.Helper()
	return p.createTerminal(t, p.tenantID, p.ID, domain.NewTerminalID()).ID
}

func (p *workspaceCase) finish(t *testing.T, id domain.TerminalID) {
	t.Helper()
	if _, err := p.svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: p.tenantID, CredentialID: p.credentialID, TerminalID: id, Result: domain.TerminalResult{Result: domain.ResultKill},
	}); err != nil {
		t.Errorf("RecordExit: %v", err)
	}
}

func (p *workspaceCase) inTx(t *testing.T, change func(context.Context, db.Tx) (bool, error)) bool {
	t.Helper()
	var applied bool
	if err := p.pools.App.WithinTenantTx(t.Context(), p.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var err error
		applied, err = change(ctx, tx)
		return err
	}); err != nil {
		t.Fatalf("change fixture: %v", err)
	}
	return applied
}
