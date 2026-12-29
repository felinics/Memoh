package integration_test

import (
	"context"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

func requireExecutionAttempt(ctx context.Context, t *testing.T, svc *processService, item domain.ExecutionSummary, want domain.Execution) {
	t.Helper()
	id, err := public.ParseExecutionID(item.ID)
	if err != nil || id != want.ID || item.WorkspaceID != want.WorkspaceID || !item.CreatedAt.Equal(want.CreatedAt) {
		t.Fatal("summary does not identify the original execution", err)
	}
	key := spi.ProcessKey{WorkspaceID: item.WorkspaceID, ExecutionID: id}
	info, err := svc.GetProcess(ctx, key)
	if err != nil || info.ProcessKey != key || info.Initiator != want.Initiator || !info.CreatedAt.Equal(want.CreatedAt) {
		t.Fatal("execution did not resolve to its original process", err)
	}
}

func TestExecutionQueriesReturnOnlySummaryEvidence(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.svc.registryService = registry.New(registry.Dependencies{
		Base: p.svc.registryService.Base, Credentials: p.svc.credentialService,
		CursorSealer: catalogSealer(t, p.fixture), Executions: p.termAdapter,
	})
	attempt := p.launchExecution(t, p.tenantID, p.ID, public.NewExecutionID())
	ctx := tenantMember(t.Context(), p.tenantID)

	page, err := p.svc.ListExecutions(ctx, p.ID, 10, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != attempt.ID.String() || page.Items[0].WorkspaceID != p.ID {
		t.Fatalf("ListExecutions = (%+v, %v)", page, err)
	}
	requireExecutionAttempt(ctx, t, p.svc.processService, page.Items[0], attempt)

	detail, err := p.svc.GetExecution(ctx, p.ID, attempt.ID.String())
	if err != nil || detail != page.Items[0] {
		t.Fatalf("GetExecution = (%+v, %v), want %+v", detail, err, page.Items[0])
	}
	requireExecutionAttempt(ctx, t, p.svc.processService, detail, attempt)
}
