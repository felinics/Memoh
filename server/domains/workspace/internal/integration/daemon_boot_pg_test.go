package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type queryNameTrace struct{ names []string }

func TestDaemonBootAllocationIsStablePerInstanceOnPostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.registerWorkspace(t, tenantID)
	allocator := connection.New(f.svc.processService.Base, f.events)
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

func (q *queryNameTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	q.record(data.SQL)
	return ctx
}

func (*queryNameTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*queryNameTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (q *queryNameTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	q.record(data.SQL)
}

func (*queryNameTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (q *queryNameTrace) record(sql string) {
	if !strings.HasPrefix(sql, "-- name: ") {
		return
	}
	header := strings.TrimPrefix(sql, "-- name: ")
	name, _, _ := strings.Cut(header, " ")
	q.names = append(q.names, name)
}

func TestAllocateAndUpgradeFollowRegistrationCredentialRuntimeLockOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := newWorkspaceCase(t)
	order := &queryNameTrace{}
	orderCfg := p.pools.App.RawPool().Config()
	orderCfg.ConnConfig.Tracer = order
	rawPool, err := pgxpool.NewWithConfig(ctx, orderCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rawPool.Close)
	snapshots, err := pgxpool.NewWithConfig(ctx, orderCfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(snapshots.Close)
	svc := connection.New(shared.New(shared.Deps{Members: p.tenants, TenantTx: db.NewPool(rawPool), Store: p.store, NativeSessions: &sessionReader{pool: db.NewPool(snapshots)}}), p.events)

	in := connection.AllocateInput{TenantID: p.tenantID, CredentialID: p.credentialID, WorkspaceID: p.ID, InstanceID: "first"}
	if _, err = svc.Allocate(ctx, in); err != nil {
		t.Fatalf("Allocate(active): %v", err)
	}
	wantPrefix := []string{"GetCredential", "LockRegistration", "ShareLockCredential", "ListNativeSessionAuthSnapshots", "EnsureWorkspaceRuntime", "LockWorkspaceRuntime"}
	if len(order.names) < len(wantPrefix) || !slices.Equal(order.names[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("Allocate query order = %v, want prefix %v", order.names, wantPrefix)
	}

	order.names = nil
	if err = svc.CheckMachineUpgrade(ctx, in); err != nil {
		t.Fatalf("CheckMachineUpgrade(active): %v", err)
	}
	wantUpgradePrefix := []string{"GetCredential", "LockRegistration", "ShareLockCredential", "ListNativeSessionAuthSnapshots", "ShareLockCurrentInstance"}
	if len(order.names) < len(wantUpgradePrefix) || !slices.Equal(order.names[:len(wantUpgradePrefix)], wantUpgradePrefix) {
		t.Fatalf("CheckMachineUpgrade query order = %v, want prefix %v", order.names, wantUpgradePrefix)
	}

	// A paused registration retains its binding but cannot authorize a new handshake.
	manager := tenantMember(ctx, p.tenantID)
	if _, err = p.svc.ChangeWorkspace(manager, p.ID, domain.Disable, ""); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Allocate(ctx, in)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	_ = apperrtest.RequireCode(t, svc.CheckMachineUpgrade(ctx, in), public.CodeCredentialRevoked)
	if _, err = p.svc.ChangeWorkspace(manager, p.ID, domain.Enable, ""); err != nil {
		t.Fatal(err)
	}
	if err = svc.CheckMachineUpgrade(ctx, in); err != nil {
		t.Fatal(err)
	}

	// Concurrent revocation holding the registration lock forces Allocate to wait and observe revocation.
	err = p.whileHolding(t, func(c context.Context, tx db.Tx) error {
		if _, lockErr := p.store.LockRegistration(c, tx, p.tenantID, p.ID); lockErr != nil {
			return lockErr
		}
		_, _, revErr := p.store.RevokeCredential(c, tx, p.tenantID, p.credentialID, p.now)
		return revErr
	}, func() error {
		_, allocErr := p.connections.Allocate(ctx, in)
		return allocErr
	}, func() {})
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)

	// Deleted registrations reject Allocate and CheckMachineUpgrade with not_found.
	other := p.createWorkspace(t, p.tenantID)
	otherIn := connection.AllocateInput{TenantID: p.tenantID, CredentialID: other.credentialID, WorkspaceID: other.ID, InstanceID: "first"}
	err = p.whileHolding(t, func(c context.Context, tx db.Tx) error {
		reg, lockErr := p.store.LockRegistration(c, tx, p.tenantID, other.ID)
		if lockErr != nil {
			return lockErr
		}
		if applyErr := reg.Apply(domain.Delete, ""); applyErr != nil {
			return applyErr
		}
		_, updErr := p.store.UpdateRegistration(c, tx, reg)
		return updErr
	}, func() error {
		_, allocErr := p.connections.Allocate(ctx, otherIn)
		return allocErr
	}, func() {})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_ = apperrtest.RequireCode(t, p.connections.CheckMachineUpgrade(ctx, otherIn), public.CodeNotFound)
}
