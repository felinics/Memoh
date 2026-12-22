package dbtest_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func TestFakeTokensAndGlobalReadPoolBehavior(t *testing.T) {
	t.Parallel()

	var _ db.GlobalReader = dbtest.FakeGlobalExec()
	var _ db.GlobalReader = dbtest.FakeTx()
	var _ db.GlobalReader = dbtest.FakeReader()
	var _ db.GlobalReader = dbtest.FakeGlobalTx()
	var _ db.WriteTx = dbtest.FakeTx()
	var _ db.WriteTx = dbtest.FakeGlobalTx()
	var _ db.ScopedReader = dbtest.FakeTx()
	var _ db.ScopedReader = dbtest.FakeGlobalTx()
	if dbtest.FakeGlobalReader() == nil {
		t.Fatal("expected non-nil FakeGlobalReader")
	}
	if _, ok := any(dbtest.FakeGlobalExec()).(db.WriteTx); ok {
		t.Fatal("FakeGlobalExec (non-tx handle) must not satisfy db.WriteTx")
	}

	pool := dbtest.NewFakeGlobalReadPool()
	readOpts := &db.TxOptions{IsoLevel: db.IsoRepeatableRead}
	var called bool
	if err := pool.WithinGlobalRead(t.Context(), readOpts, func(txCtx context.Context, r db.GlobalReader) error {
		called = true
		if r == nil {
			t.Fatal("expected non-nil GlobalReader token")
		}
		if _, ok := r.(db.GlobalExec); ok {
			t.Fatal("fake global read token must not satisfy GlobalExec")
		}
		if _, ok := r.(db.WriteTx); ok {
			t.Fatal("fake global read token must not satisfy WriteTx")
		}
		if _, ok := r.(db.Reader); ok {
			t.Fatal("fake global read token must not satisfy tenant-scoped Reader")
		}
		if _, ok := r.(db.ScopedReader); ok {
			t.Fatal("fake global read token must not satisfy ScopedReader")
		}
		if nestedErr := pool.WithinGlobalRead(txCtx, nil, func(context.Context, db.GlobalReader) error {
			return nil
		}); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinGlobalRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalRead failed: %v", err)
	}
	if !called || pool.ReadCalls != 1 || pool.LastReadOpts != readOpts {
		t.Fatalf("called=%v ReadCalls=%d LastReadOpts=%v, want true/1/%v", called, pool.ReadCalls, pool.LastReadOpts, readOpts)
	}

	injected := errors.New("db unavailable")
	pool.InjectError = injected
	if err := pool.WithinGlobalRead(t.Context(), nil, func(context.Context, db.GlobalReader) error {
		t.Fatal("callback must not execute when InjectError is set")
		return nil
	}); !errors.Is(err, injected) {
		t.Fatalf("InjectError err = %v, want %v", err, injected)
	}
	if pool.ReadCalls != 2 {
		t.Fatalf("ReadCalls = %d, want 2", pool.ReadCalls)
	}
}

func TestFakeTransactorAndScopeHelpers(t *testing.T) {
	t.Parallel()

	var _ db.Transactor = (*dbtest.FakeTransactor)(nil)
	var _ db.TenantTransactor = (*dbtest.FakeTransactor)(nil)
	var _ db.GlobalTransactor = (*dbtest.FakeTransactor)(nil)
	var _ db.GlobalReadRunner = (*dbtest.FakeTransactor)(nil)
	var _ db.ActorReadRunner = (*dbtest.FakeTransactor)(nil)

	ft := dbtest.NewFakeTransactor()
	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()

	if err := ft.WithinTenantTx(t.Context(), uuid.Nil(), nil, func(context.Context, db.Tx) error { return nil }); !errors.Is(err, db.ErrInvalidTenantID) {
		t.Fatalf("WithinTenantTx(nil) err = %v, want ErrInvalidTenantID", err)
	}
	if err := ft.WithinTenantRead(t.Context(), uuid.Nil(), func(context.Context, db.Reader) error { return nil }); !errors.Is(err, db.ErrInvalidTenantID) {
		t.Fatalf("WithinTenantRead(nil) err = %v, want ErrInvalidTenantID", err)
	}
	if err := ft.WithinActorRead(t.Context(), uuid.Nil(), func(context.Context, db.GlobalReader) error { return nil }); !errors.Is(err, db.ErrInvalidActorID) {
		t.Fatalf("WithinActorRead(nil) err = %v, want ErrInvalidActorID", err)
	}

	if err := ft.WithinTenantTx(t.Context(), tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if nestedErr := ft.WithinGlobalTx(txCtx, nil, func(context.Context, db.GlobalTx) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinGlobalTx inside WithinTenantTx err = %v, want ErrNestedTx", nestedErr)
		}
		if actorErr := db.WithActorScope(txCtx, tx, actorID, func(context.Context) error { return nil }); actorErr != nil {
			return actorErr
		}
		if gucErr := db.WithScopedGUC(txCtx, tx, "app.test_scope_key", "val", func(context.Context) error { return nil }); gucErr != nil {
			return gucErr
		}
		otherTenant := uuid.NewV7()
		return db.WithTenantReadScope(txCtx, tx, otherTenant, func(context.Context, db.Reader) error {
			return nil
		})
	}); err != nil {
		t.Fatalf("WithinTenantTx failed: %v", err)
	}

	if err := ft.WithinTenantRead(t.Context(), tenantID, func(txCtx context.Context, _ db.Reader) error {
		if nestedErr := ft.WithinTenantRead(txCtx, tenantID, func(context.Context, db.Reader) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinTenantRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinTenantRead failed: %v", err)
	}

	if err := ft.WithinGlobalRead(t.Context(), &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(txCtx context.Context, r db.GlobalReader) error {
		if _, ok := r.(db.WriteTx); ok {
			t.Fatal("WithinGlobalRead token must not satisfy WriteTx")
		}
		if nestedErr := ft.WithinGlobalRead(txCtx, nil, func(context.Context, db.GlobalReader) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinGlobalRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinGlobalRead failed: %v", err)
	}

	if err := ft.WithinActorRead(t.Context(), actorID, func(txCtx context.Context, r db.GlobalReader) error {
		if _, ok := r.(db.WriteTx); ok {
			t.Fatal("WithinActorRead token must not satisfy WriteTx")
		}
		if nestedErr := ft.WithinActorRead(txCtx, actorID, func(context.Context, db.GlobalReader) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinActorRead err = %v, want ErrNestedTx", nestedErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinActorRead failed: %v", err)
	}

	if err := ft.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if nestedErr := ft.WithinTenantTx(txCtx, tenantID, nil, func(context.Context, db.Tx) error { return nil }); !errors.Is(nestedErr, db.ErrNestedTx) {
			t.Fatalf("nested WithinTenantTx inside WithinGlobalTx err = %v, want ErrNestedTx", nestedErr)
		}
		if scopeErr := db.WithTenantScope(txCtx, tx, tenantID, func(context.Context, db.Tx) error {
			return nil
		}); scopeErr != nil {
			return scopeErr
		}
		return db.WithTenantReadScope(txCtx, tx, tenantID, func(context.Context, db.Reader) error {
			return nil
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx failed: %v", err)
	}

	if len(ft.WriteCalls) != 1 || len(ft.ReadCalls) != 1 || ft.GlobalCalls != 1 || ft.GlobalReadCalls != 1 || len(ft.ActorReadCalls) != 1 {
		t.Fatalf("unexpected FakeTransactor call counts: write=%d read=%d global=%d globalRead=%d actorRead=%d",
			len(ft.WriteCalls), len(ft.ReadCalls), ft.GlobalCalls, ft.GlobalReadCalls, len(ft.ActorReadCalls))
	}

	injected := errors.New("injected failure")
	ft.InjectError = injected
	if err := ft.WithinGlobalTx(t.Context(), nil, func(context.Context, db.GlobalTx) error { return nil }); !errors.Is(err, injected) {
		t.Fatalf("InjectError err = %v, want %v", err, injected)
	}
}

func TestFakeTransactorOptsHooksAndConcurrency(t *testing.T) {
	t.Parallel()

	ft := dbtest.NewFakeTransactor()
	isoOpts := &db.TxOptions{IsoLevel: db.IsoSerializable, MaxRetries: 4}
	readOpts := &db.TxOptions{IsoLevel: db.IsoRepeatableRead}

	var beforeOpts *db.TxOptions
	var rollbackErrs []error
	ft.OnBeforeGlobalTx = func(_ context.Context, opts *db.TxOptions) error {
		beforeOpts = opts
		return nil
	}
	ft.OnGlobalRollback = func(_ context.Context, err error) {
		rollbackErrs = append(rollbackErrs, err)
	}

	if err := ft.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error { return nil }); err != nil {
		t.Fatalf("WithinGlobalTx commit failed: %v", err)
	}
	if ft.GlobalCalls != 1 || ft.Committed != 1 || ft.RolledBack != 0 || ft.LastGlobalTxOpts != isoOpts || beforeOpts != isoOpts {
		t.Fatalf("unexpected commit state: calls=%d committed=%d rolledBack=%d lastOpts=%v beforeOpts=%v",
			ft.GlobalCalls, ft.Committed, ft.RolledBack, ft.LastGlobalTxOpts, beforeOpts)
	}

	cbErr := errors.New("callback failed")
	if err := ft.WithinGlobalTx(t.Context(), nil, func(context.Context, db.GlobalTx) error { return cbErr }); !errors.Is(err, cbErr) {
		t.Fatalf("WithinGlobalTx rollback err = %v, want %v", err, cbErr)
	}
	if ft.LastGlobalTxOpts != nil || ft.Committed != 1 || ft.RolledBack != 1 || len(rollbackErrs) != 1 || !errors.Is(rollbackErrs[0], cbErr) {
		t.Fatalf("unexpected callback rollback state: lastOpts=%v committed=%d rolledBack=%d rollbackErrs=%v",
			ft.LastGlobalTxOpts, ft.Committed, ft.RolledBack, rollbackErrs)
	}

	beforeErr := errors.New("preflight rejected")
	ft.OnBeforeGlobalTx = func(context.Context, *db.TxOptions) error { return beforeErr }
	cbCalled := false
	if err := ft.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error {
		cbCalled = true
		return nil
	}); !errors.Is(err, beforeErr) {
		t.Fatalf("OnBeforeGlobalTx err = %v, want %v", err, beforeErr)
	}
	if cbCalled || ft.RolledBack != 2 || len(rollbackErrs) != 2 || !errors.Is(rollbackErrs[1], beforeErr) {
		t.Fatalf("unexpected before-hook abort state: cbCalled=%v rolledBack=%d rollbackErrs=%v", cbCalled, ft.RolledBack, rollbackErrs)
	}

	if err := ft.WithinGlobalRead(t.Context(), readOpts, func(context.Context, db.GlobalReader) error { return nil }); err != nil {
		t.Fatalf("WithinGlobalRead failed: %v", err)
	}
	if ft.GlobalReadCalls != 1 || ft.LastGlobalReadOpts != readOpts {
		t.Fatalf("unexpected global read state: calls=%d lastGlobal=%v", ft.GlobalReadCalls, ft.LastGlobalReadOpts)
	}

	// Verify concurrent global transactions are race-free.
	var wg sync.WaitGroup
	ft.OnBeforeGlobalTx = nil
	ft.OnGlobalRollback = nil
	for range 8 {
		wg.Go(func() {
			_ = ft.WithinGlobalTx(t.Context(), isoOpts, func(context.Context, db.GlobalTx) error { return nil })
		})
	}
	wg.Wait()
	if ft.Committed != 9 {
		t.Fatalf("Committed after concurrent runs = %d, want 9", ft.Committed)
	}
}

func TestStubPgxTxPanicsLoudlyOnRealSQLAndLifecycleCalls(t *testing.T) {
	t.Parallel()

	pgxTx := raw.UnwrapTx(dbtest.FakeTx())
	ctx := t.Context()

	cases := []struct {
		name string
		call func()
	}{
		{
			name: "exec_table_dml",
			call: func() { _, _ = pgxTx.Exec(ctx, "DELETE FROM iam_users") },
		},
		{
			name: "exec_guc_smuggling_semicolon",
			call: func() { _, _ = pgxTx.Exec(ctx, "SELECT set_config('app.actor_id', '', true); DROP TABLE iam_users") },
		},
		{
			name: "query_row_table_select",
			call: func() { _ = pgxTx.QueryRow(ctx, "SELECT id FROM iam_users LIMIT 1") },
		},
		{
			name: "query_row_guc_with_from",
			call: func() { _ = pgxTx.QueryRow(ctx, "SELECT current_setting('app.tenant_id', true) FROM iam_users") },
		},
		{
			name: "query",
			call: func() {
				rows, _ := pgxTx.Query(ctx, "SELECT 1")
				if rows != nil {
					rows.Close()
				}
			},
		},
		{
			name: "send_batch",
			call: func() { _ = pgxTx.SendBatch(ctx, &pgx.Batch{}) },
		},
		{
			name: "commit",
			call: func() { _ = pgxTx.Commit(ctx) },
		},
		{
			name: "rollback",
			call: func() { _ = pgxTx.Rollback(ctx) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				tc.call()
			}()
			msg, ok := recovered.(string)
			if !ok || !strings.HasPrefix(msg, "dbtest: attempted to ") {
				t.Fatalf("expected dbtest panic string, got %T (%v)", recovered, recovered)
			}
		})
	}
}
