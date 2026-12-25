package integration_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestOnlyTerminalsFinishedLongAgoAreDeleted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cleaner := f.inWorker()
	// The worker's deletion policy also checks the age against the database clock.
	var now time.Time
	app := f.db.OpenConn(t, dbtest.RoleAppTenant)
	if err := app.QueryRow(t.Context(), `SELECT statement_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	f.svc.terminalService.Now = func() time.Time { return now.AddDate(-1, 0, 0) }
	tenants := []uuid.UUID{uuid.NewV7(), uuid.NewV7()}
	create := func(tenantID uuid.UUID, finishedAt *time.Time) domain.TerminalID {
		t.Helper()
		w, id := f.createWorkspace(t, tenantID), domain.NewTerminalID()
		f.createTerminal(t, tenantID, w.ID, id)
		if finishedAt == nil {
			return id
		}
		if _, err := f.svc.RecordExit(t.Context(), process.RecordExitInput{
			TenantID: tenantID, CredentialID: w.credentialID, TerminalID: id,
			Result: domain.TerminalResult{Result: domain.ResultKill, FinishedAt: *finishedAt},
		}); err != nil {
			t.Fatalf("RecordExit: %v", err)
		}
		return id
	}
	const day = 24 * time.Hour
	kept := make(map[domain.TerminalID]uuid.UUID)
	deleted := make(map[domain.TerminalID]uuid.UUID)
	atCutoff := make(map[domain.TerminalID]uuid.UUID)
	for _, tenantID := range tenants {
		deleted[create(tenantID, new(now.Add(-30*day-time.Second)))] = tenantID
		deleted[create(tenantID, new(now.Add(-90*day)))] = tenantID
		atCutoff[create(tenantID, new(now.Add(-30*day)))] = tenantID
		kept[create(tenantID, new(now.Add(-30*day+time.Second)))] = tenantID
		kept[create(tenantID, nil)] = tenantID
	}
	// A tenant API connection cannot bypass the retention policy, even for old results.
	tx, err := app.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err = tx.Exec(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, tenants[0].String()); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(t.Context(), `DELETE FROM public.ws_terminals WHERE finished_at < now() - interval '30 days'`)
	dbtest.AssertSQLState(t, err, "42501")
	for i, want := range []int64{3, 1, 0} {
		if got, err := cleaner.DeleteExpired(t.Context(), now, 3); got != want || err != nil {
			t.Fatalf("batch %d = (%d, %v), want %d", i, got, err, want)
		}
	}
	for id, tenantID := range kept {
		f.storedTerminal(t, tenantID, id)
	}
	for id, tenantID := range deleted {
		_, err := f.svc.GetTerminal(t.Context(), process.GetTerminalInput{TenantID: tenantID, TerminalID: id})
		_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	}
	for id, tenantID := range atCutoff {
		f.storedTerminal(t, tenantID, id)
	}
	if got, err := cleaner.DeleteExpired(t.Context(), now.Add(time.Microsecond), 3); got != 2 || err != nil {
		t.Fatalf("just past the cutoff = (%d, %v), want 2", got, err)
	}
	for id, tenantID := range atCutoff {
		_, err := f.svc.GetTerminal(t.Context(), process.GetTerminalInput{TenantID: tenantID, TerminalID: id})
		_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	}
}
