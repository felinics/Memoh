package jobs_test

import (
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	domainjobs "github.com/felinics/memoh/v2/server/domains/_template/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/service"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

type fakeSyncHandler struct {
	gotTenantID uuid.UUID
	gotItemID   uuid.UUID
}

func (f *fakeSyncHandler) SyncItem(_ context.Context, tenantID, itemID uuid.UUID) error {
	f.gotTenantID = tenantID
	f.gotItemID = itemID
	return nil
}

func TestRegisterMountsQueueTaskAndExecutesViaFacade(t *testing.T) {
	t.Parallel()

	reg := kerneljobs.NewRegistry()
	handler := &fakeSyncHandler{}
	domainjobs.Register(reg, handler)

	if err := reg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("reg.Validate failed: %v", err)
	}
	if got := reg.Queues()[service.QueueName]; got <= 0 {
		t.Fatalf("expected registered queue %q with workers > 0, got %d", service.QueueName, got)
	}
	if !slices.Contains(reg.Kinds(), service.SyncItemJobKind) {
		t.Fatalf("expected kind %q in %v", service.SyncItemJobKind, reg.Kinds())
	}

	tenantID := uuid.NewV7()
	itemID := uuid.NewV7()
	if err := reg.Execute(t.Context(), service.SyncItemJobArgs{
		TenantID: tenantID,
		ItemID:   itemID,
	}, kerneljobs.ExecMeta{}); err != nil {
		t.Fatalf("reg.Execute failed: %v", err)
	}
	if handler.gotTenantID != tenantID || handler.gotItemID != itemID {
		t.Fatalf("unexpected SyncItem args: tenant=%s item=%s", handler.gotTenantID, handler.gotItemID)
	}
}
