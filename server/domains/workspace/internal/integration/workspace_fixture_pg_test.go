package integration_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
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
	p.connections = connection.New(shared.New(shared.Deps{Members: f.tenants, TenantTx: f.pools.App, Store: f.store, NativeSessions: f.devices, Now: func() time.Time { return p.now }}), f.events)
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

func (p *workspaceCase) start(t *testing.T) domain.ExecutionID {
	t.Helper()
	return p.launchExecution(t, p.tenantID, p.ID, domain.NewExecutionID()).ID
}

func (p *workspaceCase) finish(t *testing.T, id domain.ExecutionID) {
	t.Helper()
	if _, err := p.svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: id, BootSequence: p.daemon.bootSequence,
		EventID: "event-" + id.String(),
		Result:  domain.ExecutionResult{Result: domain.ResultKill},
	}); err != nil {
		t.Errorf("RecordExit: %v", err)
	}
}

func (p *workspaceCase) storedExecution(t *testing.T, tenantID uuid.UUID, id domain.ExecutionID) domain.Execution {
	t.Helper()
	return p.fixture.storedExecution(t, tenantID, p.ID, id)
}

func (p *workspaceCase) connectRun(t *testing.T, instanceID string) connection.Assignment {
	t.Helper()
	assigned, err := p.connections.Allocate(t.Context(), connection.AllocateInput{
		TenantID: p.tenantID, CredentialID: p.credentialID, WorkspaceID: p.ID, InstanceID: instanceID,
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if !p.activate(t, assigned.Epoch) {
		t.Fatalf("connection %d was not activated", assigned.Epoch)
	}
	p.daemon.bootSequence = assigned.StartSequence
	return assigned
}

func (p *workspaceCase) terminalRecord(t *testing.T, id domain.ExecutionID) terminals.Record {
	t.Helper()
	return p.fixture.terminalRecord(t, p.tenantID, p.ID, id)
}

func (p *workspaceCase) expireAndSweepLost(t *testing.T, id domain.ExecutionID) domain.Execution {
	t.Helper()
	forceTerminalDue(t, p.redis, p.tenantID, p.ID, id)
	res, err := p.terminals.Sweep(t.Context(), terminals.Bucket(p.tenantID, p.ID), 16)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	for _, n := range res.Lost {
		if n.ExecutionID == id {
			if pubErr := p.svc.PublishAndAck(t.Context(), toTestProcessNotif(n)); pubErr != nil {
				t.Fatalf("PublishAndAck: %v", pubErr)
			}
		}
	}
	return p.storedExecution(t, p.tenantID, id)
}
