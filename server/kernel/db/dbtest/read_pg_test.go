package dbtest_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func TestSingleScopedReadAndDeferredReadPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{})
	td := cluster.NewDatabase(t)
	p := td.OpenRolePool(t, dbtest.RoleAppTenant, 2)

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()

	// 1. SingleTenantRead QueryRow verifies tenant GUC + READ ONLY in 1 RTT.
	var gotTenant, gotRO string
	if err := db.SingleTenantRead(ctx, p, tenantID, func(txCtx context.Context, r db.Reader) error {
		return raw.UnwrapReader(r).QueryRow(txCtx,
			"SELECT current_setting('app.tenant_id', true), current_setting('transaction_read_only')",
		).Scan(&gotTenant, &gotRO)
	}); err != nil {
		t.Fatalf("SingleTenantRead QueryRow: %v", err)
	}
	if gotTenant != tenantID.String() || gotRO != "on" {
		t.Fatalf("SingleTenantRead got (%q, %q), want (%q, on)", gotTenant, gotRO, tenantID.String())
	}

	// 2. SingleTenantRead ErrNoRows returns pgx.ErrNoRows cleanly and releases idle conn.
	if err := db.SingleTenantRead(ctx, p, tenantID, func(txCtx context.Context, r db.Reader) error {
		var x int
		return raw.UnwrapReader(r).QueryRow(txCtx, "SELECT 1 WHERE false").Scan(&x)
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("SingleTenantRead ErrNoRows = %v, want pgx.ErrNoRows", err)
	}

	// 3. SingleTenantRead rejects a 2nd statement fail-closed.
	if err := db.SingleTenantRead(ctx, p, tenantID, func(txCtx context.Context, r db.Reader) error {
		var x int
		if scanErr := raw.UnwrapReader(r).QueryRow(txCtx, "SELECT 1").Scan(&x); scanErr != nil {
			return scanErr
		}
		return raw.UnwrapReader(r).QueryRow(txCtx, "SELECT 2").Scan(&x)
	}); !errors.Is(err, db.ErrSingleQueryReadExceeded) {
		t.Fatalf("SingleTenantRead 2nd stmt = %v, want ErrSingleQueryReadExceeded", err)
	}

	// 4. SingleActorRead multi-row Query (full iteration).
	if err := db.SingleActorRead(ctx, p, actorID, func(txCtx context.Context, r db.GlobalReader) error {
		rows, qErr := raw.UnwrapGlobalReader(r).Query(txCtx, "SELECT generate_series(1, 3), current_setting('app.actor_id', true)")
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		var n int
		for rows.Next() {
			var v int
			var a string
			if scanErr := rows.Scan(&v, &a); scanErr != nil {
				return scanErr
			}
			if a != actorID.String() {
				t.Fatalf("actor_id = %q, want %q", a, actorID.String())
			}
			n++
		}
		if n != 3 {
			t.Fatalf("rows = %d, want 3", n)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("SingleActorRead Query: %v", err)
	}

	// 5. Early break out of Query rows still drains COMMIT cleanly.
	if err := db.SingleGlobalRead(ctx, p, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(txCtx context.Context, r db.GlobalReader) error {
		rows, qErr := raw.UnwrapGlobalReader(r).Query(txCtx, "SELECT generate_series(1, 5)")
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		if !rows.Next() {
			return errors.New("expected first row")
		}
		var first int
		return rows.Scan(&first)
	}); err != nil {
		t.Fatalf("SingleGlobalRead early break: %v", err)
	}

	// 5b. Early break out of Query rows propagates mid-stream PG errors encountered during Close.
	if err := db.SingleGlobalRead(ctx, p, nil, func(txCtx context.Context, r db.GlobalReader) error {
		rows, qErr := raw.UnwrapGlobalReader(r).Query(txCtx, "SELECT 1 / (2 - i) FROM generate_series(1, 2) AS i")
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		if !rows.Next() {
			return errors.New("expected first row")
		}
		var first int
		return rows.Scan(&first)
	}); err == nil {
		t.Fatal("expected mid-stream division-by-zero error on early break Close")
	}

	// 5c. UnwrapActiveGlobalTx rejects bare non-transactional *db.Pool.
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = raw.UnwrapActiveGlobalTx(p)
	}()
	if !panicked {
		t.Fatal("expected UnwrapActiveGlobalTx to panic on bare *db.Pool")
	}

	// 6. SQL errors roll back and keep connections reusable (> MaxConns iterations).
	for range 4 {
		if divErr := db.SingleTenantRead(ctx, p, tenantID, func(txCtx context.Context, r db.Reader) error {
			var x int
			return raw.UnwrapReader(r).QueryRow(txCtx, "SELECT 1/0").Scan(&x)
		}); divErr == nil {
			t.Fatal("expected division-by-zero error")
		}
	}
	if err := db.SingleTenantRead(ctx, p, tenantID, func(txCtx context.Context, r db.Reader) error {
		var x int
		return raw.UnwrapReader(r).QueryRow(txCtx, "SELECT 42").Scan(&x)
	}); err != nil {
		t.Fatalf("SingleTenantRead after errors: %v", err)
	}

	// 7. Deferred-setup WithinGlobalRead supports SendBatch as first statement followed by a 2nd query.
	if err := p.WithinGlobalRead(ctx, nil, func(txCtx context.Context, r db.GlobalReader) error {
		type batchSender interface {
			SendBatch(context.Context, *pgx.Batch) pgx.BatchResults
		}
		bs, ok := raw.UnwrapGlobalReader(r).(batchSender)
		if !ok {
			t.Fatal("expected deferred read DBTX to support SendBatch")
		}
		var b pgx.Batch
		b.Queue("SELECT current_setting('app.global_tx', true)")
		b.Queue("SELECT 99")
		br := bs.SendBatch(txCtx, &b)
		defer func() { _ = br.Close() }()
		var g string
		if scanErr := br.QueryRow().Scan(&g); scanErr != nil {
			return scanErr
		}
		var v int
		if scanErr := br.QueryRow().Scan(&v); scanErr != nil {
			return scanErr
		}
		if closeErr := br.Close(); closeErr != nil {
			return closeErr
		}
		if g != "on" || v != 99 {
			t.Fatalf("batch got (%q, %d), want (on, 99)", g, v)
		}
		var second int
		return raw.UnwrapGlobalReader(r).QueryRow(txCtx, "SELECT 100").Scan(&second)
	}); err != nil {
		t.Fatalf("WithinGlobalRead SendBatch + 2nd query: %v", err)
	}
}
