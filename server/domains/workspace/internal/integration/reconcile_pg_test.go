package integration_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
)

// connectRun makes a connection of a daemon instance the latest one and returns its complete, empty snapshot.
func (p *workspaceCase) connectRun(t *testing.T, instanceID string) connection.Snapshot {
	t.Helper()
	assigned, err := p.connections.Allocate(t.Context(), connection.AllocateInput{TenantID: p.tenantID, CredentialID: p.credentialID, WorkspaceID: p.ID, InstanceID: instanceID})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if !p.activate(t, assigned.Epoch) {
		t.Fatalf("connection %d was not activated", assigned.Epoch)
	}
	p.daemon.bootSequence = assigned.StartSequence
	return connection.Snapshot{TenantID: p.tenantID, CredentialID: p.credentialID, StartSequence: assigned.StartSequence, Epoch: assigned.Epoch, Complete: true}
}

// The latest connection may know terminals that an earlier one did not.
func TestSnapshotOfAReplacedConnectionChangesNothing(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.connectRun(t, "first")
	p.daemon.bootSequence = 1
	id := p.start(t)
	earlier := p.connectRun(t, "second")
	latest := p.connectRun(t, "second")
	if _, err := p.connections.Reconcile(t.Context(), earlier); err != nil {
		t.Fatalf("Reconcile(earlier): %v", err)
	}
	requireResult(t, p.storedTerminal(t, p.tenantID, id), "")
	for range 2 {
		if _, err := p.connections.Reconcile(t.Context(), latest); err != nil {
			t.Fatalf("Reconcile(latest): %v", err)
		}
	}
	requireResult(t, p.storedTerminal(t, p.tenantID, id), domain.ResultLost)
	if p.events.Len() != 1 {
		t.Fatalf("published events = %d, want 1", p.events.Len())
	}
}

func TestReconciliationReadsOnlyUnfinishedTerminals(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	super := f.db.OpenSuperuser(t)
	if _, err := super.Exec(t.Context(), `INSERT INTO public.ws_terminals (id,process_ref,tenant_id, workspace_id, credential_id, boot_sequence, spawn_may_have_been_sent, result, finished_at)
		SELECT gen_random_uuid(),gen_random_uuid()::text, $1, $2, $3, 1, true, CASE WHEN n % 100 > 0 THEN 'exit' END, CASE WHEN n % 100 > 0 THEN now() END FROM generate_series(1, 100000) n`,
		tenantID, w.ID.UUID(), w.credentialID.UUID()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := super.Exec(t.Context(), `VACUUM ANALYZE public.ws_terminals`); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	for name, query := range map[string]string{
		"revoke": `UPDATE public.ws_terminals SET access_revoked_at=now(),kill_requested=true WHERE tenant_id=$1 AND workspace_id=$2 AND result IS NULL AND access_revoked_at IS NULL`,
		"lost": `UPDATE public.ws_terminals SET result = 'lost', finished_at = now() WHERE tenant_id = $1 AND workspace_id = $2 AND result IS NULL AND access_revoked_at IS NULL
			AND boot_sequence < 2 AND spawn_may_have_been_sent AND unresolved_reported_at IS NULL AND id <> ALL('{}'::uuid[])`,
		"kill": `SELECT id FROM public.ws_terminals WHERE tenant_id = $1 AND workspace_id = $2 AND result IS NULL AND (access_revoked_at IS NULL OR boot_sequence=1 OR id=ANY('{}'::uuid[])) AND kill_requested AND spawn_may_have_been_sent`,
	} {
		tx, err := super.Begin(t.Context())
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err = tx.Exec(t.Context(), fmt.Sprintf(`SET LOCAL app.tenant_id = '%s'`, tenantID)); err == nil {
			_, err = tx.Exec(t.Context(), `SET LOCAL ROLE role_app_tenant`)
		}
		if err != nil {
			t.Fatalf("assume the application role: %v", err)
		}
		rows, err := tx.Query(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF) "+query, tenantID, w.ID.UUID())
		if err != nil {
			t.Fatalf("%s: explain: %v", name, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("%s: read plan: %v", name, err)
			}
			plan.WriteString(line + "\n")
		}
		_ = tx.Rollback(context.WithoutCancel(t.Context()))
		if !strings.Contains(plan.String(), "idx_ws_terminals_unfinished") || strings.Contains(plan.String(), "Seq Scan") {
			t.Errorf("%s does not use the index of unfinished terminals:\n%s", name, plan.String())
		}
	}
}

func TestReconciliationReturnsEveryTerminalToKill(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	snapshot := p.connectRun(t, "instance")
	snapshot.Complete = false
	const count = 1000
	if _, err := p.db.OpenSuperuser(t).Exec(t.Context(), `INSERT INTO public.ws_terminals (id,process_ref,tenant_id, workspace_id, credential_id, boot_sequence, spawn_may_have_been_sent, kill_requested)
		SELECT gen_random_uuid(),gen_random_uuid()::text, $1, $2, $4, 1, true, true FROM generate_series(1, $3)`, p.tenantID, p.ID.UUID(), count, p.credentialID.UUID()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	notices, err := p.connections.Reconcile(t.Context(), snapshot)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	unique := make(map[domain.TerminalID]struct{})
	for _, notice := range notices {
		unique[notice.ID] = struct{}{}
	}
	if len(notices) != count || len(unique) != count {
		t.Fatalf("notices = %d with %d distinct terminals, want %d", len(notices), len(unique), count)
	}
}

func TestIncompleteHelloCanStopARevokedProcessOnlyOnItsOwnRun(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	original := p.connectRun(t, "original")
	p.daemon.bootSequence = original.StartSequence
	id := p.start(t)
	p.revoke(t, p.tenantID, p.workspaceFixture)
	reissued, err := p.svc.IssueCredential(teamManager(t.Context(), p.tenantID), credential.IssueCredentialInput{TenantID: p.tenantID, WorkspaceID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	p.credentialID = reissued.Credential.ID
	for _, name := range []string{"original", "replacement"} {
		snap := p.connectRun(t, name)
		snap.Complete = false
		notices, e := p.connections.Reconcile(t.Context(), snap)
		if e != nil {
			t.Fatal(e)
		}
		if name == "original" && (len(notices) != 1 || notices[0].ID != id || notices[0].BootSequence != original.StartSequence) {
			t.Fatalf("missed stop on original: %v", notices)
		}
		if name != "original" && len(notices) != 0 {
			t.Fatalf("sent stop to another machine: %v", notices)
		}
	}
}

func TestLaterHelloRejectsDelayedEvidence(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	delayed, latest := p.allocate(t), p.allocate(t)
	if !p.activate(t, latest) {
		t.Fatal("new connection rejected")
	}
	id := p.start(t)
	accepted, err := p.connections.Activate(t.Context(), connection.ActivateInput{
		TenantID: p.tenantID, CredentialID: p.credentialID, Epoch: delayed, Unresolved: []domain.TerminalID{id},
	})
	if err != nil || accepted || p.storedTerminal(t, p.tenantID, id).UnresolvedReported {
		t.Fatalf("late Hello modified pending evidence: %v, %v", accepted, err)
	}
	var generation uint64
	if err = p.db.OpenSuperuser(t).QueryRow(t.Context(), `SELECT connection_generation FROM ws_workspace_runtime WHERE workspace_id=$1`, p.ID.UUID()).Scan(&generation); err != nil || generation != latest {
		t.Fatalf("generation = %d, want %d, err=%v", generation, latest, err)
	}
}
