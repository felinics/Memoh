package integration_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestAgentSessionTurnSchemaAndWorkerIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	testDB, pools, _ := openTestEnv(t)

	// A second tenant makes leakage visible even with the global flag set.
	tenant, other := uuid.NewV7(), uuid.NewV7()
	for _, id := range []uuid.UUID{tenant, other} {
		err := pgx.BeginFunc(ctx, pools.App.RawPool(), func(tx pgx.Tx) error {
			if _, scopeErr := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, id.String()); scopeErr != nil {
				return scopeErr
			}
			_, insertErr := tx.Exec(ctx, `INSERT INTO public.agent_sessions (tenant_id, id, turn_clock, turn_open)
				VALUES ($1, uuidv7(), 7, DEFAULT), ($1, uuidv7(), 9, true)`, id)
			return insertErr
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	worker := testDB.OpenConn(t, dbtest.RoleWorker)
	if err := pgx.BeginFunc(ctx, worker, func(tx pgx.Tx) error {
		checkWorkerSessionVisibility(ctx, t, tx, tenant, other)
		checkTurnColumns(ctx, t, tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func checkWorkerSessionVisibility(ctx context.Context, t *testing.T, tx pgx.Tx, tenant, other uuid.UUID) {
	t.Helper()
	var forced bool
	err := tx.QueryRow(ctx, `SELECT current_user = 'role_worker' AND relrowsecurity AND relforcerowsecurity
		AND row_security_active(oid) FROM pg_class WHERE oid = 'public.agent_sessions'::regclass`).Scan(&forced)
	if err != nil || !forced {
		t.Fatalf("expected worker with forced RLS: %v", err)
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', '', true), set_config('app.global_tx', 'on', true)`); err != nil {
		t.Fatal(err)
	}
	var visible int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM public.agent_sessions`).Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("global worker saw %d sessions, want none: %v", visible, err)
	}
	if tag, updateErr := tx.Exec(ctx, `UPDATE public.agent_sessions SET turn_open = false WHERE turn_open`); updateErr != nil || tag.RowsAffected() != 0 {
		t.Fatalf("global worker update: %v, %v; want zero rows", tag, updateErr)
	}
	// A savepoint keeps each expected WITH CHECK violation local to its assertion.
	deny := func(query string, id uuid.UUID) {
		t.Helper()
		deniedErr := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			_, writeErr := sp.Exec(ctx, query, id)
			return writeErr
		})
		if !isPGInsufficientPrivilege(deniedErr) {
			t.Fatalf("worker write %q: got %v, want PG 42501", query, deniedErr)
		}
	}
	const insert = `INSERT INTO public.agent_sessions (tenant_id, id) VALUES ($1, uuidv7())`
	deny(insert, tenant)
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
		t.Fatal(err)
	}
	var local bool
	var openClock int64
	err = tx.QueryRow(ctx, `SELECT count(*), bool_and(tenant_id = $1), max(turn_clock) FILTER (WHERE turn_open)
		FROM public.agent_sessions`, tenant).Scan(&visible, &local, &openClock)
	if err != nil || visible != 2 || !local || openClock != 9 {
		t.Fatalf("scoped worker saw %d sessions, local=%t open clock=%d; want 2 local rows and clock 9: %v", visible, local, openClock, err)
	}
	if tag, updateErr := tx.Exec(ctx, `UPDATE public.agent_sessions SET turn_open = false WHERE turn_open`); updateErr != nil || tag.RowsAffected() != 1 {
		t.Fatalf("scoped worker update: %v, %v; want one local open turn", tag, updateErr)
	}
	deny(insert, other)
	deny(`UPDATE public.agent_sessions SET tenant_id = $1`, other)
	if _, err = tx.Exec(ctx, insert, tenant); err != nil {
		t.Fatalf("scoped worker insert: %v", err)
	}
}

func checkTurnColumns(ctx context.Context, t *testing.T, tx pgx.Tx) {
	t.Helper()
	var transient int
	var valid bool
	err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE starts_with(a.attname, 'request_')),
		       count(*) FILTER (WHERE a.attname = 'turn_open' AND a.attnotnull
		           AND a.atttypid = 'boolean'::regtype AND pg_get_expr(d.adbin, d.adrelid) = 'false') = 1
		FROM pg_attribute a
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = 'public.agent_sessions'::regclass AND NOT a.attisdropped`).Scan(&transient, &valid)
	if err != nil || transient != 0 || !valid {
		t.Fatalf("dispatch columns=%d, valid turn_open=%t: %v", transient, valid, err)
	}
	for _, role := range []string{"role_admin_ro", "role_system_ro"} {
		err = tx.QueryRow(ctx, `
			SELECT NOT has_table_privilege($1, 'public.agent_sessions', 'SELECT')
			   AND has_column_privilege($1, 'public.agent_sessions', 'turn_open', 'SELECT')
			   AND NOT has_column_privilege($1, 'public.agent_sessions', 'lease_token_hash', 'SELECT')
			   AND NOT has_column_privilege($1, 'public.agent_sessions', 'commit_seq', 'SELECT')
			   AND NOT has_any_column_privilege($1, 'public.agent_sessions', 'INSERT, UPDATE')`, role).Scan(&valid)
		if err != nil || !valid {
			t.Fatalf("expected restricted read-only session grants for %s: %v", role, err)
		}
	}
}
