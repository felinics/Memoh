package integration_test

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestDaemonBootAllocationIsStablePerInstanceOnPostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.registerWorkspace(t, tenantID)
	allocator := connection.New(shared.New(shared.Deps{TenantTx: f.pools.App, Store: f.store, Flags: enabledFlags()}), f.events)
	allocate := func(instanceID string) (connection.Assignment, error) {
		return allocator.Allocate(ctx, connection.AllocateInput{TenantID: tenantID, CredentialID: w.credentialID, WorkspaceID: w.ID, InstanceID: instanceID})
	}

	first, err := allocate("instance-a")
	if err != nil {
		t.Fatalf("Allocate(first): %v", err)
	}
	reconnected, err := allocate("instance-a")
	if err != nil {
		t.Fatalf("Allocate(reconnected): %v", err)
	}
	other, err := allocate("instance-b")
	if err != nil {
		t.Fatalf("Allocate(other): %v", err)
	}
	if first.StartSequence != 1 || first.Epoch != 1 {
		t.Fatalf("first assignment = %+v, want boot 1 epoch 1", first)
	}
	if reconnected.StartSequence != first.StartSequence || reconnected.Epoch != 2 {
		t.Fatalf("reconnected assignment = %+v, want boot %d epoch 2", reconnected, first.StartSequence)
	}
	if other.StartSequence != 2 || other.Epoch != 3 {
		t.Fatalf("other assignment = %+v, want boot 2 epoch 3", other)
	}

	// A replaced instance never becomes the current one again, however often it connects.
	for range 2 {
		_, err = allocate("instance-a")
		_ = apperrtest.RequireCode(t, err, public.CodeSuperseded)
	}
	again, err := allocate("instance-b")
	if err != nil || again.StartSequence != 2 || again.Epoch != 4 {
		t.Fatalf("Allocate(other again) = (%+v, %v), want boot 2 epoch 4", again, err)
	}
}
