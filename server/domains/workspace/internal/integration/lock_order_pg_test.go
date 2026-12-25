package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// whileHolding runs waiter while a transaction that has executed hold is still open, and calls blocked once waiter
// waits for one of its locks. It returns the error of waiter, which continues after the transaction is committed.
func (p *workspaceCase) whileHolding(t *testing.T, hold func(context.Context, db.Tx) error, waiter func() error, blocked func()) error {
	t.Helper()
	result, conn := make(chan error, 1), p.db.OpenSuperuser(t)
	if err := p.pools.App.WithinTenantTx(t.Context(), p.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		if err := hold(ctx, tx); err != nil {
			return err
		}
		go func() { result <- waiter() }()
		awaitLockWait(ctx, t, conn)
		blocked()
		return nil
	}); err != nil {
		t.Fatalf("holding transaction: %v", err)
	}
	return <-result
}

func awaitLockWait(ctx context.Context, t *testing.T, conn *pgx.Conn) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		var waiting bool
		if err := conn.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Errorf("read waiting transactions: %v", err)
			return
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Error("no transaction waited for a lock")
			return
		}
	}
}

func TestSpawnIsNotClaimedWhileALaterRunConnects(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.connect(t)
	err := p.whileHolding(t, func(ctx context.Context, tx db.Tx) error {
		_, err := p.store.AllocateDaemon(ctx, tx, store.AllocateDaemonInput{TenantID: p.tenantID, WorkspaceID: p.ID, InstanceID: "later", Now: p.now})
		return err
	}, func() error {
		return p.pools.App.WithinTenantTx(t.Context(), p.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
			return p.store.CheckCurrentBoot(ctx, tx, p.tenantID, p.ID, 1)
		})
	}, func() {})
	_ = apperrtest.RequireCode(t, err, public.CodeSuperseded)
}

func TestHelloSerializesUnresolvedEvidenceWithTerminalChanges(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.connect(t)
	id, epoch := p.start(t), p.allocate(t)
	err := p.whileHolding(t, func(ctx context.Context, tx db.Tx) error {
		_, err := p.store.LockTerminal(ctx, tx, p.tenantID, id)
		return err
	}, func() error {
		_, err := p.connections.Activate(t.Context(), connection.ActivateInput{
			TenantID: p.tenantID, CredentialID: p.credentialID, Epoch: epoch, Unresolved: []domain.TerminalID{id},
		})
		return err
	}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !p.storedTerminal(t, p.tenantID, id).UnresolvedReported {
		t.Fatal("committed Hello lost pending evidence")
	}
}
