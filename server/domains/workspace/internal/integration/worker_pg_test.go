package integration_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// A separate worker has only its own pool, including for tenant transactions.
func (p *workspaceCase) workerServices(t *testing.T) *process.Service {
	t.Helper()
	queue, err := jobs.NewEnqueuer(p.pools.Worker)
	if err != nil {
		t.Fatal(err)
	}
	publisher := events.NewTxPublisher(queue)
	base := shared.New(shared.Deps{TenantTx: p.pools.Worker, Store: p.store, Flags: enabledFlags(), Now: func() time.Time { return p.now }})
	return process.New(process.Dependencies{Base: base, Events: publisher, System: p.pools.Worker})
}

func TestWorkerDeletesOnlyOldFinishedTerminals(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	done, live := p.start(t), p.start(t)
	p.finish(t, done)
	svc := p.workerServices(t)
	if n, err := svc.DeleteExpired(t.Context(), p.now.Add(31*24*time.Hour), 20); err != nil || n != 1 {
		t.Fatalf("DeleteExpired = %d, %v, want 1", n, err)
	}
	requireResult(t, p.storedTerminal(t, p.tenantID, live), "")
}

func TestWorkerLeavesUnfinishedSpawnsAlone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sent, kill bool
	}{
		{"never sent", false, false},
		{"kill before send", false, true},
		{"possible delivery", true, false},
		{"kill after send", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			id := domain.NewTerminalID()
			p.storeUnsent(t, id)
			p.setSpawnState(t, id, tc.sent, tc.kill)
			before := p.storedTerminal(t, p.tenantID, id)
			p.now = p.now.Add(31 * 24 * time.Hour)
			for range 2 {
				svc := p.workerServices(t)

				if n, err := svc.DeleteExpired(t.Context(), p.now, 20); n != 0 || err != nil {
					t.Fatalf("worker cleanup removed %d terminals: %v", n, err)
				}
			}
			if got := p.storedTerminal(t, p.tenantID, id); got != before || got.Result != nil {
				t.Fatalf("worker changed an unfinished command: %+v", got)
			}
			p.requireNoJobs(t)
		})
	}
}

func TestWorkerCannotReadOrChangeAnotherTenantsTerminals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := newWorkspaceCase(t)
	p.start(t)
	other := uuid.NewV7()
	w := p.createWorkspace(t, other)
	foreign := p.createTerminal(t, other, w.ID, domain.NewTerminalID())
	// The foreign record qualifies for cleanup. Only tenant isolation prevents deletion.
	finished := p.createTerminal(t, other, w.ID, domain.NewTerminalID())
	if _, err := p.svc.RecordExit(ctx, process.RecordExitInput{
		TenantID: other, CredentialID: w.credentialID, TerminalID: finished.ID,
		Result: domain.TerminalResult{Result: domain.ResultKill, FinishedAt: time.Now().Add(-31 * 24 * time.Hour)},
	}); err != nil {
		t.Fatal(err)
	}
	worker := p.db.OpenConn(t, dbtest.RoleWorker)
	const visible = `SELECT count(*) FROM public.ws_terminals`
	var terminals int
	if err := worker.QueryRow(ctx, visible).Scan(&terminals); err != nil || terminals != 0 {
		t.Fatalf("outside tenant: terminals=%d, err=%v", terminals, err)
	}
	tx, err := worker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id',$1,true)`, p.tenantID.String()); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, visible).Scan(&terminals); err != nil || terminals != 1 {
		t.Fatalf("inside tenant: terminals=%d, err=%v", terminals, err)
	}
	for _, query := range []string{
		`DELETE FROM public.ws_terminals WHERE tenant_id=$1`,
	} {
		cmd, writeErr := tx.Exec(ctx, query, other)
		if writeErr != nil || cmd.RowsAffected() != 0 {
			t.Fatalf("cross-tenant write %q: %d rows, %v", query, cmd.RowsAffected(), writeErr)
		}
	}
	for _, query := range []string{
		`UPDATE public.ws_terminals SET result='start_failed' WHERE tenant_id=$1`,
	} {
		attempt, beginErr := tx.Begin(ctx)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		_, writeErr := attempt.Exec(ctx, query, other)
		dbtest.AssertSQLState(t, writeErr, "42501")
		if err = attempt.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	requireResult(t, p.storedTerminal(t, other, foreign.ID), "")
	requireResult(t, p.storedTerminal(t, other, finished.ID), domain.ResultKill)
	if err = worker.QueryRow(ctx, visible).Scan(&terminals); err != nil || terminals != 0 {
		t.Fatalf("after commit: terminals=%d, err=%v", terminals, err)
	}
}

func TestWorkerCannotControlExecution(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	worker := p.db.OpenConn(t, dbtest.RoleWorker)
	var canUpdate, absent bool
	if err := worker.QueryRow(t.Context(), `SELECT has_any_column_privilege('public.ws_terminals','UPDATE'),to_regclass('public.ws_workspace_protections') IS NULL`).Scan(&canUpdate, &absent); err != nil || canUpdate || !absent {
		t.Fatalf("worker update=%t obsolete table gone=%t err=%v", canUpdate, absent, err)
	}
	for _, stmt := range []string{
		`SELECT token_sha256 FROM public.ws_workspace_credentials WHERE false`,
		`UPDATE public.ws_workspace_runtime SET connection_generation=0 WHERE false`,
		`UPDATE public.ws_terminals SET access_revoked_at=now() WHERE false`,
		`UPDATE public.ws_terminals SET process_ref='forged' WHERE false`,
		`UPDATE public.ws_terminals SET spawn_may_have_been_sent=true WHERE false`,
		`UPDATE public.ws_terminals SET kill_requested=true WHERE false`,
		`UPDATE public.ws_terminals SET unresolved_reported_at=now() WHERE false`,
		`INSERT INTO public.ws_terminals (tenant_id) SELECT tenant_id FROM public.ws_terminals WHERE false`,
	} {
		_, err := worker.Exec(t.Context(), stmt)
		dbtest.AssertSQLState(t, err, "42501")
	}
}
