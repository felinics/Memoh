package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

var sharedCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	},
})

type explainDoc struct {
	Plan explainPlanNode `json:"Plan"`
}

type explainPlanNode struct {
	NodeType     string            `json:"Node Type"`
	RelationName string            `json:"Relation Name"`
	IndexName    string            `json:"Index Name"`
	IndexCond    string            `json:"Index Cond"`
	Plans        []explainPlanNode `json:"Plans"`
}

type explainTracer struct {
	query pgx.TraceQueryStartData
	calls map[string]int
}

func TestMain(m *testing.M) {
	os.Exit(sharedCluster.RunMain(m))
}

func openTestEnv(t *testing.T) (*dbtest.TestDatabase, dbtest.RolePools, *store.Store) {
	t.Helper()
	dbtest.RequirePostgres(t)
	testDB := sharedCluster.NewDatabase(t)
	return testDB, testDB.OpenRolePools(t), store.New()
}

func migrateConfigFor(testDB *dbtest.TestDatabase) db.MigrateConfig {
	cfg := db.DefaultMigrateConfig()
	cfg.DSN = config.NewSecret(testDB.Migrator)
	return cfg
}

func hasErrCode(err error, code string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == code
}

func TestAgentCoreMigrationChecksAndForceRLSRoleMatrix(t *testing.T) {
	ctx := t.Context()
	testDB, pools, st := openTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	tenantA := uuid.NewV7()
	tenantB := uuid.NewV7()
	sessionA := public.NewSessionID()

	// 1. Create session, begin turn, and append a commit containing U+0000 NUL bytes
	// to prove SanitizeJSONForPostgres prevents PG 22P05 failures.
	if err := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		sess, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sessionA, TenantID: tenantA, Now: now})
		if err != nil {
			return err
		}
		turn, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantA, SessionID: sess.ID, Now: now})
		if err != nil {
			return err
		}
		_, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantA,
			SessionID: sess.ID,
			Fence:     turn.Fence(),
			Commits: []store.CommitInput{
				{
					SourceEventID: "ev-init-1",
					Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{
						{Type: domain.MessagePartTypeText, Text: "secret\x00tenant A \\u0000"},
					}},
				},
			},
			Now: now,
		})
		return err
	}); err != nil {
		t.Fatalf("tenantA setup failed: %v", err)
	}

	// Verify NUL was replaced with U+FFFD while literal \u0000 survived intact.
	if err := pools.App.WithinTenantRead(ctx, tenantA, func(rCtx context.Context, r db.Reader) error {
		recs, err := st.GetCommitExact(rCtx, r, store.GetCommitExactParams{TenantID: tenantA, SessionID: sessionA, CommitIndex: 1})
		if err != nil || len(recs) != 1 {
			t.Fatalf("GetCommitExact(1) = (%+v, %v)", recs, err)
		}
		um, ok := recs[0].Payload.(domain.UserMessagePayload)
		if !ok {
			t.Fatalf("unexpected payload type %T", recs[0].Payload)
		}
		got := um.Parts[0].Text
		want := "secret\uFFFDtenant A \\u0000"
		if got != want || recs[0].SourceEventID != "ev-init-1" {
			t.Fatalf("sanitized text = %q (source=%q), want %q (ev-init-1)", got, recs[0].SourceEventID, want)
		}
		return nil
	}); err != nil {
		t.Fatalf("post-insert read failed: %v", err)
	}

	// 2. Verify PostgreSQL-level CHECK constraints (3-valued logic safety, whitelist, array shapes,
	// one_lifecycle_decision, source_event_id uniqueness, turn_open consistency).
	rawCheckCases := []struct {
		name     string
		sql      string
		args     []any
		wantCode string
	}{
		{
			name:     "empty payload object rejected (3VL guard)",
			sql:      `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload) VALUES ($1,$2,$3,99,0,'Resume','{}'::jsonb)`,
			args:     []any{uuid.NewV7(), tenantA, sessionA.UUID()},
			wantCode: pgerrcode.CheckViolation,
		},
		{
			name:     "mismatched payload.type prefix rejected",
			sql:      `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload) VALUES ($1,$2,$3,99,0,'Resume','{"type":"Completed.Success"}'::jsonb)`,
			args:     []any{uuid.NewV7(), tenantA, sessionA.UUID()},
			wantCode: pgerrcode.CheckViolation,
		},
		{
			name:     "unlisted commit_type rejected",
			sql:      `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload) VALUES ($1,$2,$3,99,0,'Bogus.Type','{"type":"Bogus.Type"}'::jsonb)`,
			args:     []any{uuid.NewV7(), tenantA, sessionA.UUID()},
			wantCode: pgerrcode.CheckViolation,
		},
		{
			name:     "Snapshot.PendingTools missing calls array rejected",
			sql:      `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload) VALUES ($1,$2,$3,99,0,'Snapshot.PendingTools','{"type":"Snapshot.PendingTools"}'::jsonb)`,
			args:     []any{uuid.NewV7(), tenantA, sessionA.UUID()},
			wantCode: pgerrcode.CheckViolation,
		},
		{
			name:     "Snapshot.AskUser missing entries array rejected",
			sql:      `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload) VALUES ($1,$2,$3,99,0,'Snapshot.AskUser','{"type":"Snapshot.AskUser"}'::jsonb)`,
			args:     []any{uuid.NewV7(), tenantA, sessionA.UUID()},
			wantCode: pgerrcode.CheckViolation,
		},
		{
			name:     "duplicate source_event_id rejected",
			sql:      `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id) VALUES ($1,$2,$3,99,0,'Resume','{"type":"Resume"}'::jsonb,'ev-init-1')`,
			args:     []any{uuid.NewV7(), tenantA, sessionA.UUID()},
			wantCode: pgerrcode.UniqueViolation,
		},
		{
			name:     "turn_open=true with turn_clock=0 rejected",
			sql:      `INSERT INTO public.agent_sessions (id, tenant_id, revert_clock, turn_clock, turn_open) VALUES ($1,$2,0,0,true)`,
			args:     []any{uuid.NewV7(), tenantA},
			wantCode: pgerrcode.CheckViolation,
		},
		{
			name:     "actor_id set without conversation_id rejected",
			sql:      `INSERT INTO public.agent_sessions (id, tenant_id, actor_id, conversation_id) VALUES ($1,$2,$3,NULL)`,
			args:     []any{uuid.NewV7(), tenantA, uuid.NewV7()},
			wantCode: pgerrcode.CheckViolation,
		},
		{
			name:     "conversation_id set without actor_id rejected",
			sql:      `INSERT INTO public.agent_sessions (id, tenant_id, actor_id, conversation_id) VALUES ($1,$2,NULL,$3)`,
			args:     []any{uuid.NewV7(), tenantA, uuid.NewV7()},
			wantCode: pgerrcode.CheckViolation,
		},
	}
	for _, tc := range rawCheckCases {
		rawTx, err := pools.App.RawPool().Begin(ctx)
		if err != nil {
			t.Fatalf("begin check tx %s: %v", tc.name, err)
		}
		_, _ = rawTx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String())
		_, execErr := rawTx.Exec(ctx, tc.sql, tc.args...)
		_ = rawTx.Rollback(ctx)
		pgErr, ok := errors.AsType[*pgconn.PgError](execErr)
		if !ok || pgErr.Code != tc.wantCode {
			t.Fatalf("PG constraint %q err = %v, want SQLSTATE %s", tc.name, execErr, tc.wantCode)
		}
	}

	// Verify uq_agent_session_commits_one_lifecycle_decision rejects two lifecycle decisions under one commit_index.
	{
		rawTx, err := pools.App.RawPool().Begin(ctx)
		if err != nil {
			t.Fatalf("begin lifecycle check tx: %v", err)
		}
		_, _ = rawTx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String())
		_, err1 := rawTx.Exec(ctx, `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload) VALUES ($1,$2,$3,99,0,'Completed.Success','{"type":"Completed.Success"}'::jsonb)`, uuid.NewV7(), tenantA, sessionA.UUID())
		_, err2 := rawTx.Exec(ctx, `INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload) VALUES ($1,$2,$3,99,1,'Resume','{"type":"Resume"}'::jsonb)`, uuid.NewV7(), tenantA, sessionA.UUID())
		_ = rawTx.Rollback(ctx)
		pgErr, ok := errors.AsType[*pgconn.PgError](err2)
		if err1 != nil || !ok || pgErr.Code != pgerrcode.UniqueViolation {
			t.Fatalf("one_lifecycle_decision check err1=%v err2=%v, want UniqueViolation", err1, err2)
		}
	}

	// 3. FORCE RLS cross-tenant isolation and PG privilege matrix under role_app_tenant and role_worker.
	for name, pool := range map[string]*db.Pool{"role_app_tenant": pools.App, "role_worker": pools.Worker} {
		if err := pool.WithinTenantRead(ctx, tenantB, func(rCtx context.Context, r db.Reader) error {
			if _, err := st.GetSession(rCtx, r, tenantA, sessionA); !hasErrCode(err, public.CodeSessionNotFound) {
				t.Fatalf("%s cross-tenant GetSession err = %v, want %s", name, err, public.CodeSessionNotFound)
			}
			// GetStateAt without ExpectedRevertClock must also return CodeSessionNotFound.
			if _, err := st.GetStateAt(rCtx, r, store.GetStateAtParams{TenantID: tenantA, SessionID: sessionA}); !hasErrCode(err, public.CodeSessionNotFound) {
				t.Fatalf("%s cross-tenant GetStateAt err = %v, want %s", name, err, public.CodeSessionNotFound)
			}
			recs, err := st.GetCommitExact(rCtx, r, store.GetCommitExactParams{TenantID: tenantA, SessionID: sessionA, CommitIndex: 1})
			if err != nil {
				return err
			}
			if len(recs) != 0 {
				t.Fatalf("%s cross-tenant GetCommitExact leaked %d rows", name, len(recs))
			}
			return nil
		}); err != nil {
			t.Fatalf("%s tenantB read failed: %v", name, err)
		}

		// Direct UPDATE on public.agent_session_commits must be denied (42501).
		rawTx, err := pool.RawPool().Begin(ctx)
		if err != nil {
			t.Fatalf("%s begin raw tx failed: %v", name, err)
		}
		_, _ = rawTx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String())
		_, updErr := rawTx.Exec(ctx, `UPDATE public.agent_session_commits SET commit_type = 'Resume' WHERE agent_session_id = $1`, sessionA.UUID())
		_ = rawTx.Rollback(ctx)
		if pgErr, ok := errors.AsType[*pgconn.PgError](updErr); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
			t.Fatalf("%s UPDATE agent_session_commits err = %v, want PG 42501", name, updErr)
		}
		// Direct DELETE on public.agent_sessions must be denied (42501) under least privilege.
		delDeniedTx, err := pool.RawPool().Begin(ctx)
		if err != nil {
			t.Fatalf("%s begin delete-check tx failed: %v", name, err)
		}
		_, _ = delDeniedTx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String())
		_, delErr := delDeniedTx.Exec(ctx, `DELETE FROM public.agent_sessions WHERE id = $1`, sessionA.UUID())
		_ = delDeniedTx.Rollback(ctx)
		if pgErr, ok := errors.AsType[*pgconn.PgError](delErr); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
			t.Fatalf("%s DELETE agent_sessions err = %v, want PG 42501", name, delErr)
		}
	}

	// 4. role_admin_ro, role_system_ro, and role_admin_rw privilege verification (payload and lease_token_hash physically excluded).
	var adminSessionCount int64
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT COUNT(*) FROM public.agent_sessions WHERE id = $1`, sessionA.UUID()).Scan(&adminSessionCount); err != nil || adminSessionCount != 1 {
		t.Fatalf("role_admin_ro SELECT agent_sessions count = %d (err=%v), want 1", adminSessionCount, err)
	}
	var leakedLease string
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT lease_token_hash FROM public.agent_sessions WHERE id = $1`, sessionA.UUID()).Scan(&leakedLease); err == nil {
		t.Fatalf("role_admin_ro SELECT lease_token_hash unexpectedly succeeded: %q", leakedLease)
	} else if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
		t.Fatalf("role_admin_ro SELECT lease_token_hash err = %v, want PG 42501", err)
	}
	var adminCount int64
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT COUNT(*) FROM public.agent_session_commits WHERE agent_session_id = $1`, sessionA.UUID()).Scan(&adminCount); err != nil || adminCount != 1 {
		t.Fatalf("role_admin_ro SELECT count = %d (err=%v), want 1", adminCount, err)
	}
	var leakedPayload []byte
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT payload FROM public.agent_session_commits WHERE agent_session_id = $1 LIMIT 1`, sessionA.UUID()).Scan(&leakedPayload); err == nil {
		t.Fatalf("role_admin_ro SELECT payload unexpectedly succeeded: %s", string(leakedPayload))
	} else if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
		t.Fatalf("role_admin_ro SELECT payload err = %v, want PG 42501", err)
	}
	superConn, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatalf("connect superuser: %v", err)
	}
	t.Cleanup(func() { _ = superConn.Close(context.WithoutCancel(ctx)) })
	sysTx, err := superConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin role_system_ro tx: %v", err)
	}
	_, _ = sysTx.Exec(ctx, `SET LOCAL ROLE role_system_ro`)
	var sysSessionCount int64
	if qErr := sysTx.QueryRow(ctx, `SELECT COUNT(*) FROM public.agent_sessions WHERE id = $1`, sessionA.UUID()).Scan(&sysSessionCount); qErr != nil || sysSessionCount != 1 {
		_ = sysTx.Rollback(ctx)
		t.Fatalf("role_system_ro SELECT agent_sessions count = %d (err=%v), want 1", sysSessionCount, qErr)
	}
	var sysCount int64
	if qErr := sysTx.QueryRow(ctx, `SELECT COUNT(*) FROM public.agent_session_commits WHERE agent_session_id = $1`, sessionA.UUID()).Scan(&sysCount); qErr != nil || sysCount != 1 {
		_ = sysTx.Rollback(ctx)
		t.Fatalf("role_system_ro SELECT count = %d (err=%v), want 1", sysCount, qErr)
	}
	if qErr := sysTx.QueryRow(ctx, `SELECT lease_token_hash FROM public.agent_sessions WHERE id = $1`, sessionA.UUID()).Scan(&leakedLease); qErr == nil {
		_ = sysTx.Rollback(ctx)
		t.Fatalf("role_system_ro SELECT lease_token_hash unexpectedly succeeded: %q", leakedLease)
	} else if pgErr, ok := errors.AsType[*pgconn.PgError](qErr); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
		_ = sysTx.Rollback(ctx)
		t.Fatalf("role_system_ro SELECT lease_token_hash err = %v, want PG 42501", qErr)
	}
	_ = sysTx.Rollback(ctx)
	sysCommitTx, err := superConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin role_system_ro commit tx: %v", err)
	}
	_, _ = sysCommitTx.Exec(ctx, `SET LOCAL ROLE role_system_ro`)
	if qErr := sysCommitTx.QueryRow(ctx, `SELECT payload FROM public.agent_session_commits WHERE agent_session_id = $1 LIMIT 1`, sessionA.UUID()).Scan(&leakedPayload); qErr == nil {
		_ = sysCommitTx.Rollback(ctx)
		t.Fatalf("role_system_ro SELECT payload unexpectedly succeeded: %s", string(leakedPayload))
	} else if pgErr, ok := errors.AsType[*pgconn.PgError](qErr); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
		_ = sysCommitTx.Rollback(ctx)
		t.Fatalf("role_system_ro SELECT payload err = %v, want PG 42501", qErr)
	}
	_ = sysCommitTx.Rollback(ctx)

	_, adminRWErr := pools.AdminRW.RawPool().Exec(ctx, `SELECT 1 FROM public.agent_sessions LIMIT 1`)
	if pgErr, ok := errors.AsType[*pgconn.PgError](adminRWErr); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
		t.Fatalf("role_admin_rw SELECT agent_sessions err = %v, want PG 42501", adminRWErr)
	}

	// 5. Administrative deleting of agent_sessions cascades cleanly and Goose DownTo -> Up is reversible.
	if _, dErr := superConn.Exec(ctx, `DELETE FROM public.agent_sessions WHERE id = $1`, sessionA.UUID()); dErr != nil {
		t.Fatalf("superuser DELETE agent_sessions failed: %v", dErr)
	}
	var remainingCommits int64
	if qErr := superConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.agent_session_commits WHERE agent_session_id = $1`, sessionA.UUID()).Scan(&remainingCommits); qErr != nil || remainingCommits != 0 {
		t.Fatalf("cascaded commits count = %d (err=%v), want 0", remainingCommits, qErr)
	}

	connCfg, err := pgx.ParseConfig(testDB.Migrator)
	if err != nil {
		t.Fatalf("parse migrator DSN: %v", err)
	}
	sqlDB := stdlib.OpenDB(*connCfg)
	t.Cleanup(func() { _ = sqlDB.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatalf("goose.NewProvider failed: %v", err)
	}
	const agentCoreMigrationVersion int64 = 20261221075208
	var prevVersion int64
	for _, src := range provider.ListSources() {
		if src.Version < agentCoreMigrationVersion && src.Version > prevVersion {
			prevVersion = src.Version
		}
	}
	if _, err := provider.DownTo(ctx, prevVersion); err != nil {
		t.Fatalf("goose DownTo(%d) failed: %v", prevVersion, err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("goose Up after DownTo failed: %v", err)
	}
}

func TestAgentCoreFencingIdempotencyCASAndConcurrency(t *testing.T) {
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	// 1. BeginTurn with ExpectedTurnClock + VerifyOwnership fencing, plus StopTurn turn_open fencing.
	var turn1, turn2 domain.Session
	errLeaseLost := errors.New("lease lost before begin")
	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sessionID, TenantID: tenantID, Now: now}); err != nil {
			return err
		}
		// Active-turn write before BeginTurn (turn_open=false) must be rejected unless AllowClosedTurn=true.
		if _, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     domain.SessionFence{RevertClock: 0, TurnClock: 0},
			Commits:   []store.CommitInput{{Payload: domain.ProgressNotePayload{Message: "closed"}}},
			Now:       now,
		}); !hasErrCode(err, public.CodeClockConflict) {
			t.Fatalf("write before BeginTurn err = %v, want %s", err, public.CodeClockConflict)
		}
		// VerifyOwnership failure must abort BeginTurn without bumping turn_clock.
		if _, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			VerifyOwnership: func(_ context.Context, current domain.Session) error {
				if current.ID != sessionID || current.TurnClock != 0 || current.TurnOpen {
					t.Fatalf("expected the locked session before advancement, got %+v", current)
				}
				return errLeaseLost
			},
			Now: now,
		}); !errors.Is(err, errLeaseLost) {
			t.Fatalf("BeginTurn VerifyOwnership err = %v, want errLeaseLost", err)
		}
		zero := int64(0)
		// PG-native WithLease fencing: BeginTurn stores an irreversible SHA-256 digest and rejects stale leases under FOR UPDATE.
		leaseA := st.WithLease("lease-token-a")
		leaseB := st.WithLease("lease-token-b")
		baseline0, baseErr := st.GetSessionBaseline(txCtx, tx, tenantID, sessionID)
		if baseErr != nil || !baseline0.Exists || baseline0.TurnClock != 0 || baseline0.TurnOpen || baseline0.LeaseTokenHash != "" {
			t.Fatalf("initial baseline = (%+v, %v)", baseline0, baseErr)
		}
		var err error
		turn1, err = leaseA.BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID:               tenantID,
			SessionID:              sessionID,
			ExpectedTurnClock:      &zero,
			ExpectedLeaseTokenHash: &baseline0.LeaseTokenHash,
			Now:                    now,
		})
		if err != nil {
			return err
		}
		baseline1, baseErr := st.GetSessionBaseline(txCtx, tx, tenantID, sessionID)
		if baseErr != nil || !baseline1.Exists || baseline1.TurnClock != 1 || !baseline1.TurnOpen ||
			len(baseline1.LeaseTokenHash) != 64 || baseline1.LeaseTokenHash == "lease-token-a" {
			t.Fatalf("active baseline = (%+v, %v), want 64-char sha256 digest distinct from plaintext token", baseline1, baseErr)
		}
		// LockSessionMatchingBaseline rejects any drifted clock/open/lease baseline with ErrTurnLeaseLost.
		if _, driftErr := st.LockSessionMatchingBaseline(txCtx, tx, tenantID, sessionID, baseline0); !errors.Is(driftErr, store.ErrTurnLeaseLost) {
			t.Fatalf("drifted LockSessionMatchingBaseline err = %v, want ErrTurnLeaseLost", driftErr)
		}
		if _, staleLeaseErr := leaseB.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn1.Fence(),
			Commits:   []store.CommitInput{{Payload: domain.ProgressNotePayload{Message: "stale lease"}}},
			Now:       now,
		}); !hasErrCode(staleLeaseErr, public.CodeClockConflict) {
			t.Fatalf("stale lease AppendCommitGroup err = %v, want %s", staleLeaseErr, public.CodeClockConflict)
		}
		// Stale ExpectedTurnClock(0) or stale ExpectedLeaseTokenHash must be rejected now that turn_clock is 1.
		if _, staleErr := leaseA.BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID:          tenantID,
			SessionID:         sessionID,
			ExpectedTurnClock: &zero,
			Now:               now,
		}); !hasErrCode(staleErr, public.CodeClockConflict) {
			t.Fatalf("stale BeginTurn ExpectedTurnClock err = %v, want %s", staleErr, public.CodeClockConflict)
		}
		one := int64(1)
		wrongLeaseHash := "0000000000000000000000000000000000000000000000000000000000000000"
		if _, staleHashErr := leaseB.BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID:               tenantID,
			SessionID:              sessionID,
			ExpectedTurnClock:      &one,
			ExpectedLeaseTokenHash: &wrongLeaseHash,
			Now:                    now,
		}); !hasErrCode(staleHashErr, public.CodeClockConflict) {
			t.Fatalf("stale BeginTurn ExpectedLeaseTokenHash err = %v, want %s", staleHashErr, public.CodeClockConflict)
		}
		// StopTurn closes turn_open and clears lease_token_hash; active-turn write at same Fence is now rejected.
		stopped, err := leaseA.StopTurn(txCtx, tx, store.StopTurnParams{
			TenantID: tenantID, SessionID: sessionID, Fence: turn1.Fence(), Now: now,
		})
		if err != nil || stopped.TurnOpen {
			t.Fatalf("StopTurn = (%+v, %v), want TurnOpen=false", stopped, err)
		}
		if _, closedErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn1.Fence(),
			Commits:   []store.CommitInput{{Payload: domain.ProgressNotePayload{Message: "after stop"}}},
			Now:       now,
		}); !hasErrCode(closedErr, public.CodeClockConflict) {
			t.Fatalf("write after StopTurn err = %v, want %s", closedErr, public.CodeClockConflict)
		}
		turn2, err = st.BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID: tenantID, SessionID: sessionID, Now: now.Add(time.Second),
		})
		return err
	}); err != nil {
		t.Fatalf("turn lifecycle setup failed: %v", err)
	}
	if !turn2.TurnOpen || turn2.TurnClock != 2 {
		t.Fatalf("turn2 = %+v, want TurnClock=2 TurnOpen=true", turn2)
	}

	// 2. Concurrent non-main-track ProgressNote/Log commits do NOT advance MainTrackCommitIndex,
	// so ExpectedMainTrackIndex=0 still succeeds alongside SourceEventID idempotency.
	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn2.Fence(),
			Commits: []store.CommitInput{
				{Payload: domain.ProgressNotePayload{Message: "bg note"}},
				{Payload: domain.DiagnosticLogPayload{Code: "diag", Message: "ok"}},
			},
			Now: now,
		}); err != nil {
			return err
		}
		zero := int64(0)
		first, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:               tenantID,
			SessionID:              sessionID,
			Fence:                  turn2.Fence(),
			ExpectedMainTrackIndex: &zero,
			Commits: []store.CommitInput{{
				SourceEventID: "cmd-steer-1",
				Payload:       domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}},
			}},
			Now: now,
		})
		if err != nil || first.AlreadyCommitted || first.CommitIndex != 2 {
			t.Fatalf("first main-track commit = (%+v, %v), want ci=2 AlreadyCommitted=false", first, err)
		}
		// Exact retry with the same SourceEventID and original ExpectedMainTrackIndex=0 returns idempotently.
		retry, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:               tenantID,
			SessionID:              sessionID,
			Fence:                  turn2.Fence(),
			ExpectedMainTrackIndex: &zero,
			Commits: []store.CommitInput{{
				SourceEventID: "cmd-steer-1",
				Payload:       domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}},
			}},
			Now: now,
		})
		if err != nil || !retry.AlreadyCommitted || retry.CommitIndex != 2 {
			t.Fatalf("idempotent retry = (%+v, %v), want ci=2 AlreadyCommitted=true", retry, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("main-track + idempotency failed: %v", err)
	}

	// 3. 8 concurrent writers racing on ExpectedMainTrackIndex == 2 under turn2: 1 wins, 7 conflict.
	const racers = 8
	var (
		wg        sync.WaitGroup
		wins      atomic.Int32
		conflicts atomic.Int32
		mainAt2   = int64(2)
	)
	for idx := range racers {
		wg.Go(func() {
			runErr := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
				_, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
					TenantID:               tenantID,
					SessionID:              sessionID,
					Fence:                  turn2.Fence(),
					ExpectedMainTrackIndex: &mainAt2,
					Commits: []store.CommitInput{
						{Payload: domain.CompactionSummaryPayload{Summary: "race summary"}},
						{Payload: domain.ResumePayload{Reason: domain.ResumeReasonRecovery}},
					},
					Now: now.Add(time.Duration(idx) * time.Millisecond),
				})
				return appErr
			})
			switch {
			case runErr == nil:
				wins.Add(1)
			case hasErrCode(runErr, public.CodeClockConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected race error: %v", runErr)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 || conflicts.Load() != racers-1 {
		t.Fatalf("race outcomes wins=%d conflicts=%d, want 1 and %d", wins.Load(), conflicts.Load(), racers-1)
	}

	// 4. Exact-record CAS on ReplacePendingTool + CompleteToolCall + unknown Extra field preservation + SettlePendingTools.
	callA := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "call_a", Name: "tool_a", Arguments: jsontext.Value(`{"k":1}`)}
	callB := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "call_b", Name: "tool_b", Arguments: jsontext.Value(`{"k":2}`), Extra: jsontext.Value(`{"future_meta":"preserve_me"}`)}
	callC := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "call_c", Name: "tool_c", Arguments: jsontext.Value(`{"k":3}`)}
	callAUpgraded := callA
	callAUpgraded.Kind = domain.PendingCallKindSpawnTerminalAwait
	callAUpgraded.TerminalID = "term_prebound"
	callAUpgraded.DispatchTicket = "tkt_1"

	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn2.Fence(),
			Commits:   []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{callA, callB, callC}}}},
			Now:       now,
		}); err != nil {
			return err
		}
		if _, err := st.ReplacePendingTool(txCtx, tx, store.ReplacePendingToolParams{
			TenantID:     tenantID,
			SessionID:    sessionID,
			Fence:        turn2.Fence(),
			ExpectedCall: callA,
			NewCall:      callAUpgraded,
			Now:          now,
		}); err != nil {
			return err
		}
		// Stale worker holding pre-upgrade callA must fail exact-record CAS on CompleteToolCall!
		if _, err := st.CompleteToolCall(txCtx, tx, store.CompleteToolCallParams{
			TenantID:     tenantID,
			SessionID:    sessionID,
			Fence:        turn2.Fence(),
			ExpectedCall: callA,
			Result:       domain.ToolResult{Output: jsontext.Value(`{"stale":true}`)},
			Now:          now,
		}); !hasErrCode(err, public.CodeClockConflict) {
			t.Fatalf("stale-record CompleteToolCall err = %v, want %s", err, public.CodeClockConflict)
		}
		// Exact upgraded callA succeeds and preserves callB's Extra unknown field!
		resA, err := st.CompleteToolCall(txCtx, tx, store.CompleteToolCallParams{
			TenantID:     tenantID,
			SessionID:    sessionID,
			Fence:        turn2.Fence(),
			ExpectedCall: callAUpgraded,
			Result:       domain.ToolResult{Output: jsontext.Value(`{"ok":"a"}`)},
			Now:          now,
		})
		if err != nil || len(resA.Records) != 2 {
			t.Fatalf("CompleteToolCall(callAUpgraded) = (%+v, %v)", resA, err)
		}
		snapAfterA, ok := resA.Records[1].Payload.(domain.PendingToolsSnapshotPayload)
		if !ok {
			t.Fatalf("unexpected payload type %T", resA.Records[1].Payload)
		}
		if len(snapAfterA.Calls) != 2 || !snapAfterA.Calls[0].Equal(callB) {
			t.Fatalf("callB Extra field lost across sibling CompleteToolCall: %#v", snapAfterA.Calls)
		}
		// Atomically settle BOTH remaining calls (callB + callC) plus trailing [TurnAborted, Completed.Failure] in one commit_index!
		resBatch, err := st.SettlePendingTools(txCtx, tx, store.SettlePendingToolsParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn2.Fence(),
			Settlements: []store.PendingToolSettlement{
				{ExpectedCall: callB, Result: domain.ToolResult{Output: jsontext.Value(`{"ok":"b"}`)}},
				{ExpectedCall: callC, Result: domain.ToolResult{Output: jsontext.Value(`{"ok":"c"}`), IsError: true}},
			},
			TrailingCommits: []store.CommitInput{
				{Payload: domain.TurnAbortedPayload{AbortReason: domain.AbortReasonCancelled, Message: "cancelled after settle"}},
				{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, AbortReason: domain.AbortReasonCancelled, Message: "cancelled after settle"}},
			},
			Now: now,
		})
		if err != nil || len(resBatch.Records) != 5 {
			t.Fatalf("SettlePendingTools batch = (%+v, %v), want 5 records", resBatch, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("CAS & batch settle failed: %v", err)
	}

	// Verify final state reflects CompletedFailure(cancelled=true) cleanly.
	if err := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		stFinal, err := st.GetStateAt(rCtx, r, store.GetStateAtParams{TenantID: tenantID, SessionID: sessionID})
		if err != nil {
			return err
		}
		if stFinal.Stage != domain.StateStageCompletedFailure || !stFinal.FailureCancelled || stFinal.FailureReason != "cancelled after settle" {
			t.Fatalf("final state = %+v, want CompletedFailure(cancelled)", stFinal)
		}
		return nil
	}); err != nil {
		t.Fatalf("final state read failed: %v", err)
	}
}

func TestAgentCoreRevertToNormalizationAndCompletionAutoReset(t *testing.T) {
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	var turn domain.Session
	lastDispatched := int64(5)
	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sessionID, TenantID: tenantID, Now: now}); err != nil {
			return err
		}
		var err error
		turn, err = st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: sessionID, Now: now})
		if err != nil {
			return err
		}
		// 1: initial settings
		acpProvID := llm.NewProviderID()
		if _, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn.Fence(),
			Commits:   []store.CommitInput{{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: acpProvID, Protocol: llm.ProtocolACP}}},
			Now:       now,
		}); appErr != nil {
			return appErr
		}
		// 2: active ACP continuation + mixed AskUser (SteerTurn + SynchronousCLI) + open PendingTools
		if _, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn.Fence(),
			Commits: []store.CommitInput{
				{Payload: domain.ContinuationACPPayload{ProviderID: acpProvID, ExternalSessionID: "ext_1", LastDispatchedCommitIndex: &lastDispatched}},
				{Payload: domain.AskUserSnapshotPayload{Entries: []domain.AskUserEntry{
					{AskID: 1, Status: domain.AskUserStatusPending, DeliveryMode: domain.AskUserDeliverySteerTurn, Questions: jsontext.Value(`[{"q":"keep"}]`)},
					{AskID: 2, Status: domain.AskUserStatusPending, DeliveryMode: domain.AskUserDeliverySynchronousCLI, Questions: jsontext.Value(`[{"q":"drop"}]`)},
				}}},
				{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{
					{InstanceID: domain.NewToolInstanceID(), CallID: "run_1", Name: "spawn_terminal", TerminalID: "term_1"},
				}}},
			},
			Now: now,
		}); appErr != nil {
			return appErr
		}
		// 3: Completed.Failure without explicit Snapshot.PendingTools MUST auto-append empty Snapshot.PendingTools.
		compRes, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Fence:     turn.Fence(),
			Commits:   []store.CommitInput{{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "boom"}}},
			Now:       now,
		})
		if err != nil {
			return err
		}
		if len(compRes.Records) != 2 || compRes.Records[1].CommitType != domain.CommitTypeSnapshotPendingTools {
			t.Fatalf("Completed.Failure did not auto-append empty Snapshot.PendingTools: %+v", compRes.Records)
		}
		return nil
	}); err != nil {
		t.Fatalf("setup failed: %v", err)
	}

	// Verify RevertTo(0) is rejected, wrong TurnClock is rejected, and RevertTo(2) normalizes:
	// - Continuation.Invalid with clamped HistoryUpperBound = 2
	// - AskUser drops SynchronousCLI ask #2 while retaining SteerTurn ask #1
	// - Retained PendingTool run_1 is settled as interrupted Work.CompletedTool + empty Snapshot.PendingTools
	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.RevertTo(txCtx, tx, store.RevertToParams{
			TenantID: tenantID, SessionID: sessionID, Fence: turn.Fence(), TargetCommitIndex: 0, Now: now,
		}); !hasErrCode(err, public.CodeInvalidCommitIndex) {
			t.Fatalf("RevertTo(0) err = %v, want %s", err, public.CodeInvalidCommitIndex)
		}
		if _, err := st.RevertTo(txCtx, tx, store.RevertToParams{
			TenantID: tenantID, SessionID: sessionID, Fence: domain.SessionFence{RevertClock: 0, TurnClock: 99}, TargetCommitIndex: 2, Now: now,
		}); !hasErrCode(err, public.CodeClockConflict) {
			t.Fatalf("RevertTo(wrong turn_clock) err = %v, want %s", err, public.CodeClockConflict)
		}
		reverted, err := st.RevertTo(txCtx, tx, store.RevertToParams{
			TenantID:          tenantID,
			SessionID:         sessionID,
			Fence:             turn.Fence(),
			TargetCommitIndex: 2,
			TrailingCommits:   []store.CommitInput{{Payload: domain.ProgressNotePayload{Message: "History reverted.", SystemNotice: true}}},
			Now:               now,
		})
		if err != nil {
			return err
		}
		if reverted.RevertClock != 1 || reverted.HeadCommitIndex != 3 {
			t.Fatalf("reverted = %+v, want revert_clock=1 head=3 (with normalization group)", reverted)
		}
		stored, readErr := st.GetSession(txCtx, tx, tenantID, sessionID)
		if readErr != nil || stored.Fence() != reverted.Fence() || stored.HeadCommitIndex != reverted.HeadCommitIndex ||
			stored.MainTrackCommitIndex != reverted.MainTrackCommitIndex {
			t.Fatalf("revert and locked read disagree: %+v vs %+v, %v", reverted, stored, readErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("revert tx failed: %v", err)
	}

	if err := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		normParts, err := st.GetCommitExact(rCtx, r, store.GetCommitExactParams{TenantID: tenantID, SessionID: sessionID, CommitIndex: 3})
		if err != nil {
			return err
		}
		var sawInvalidCont, sawAskCleanup, sawInterruptedTool, sawEmptyPending, sawNotice bool
		for _, rec := range normParts {
			switch p := rec.Payload.(type) {
			case domain.ContinuationInvalidPayload:
				if p.Reason == "revert" && p.HistoryUpperBound != nil && *p.HistoryUpperBound == 2 {
					sawInvalidCont = true
				}
			case domain.AskUserSnapshotPayload:
				if len(p.Entries) == 1 && p.Entries[0].AskID == 1 {
					sawAskCleanup = true
				}
			case domain.CompletedToolPayload:
				if p.Call.CallID == "run_1" && p.Result.IsError {
					sawInterruptedTool = true
				}
			case domain.PendingToolsSnapshotPayload:
				if len(p.Calls) == 0 {
					sawEmptyPending = true
				}
			case domain.ProgressNotePayload:
				if p.SystemNotice && p.Message == "History reverted." {
					sawNotice = true
				}
			}
		}
		if !sawInvalidCont || !sawAskCleanup || !sawInterruptedTool || !sawEmptyPending || !sawNotice {
			t.Fatalf("missing revert normalization artifacts (cont=%v ask=%v tool=%v pend=%v notice=%v): %+v",
				sawInvalidCont, sawAskCleanup, sawInterruptedTool, sawEmptyPending, sawNotice, normParts)
		}
		// Projected state must be ToolCompleted (NOT stale ToolPending!).
		stAfter, err := st.GetStateAt(rCtx, r, store.GetStateAtParams{TenantID: tenantID, SessionID: sessionID})
		if err != nil || stAfter.Stage != domain.StateStageToolCompleted {
			t.Fatalf("post-revert GetStateAt = (%+v, %v), want ToolCompleted", stAfter, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("post-revert verification failed: %v", err)
	}
}

func TestAgentCoreStateProjectionThreeLayerFoldingAndPosSpan(t *testing.T) {
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()
	awaitTimeout := now.Add(time.Minute)

	commitGroups := [][]domain.CommitPayload{
		// 1: outer anchor user message
		{domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}}}},
		// 2: transparent SwitchRepair after UserMessage (GetStateAt(2) must STILL return UserMessage).
		{domain.CompactionSwitchRepairPayload{Protocol: llm.ProtocolResponses, Items: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"hello"}}`)}}},
		// 3: folded work reasoning + non-system ProgressNote (folds into work interval!)
		{
			domain.ReasoningPayload{VisibleText: "thinking"},
			domain.ProgressNotePayload{Message: "step 1 done", SystemNotice: false},
		},
		// 4: folded work completed tool + outer anchor AssistantFinal sharing commit_index=4
		{
			domain.CompletedToolPayload{Call: domain.ToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "c1", Name: "ls"}},
			domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "all done"}}},
		},
		// 5: outer anchor SystemNotice ProgressNote (seals outer work group!)
		{domain.ProgressNotePayload{Message: "History reverted.", SystemNotice: true}},
		// 6: trailing work item + trailing non-system ProgressNote + open await pending call
		{
			domain.WorkUnknownPayload{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"future"}`)},
			domain.ProgressNotePayload{Message: "still working"},
			domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{InstanceID: domain.NewToolInstanceID(), CallID: "aw_1", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &awaitTimeout}}},
		},
	}

	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sessionID, TenantID: tenantID, Now: now}); err != nil {
			return err
		}
		turn, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: sessionID, Now: now})
		if err != nil {
			return err
		}
		// Deliberately use reverse timestamps on groups 3 and 4 (t3=now+10s, t4=now+5s) to prove
		// FirstCreatedAt and LastCreatedAt come from the exact FirstPos and LastPos rows, not MAX(created_at).
		groupTimes := []time.Time{
			now,
			now.Add(1 * time.Second),
			now.Add(10 * time.Second),
			now.Add(5 * time.Second),
			now.Add(12 * time.Second),
			now.Add(15 * time.Second),
		}
		for i, grp := range commitGroups {
			inputs := make([]store.CommitInput, len(grp))
			for j, p := range grp {
				inputs[j] = store.CommitInput{Payload: p}
			}
			if _, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID:  tenantID,
				SessionID: sessionID,
				Fence:     turn.Fence(),
				Commits:   inputs,
				Now:       groupTimes[i],
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed commits failed: %v", err)
	}

	if err := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		// GetStateAt(2) skips transparent SwitchRepair and projects UserMessage.
		at2 := int64(2)
		st2, err := st.GetStateAt(rCtx, r, store.GetStateAtParams{TenantID: tenantID, SessionID: sessionID, UpToCommitIndex: &at2})
		if err != nil || st2.Stage != domain.StateStageUserMessage {
			t.Fatalf("GetStateAt(2) = (%+v, %v), want UserMessage (transparent SwitchRepair skipped)", st2, err)
		}

		// Outer anchors A = I - P are: (1,0) UserMessage, (2,0) SwitchRepair, (4,1) AssistantFinal, (5,0) SystemNotice ProgressNote.
		// Non-system ProgressNote (3,1) and (6,1) fold inside work intervals S = W U P!
		// Page 1 (limit=2) returns [(4,1), (5,0)] with HasMore=true, OpenPendingCount=1,
		// TrailingWork = {WorkCount: 1, ProgressNoteCount: 1, FirstPos: (6,0), LastPos: (6,1)}.
		page1, err := st.ListTopLevelIndex(rCtx, r, store.ListTopLevelIndexParams{
			TenantID: tenantID, SessionID: sessionID, Limit: 2,
		})
		if err != nil {
			return err
		}
		if !page1.HasMore || len(page1.Entries) != 2 || page1.OpenPendingCount != 1 {
			t.Fatalf("page1 metadata mismatch: %+v", page1)
		}
		// Entry 0 is (4,1) AssistantFinal; preceding S between (2,0) and (4,1) is (3,0) Reasoning (t=now+10s),
		// (3,1) ProgressNote, and (4,0) CompletedTool (t=now+5s). FirstCreatedAt must be now+10s and LastCreatedAt must be now+5s.
		e0 := page1.Entries[0]
		if e0.Record.Pos() != (public.CommitPos{CommitIndex: 4, PartIndex: 1}) ||
			e0.PrecedingWork.WorkCount != 2 || e0.PrecedingWork.ProgressNoteCount != 1 ||
			e0.PrecedingWork.FirstPos == nil || *e0.PrecedingWork.FirstPos != (public.CommitPos{CommitIndex: 3, PartIndex: 0}) ||
			e0.PrecedingWork.FirstCreatedAt == nil || !e0.PrecedingWork.FirstCreatedAt.Equal(now.Add(10*time.Second)) ||
			e0.PrecedingWork.LastPos == nil || *e0.PrecedingWork.LastPos != (public.CommitPos{CommitIndex: 4, PartIndex: 0}) ||
			e0.PrecedingWork.LastCreatedAt == nil || !e0.PrecedingWork.LastCreatedAt.Equal(now.Add(5*time.Second)) {
			t.Fatalf("page1[0] 3-layer work summary mismatch: %+v", e0)
		}
		// Expand [FirstPos, LastPos] via ListCommitsInPosSpan: must NOT include (4,1) AssistantFinal!
		expanded, err := st.ListCommitsInPosSpan(rCtx, r, store.ListCommitsInPosSpanParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			FromPos:   e0.PrecedingWork.FirstPos,
			ToPos:     e0.PrecedingWork.LastPos,
		})
		if err != nil || len(expanded) != 3 || expanded[2].Pos() != (public.CommitPos{CommitIndex: 4, PartIndex: 0}) {
			t.Fatalf("ListCommitsInPosSpan expansion mismatch: %+v (err=%v)", expanded, err)
		}
		// TrailingWork covers (6,0) WorkUnknown and (6,1) non-system ProgressNote (both at now+15s).
		if page1.TrailingWork.WorkCount != 1 || page1.TrailingWork.ProgressNoteCount != 1 ||
			page1.TrailingWork.FirstPos == nil || *page1.TrailingWork.FirstPos != (public.CommitPos{CommitIndex: 6, PartIndex: 0}) ||
			page1.TrailingWork.FirstCreatedAt == nil || !page1.TrailingWork.FirstCreatedAt.Equal(now.Add(15*time.Second)) ||
			page1.TrailingWork.LastPos == nil || *page1.TrailingWork.LastPos != (public.CommitPos{CommitIndex: 6, PartIndex: 1}) ||
			page1.TrailingWork.LastCreatedAt == nil || !page1.TrailingWork.LastCreatedAt.Equal(now.Add(15*time.Second)) {
			t.Fatalf("page1 TrailingWork mismatch: %+v", page1.TrailingWork)
		}

		// Page 2 before (4,1) returns [(1,0), (2,0)], HasMore=false.
		before := e0.Record.Pos()
		page2, err := st.ListTopLevelIndex(rCtx, r, store.ListTopLevelIndexParams{
			TenantID: tenantID, SessionID: sessionID, Before: &before, Limit: 2,
		})
		if err != nil || page2.HasMore || len(page2.Entries) != 2 || page2.Entries[0].Record.CommitIndex != 1 {
			t.Fatalf("page2 mismatch: %+v (err=%v)", page2, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("3-layer folding read failed: %v", err)
	}
}

func TestAgentCoreQueryPlansUseIndexes(t *testing.T) {
	ctx := t.Context()
	testDB, pools, st := openTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	tenantID := uuid.NewV7()
	targetSession := public.NewSessionID()
	largeSession := public.NewSessionID()

	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		for sIdx := range 9 {
			sid := public.NewSessionID()
			groups := 20
			switch sIdx {
			case 0:
				sid = targetSession
			case 8:
				sid = largeSession
				groups = 200
			}
			if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sid, TenantID: tenantID, Now: now}); err != nil {
				return err
			}
			turn, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: sid, Now: now})
			if err != nil {
				return err
			}
			for g := range groups {
				batch := make([]store.CommitInput, 10)
				for j := range 10 {
					var p domain.CommitPayload = domain.ProgressNotePayload{Message: "note"}
					switch {
					case j == 1:
						p = domain.PendingToolsSnapshotPayload{Calls: nil}
					case j == 2:
						p = domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "vis-plan"}
					case j == 3:
						p = domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc"}
					case (g*10+j)%5 == 0:
						p = domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "msg"}}}
					}
					batch[j] = store.CommitInput{Payload: p}
				}
				if _, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
					TenantID:  tenantID,
					SessionID: sid,
					Fence:     turn.Fence(),
					Commits:   batch,
					Now:       now,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sessions failed: %v", err)
	}

	migConn := testDB.OpenMigrator(t)
	if _, err := migConn.Exec(ctx, `VACUUM ANALYZE public.agent_session_commits`); err != nil {
		t.Fatalf("VACUUM ANALYZE failed: %v", err)
	}

	reads, tracer := traceSessionQueries(t, pools.App)

	const typeCommitIdx = "idx_agent_session_commits_tenant_session_type_commit"

	queries := []struct {
		name               string
		sqlName            string
		read               func(context.Context, db.Reader) error
		wantIndex          string
		wantMinIndexScans  int
		wantMinCommitScans int
		forbidSort         bool
		forceGenericPlan   bool
	}{
		{
			name:    "GetLatestCommitByType",
			sqlName: "GetLatestCommitByType",
			read: func(ctx context.Context, r db.Reader) error {
				_, _, err := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
					TenantID:   tenantID,
					SessionID:  targetSession,
					CommitType: domain.CommitTypeSnapshotPendingTools,
				})
				return err
			},
			wantIndex:          typeCommitIdx,
			wantMinIndexScans:  1,
			wantMinCommitScans: 1,
		},
		{
			name:    "GetStateSnapshot",
			sqlName: "GetStateSnapshot",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.GetStateAt(ctx, r, store.GetStateAtParams{
					TenantID:  tenantID,
					SessionID: targetSession,
				})
				return err
			},
			wantIndex:          typeCommitIdx,
			wantMinIndexScans:  2,
			wantMinCommitScans: 3,
		},
		{
			name:    "ListCommitsInPosSpanAll",
			sqlName: "ListCommitsInPosSpanAll",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.ListCommitsInPosSpan(ctx, r, store.ListCommitsInPosSpanParams{
					TenantID:  tenantID,
					SessionID: targetSession,
					FromPos:   &public.CommitPos{CommitIndex: 1},
					ToPos:     &public.CommitPos{CommitIndex: 10, PartIndex: 5},
				})
				return err
			},
			wantIndex:          "uq_agent_session_commits_tenant_session_commit",
			wantMinIndexScans:  1,
			wantMinCommitScans: 1,
		},
		{
			name:    "ListTopLevelIndexFirst_Observe",
			sqlName: "ListTopLevelIndexFirst",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.ListTopLevelIndex(ctx, r, store.ListTopLevelIndexParams{
					TenantID:  tenantID,
					SessionID: targetSession,
					Limit:     20,
				})
				return err
			},
			wantIndex:          typeCommitIdx,
			wantMinIndexScans:  1,
			wantMinCommitScans: 3,
		},
		{
			name:    "ListTopLevelIndexBefore_Observe",
			sqlName: "ListTopLevelIndexBefore",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.ListTopLevelIndex(ctx, r, store.ListTopLevelIndexParams{
					TenantID:  tenantID,
					SessionID: targetSession,
					Limit:     20,
					Before:    &public.CommitPos{CommitIndex: 500},
				})
				return err
			},
			wantIndex:          typeCommitIdx,
			wantMinIndexScans:  1,
			wantMinCommitScans: 2,
		},
		{
			name:    "ListTopLevelIndexFirst_ChatHistory",
			sqlName: "ListTopLevelIndexFirst",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.ListTopLevelIndex(ctx, r, store.ListTopLevelIndexParams{
					TenantID:    tenantID,
					SessionID:   targetSession,
					Limit:       20,
					ChatHistory: true,
				})
				return err
			},
			wantIndex:          typeCommitIdx,
			wantMinIndexScans:  1,
			wantMinCommitScans: 3,
		},
		{
			name:    "ListTopLevelIndexBefore_ChatHistory",
			sqlName: "ListTopLevelIndexBefore",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.ListTopLevelIndex(ctx, r, store.ListTopLevelIndexParams{
					TenantID:    tenantID,
					SessionID:   targetSession,
					Limit:       20,
					Before:      &public.CommitPos{CommitIndex: 500},
					ChatHistory: true,
				})
				return err
			},
			wantIndex:          typeCommitIdx,
			wantMinIndexScans:  1,
			wantMinCommitScans: 2,
		},
		{
			name:    "ListChatWorkInPosSpan_GenericPlan",
			sqlName: "ListChatWorkInPosSpan",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.ListChatWorkInPosSpan(ctx, r, store.ListCommitsInPosSpanParams{
					TenantID:  tenantID,
					SessionID: targetSession,
					FromPos:   &public.CommitPos{CommitIndex: 1},
					ToPos:     &public.CommitPos{CommitIndex: 10, PartIndex: 5},
					Limit:     33,
				})
				return err
			},
			wantIndex:          "uq_agent_session_commits_tenant_session_commit",
			wantMinIndexScans:  1,
			wantMinCommitScans: 1,
			forbidSort:         true,
			forceGenericPlan:   true,
		},
		{
			name:    "ListChatWorkInPosSpan_LargeSpan",
			sqlName: "ListChatWorkInPosSpan",
			read: func(ctx context.Context, r db.Reader) error {
				_, err := st.ListChatWorkInPosSpan(ctx, r, store.ListCommitsInPosSpanParams{
					TenantID:  tenantID,
					SessionID: largeSession,
					FromPos:   &public.CommitPos{CommitIndex: 1},
					ToPos:     &public.CommitPos{CommitIndex: 150, PartIndex: 5},
					Limit:     33,
				})
				return err
			},
			wantIndex:          "uq_agent_session_commits_tenant_session_commit",
			wantMinIndexScans:  1,
			wantMinCommitScans: 1,
			forbidSort:         true,
		},
	}

	for _, q := range queries {
		tracer.query = pgx.TraceQueryStartData{}
		if err := reads.WithinTenantRead(ctx, tenantID, q.read); err != nil {
			t.Fatalf("read %s: %v", q.name, err)
		}
		if !strings.HasPrefix(tracer.query.SQL, "-- name: "+q.sqlName+" ") {
			t.Fatalf("%s did not capture production sqlc query %s", q.name, q.sqlName)
		}
		tx, err := pools.App.RawPool().Begin(ctx)
		if err != nil {
			t.Fatalf("begin EXPLAIN tx for %s: %v", q.name, err)
		}
		if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID.String()); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("set tenant for %s: %v", q.name, err)
		}
		var planJSON []byte
		if q.forceGenericPlan {
			if _, err = tx.Exec(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err == nil {
				const stmtName = "explain_generic_stmt"
				if _, err = tx.Exec(ctx, "PREPARE "+stmtName+" AS "+tracer.query.SQL); err == nil {
					execArgs := formatExplainExecArgs(t, q.name, tracer.query.Args)
					err = tx.QueryRow(
						ctx,
						"EXPLAIN (FORMAT JSON) EXECUTE "+stmtName+"("+strings.Join(execArgs, ", ")+")",
					).Scan(&planJSON)
					_, _ = tx.Exec(ctx, "DEALLOCATE "+stmtName)
				}
			}
		} else {
			err = tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON)\n"+tracer.query.SQL, tracer.query.Args...).Scan(&planJSON)
		}
		_ = tx.Rollback(ctx)
		if err != nil {
			t.Fatalf("EXPLAIN %s failed: %v", q.name, err)
		}
		assertExplainPlanTree(t, q.name, planJSON, q.wantIndex, q.wantMinIndexScans, q.wantMinCommitScans)
		if q.forbidSort {
			assertExplainNoSort(t, q.name, planJSON)
		}
	}
}

func TestAgentCoreFencedWritePlansAndPaths(t *testing.T) {
	ctx := t.Context()
	testDB, pools, st := openTestEnv(t)

	// Verify the migration dropped the unused global GIN index and set fillfactor=70 on agent_sessions.
	migConn := testDB.OpenMigrator(t)
	var ginCount int
	if err := migConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'idx_agent_session_commits_tool_instances'`).Scan(&ginCount); err != nil {
		t.Fatalf("check dropped GIN index: %v", err)
	}
	if ginCount != 0 {
		t.Fatalf("idx_agent_session_commits_tool_instances still exists (%d)", ginCount)
	}
	var relOpts []string
	if err := migConn.QueryRow(ctx, `SELECT COALESCE(reloptions, ARRAY[]::text[]) FROM pg_class WHERE oid = 'public.agent_sessions'::regclass`).Scan(&relOpts); err != nil {
		t.Fatalf("check agent_sessions reloptions: %v", err)
	}
	if !slices.Contains(relOpts, "fillfactor=70") {
		t.Fatalf("agent_sessions reloptions = %v, want fillfactor=70", relOpts)
	}

	tenantID := uuid.NewV7()
	targetSession := public.NewSessionID()
	leased := st.WithLease("lease-explain-token")

	// Seed enough sessions and commits so planner cost reflects realistic non-tiny tables.
	if err := pools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		for range 500 {
			sid := public.NewSessionID()
			if _, _, createErr := leased.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tenantID, ID: sid,
			}, []store.CommitInput{
				{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-4o"}},
				{Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "seed"}}}},
			}); createErr != nil {
				return createErr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sessions failed: %v", err)
	}
	if _, err := migConn.Exec(ctx, `VACUUM ANALYZE public.agent_sessions, public.agent_session_commits`); err != nil {
		t.Fatalf("VACUUM ANALYZE failed: %v", err)
	}

	tracedWorker, tracer := traceSessionQueries(t, pools.Worker)
	var sess domain.Session
	var err error
	if err = tracedWorker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var createErr error
		sess, _, createErr = leased.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
			TenantID: tenantID, ID: targetSession,
		}, []store.CommitInput{
			{SourceEventID: "open-msg:settings", Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-4o"}},
			{SourceEventID: "open-msg", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}},
		})
		return createErr
	}); err != nil {
		t.Fatalf("CreateSessionAndOpenTurn: %v", err)
	}

	if sess.CommitSeq != 1 {
		t.Fatalf("initial CommitSeq = %d, want 1", sess.CommitSeq)
	}

	explainCaptured := func(wantName, wantIndex string, wantMinCommitScans int) {
		t.Helper()
		if !strings.HasPrefix(tracer.query.SQL, "-- name: "+wantName+" ") {
			t.Fatalf("captured SQL %q, want prefix %q", tracer.query.SQL, "-- name: "+wantName)
		}
		for _, mode := range []string{"auto", "force_generic_plan"} {
			tx, txErr := pools.Worker.RawPool().Begin(ctx)
			if txErr != nil {
				t.Fatalf("begin EXPLAIN tx (%s %s): %v", wantName, mode, txErr)
			}
			if _, txErr = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID.String()); txErr != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("set tenant (%s): %v", wantName, txErr)
			}
			if _, txErr = tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode); txErr != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("set plan_cache_mode (%s): %v", wantName, txErr)
			}
			var planJSON []byte
			txErr = tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON)\n"+tracer.query.SQL, tracer.query.Args...).Scan(&planJSON)
			_ = tx.Rollback(ctx)
			if txErr != nil {
				t.Fatalf("EXPLAIN %s (%s) failed: %v", wantName, mode, txErr)
			}
			assertExplainPlanTree(t, wantName+"("+mode+")", planJSON, wantIndex, 1, wantMinCommitScans)
		}
	}

	// 1. Checking a cached head only reads the indexed session row.
	tracer.query = pgx.TraceQueryStartData{}
	if err = db.SingleTenantRead(ctx, tracedWorker, tenantID, func(rCtx context.Context, r db.Reader) error {
		base, readErr := leased.GetSessionBaseline(rCtx, r, tenantID, targetSession)
		if readErr == nil && (!base.TurnOpen || base.CommitSeq != sess.CommitSeq) {
			t.Fatalf("cached head check: open=%t, seq=%d, want true, %d", base.TurnOpen, base.CommitSeq, sess.CommitSeq)
		}
		return readErr
	}); err != nil {
		t.Fatalf("GetSessionBaseline: %v", err)
	}
	explainCaptured("GetSessionBaseline", "uq_agent_sessions_tenant_id", 0)

	// 2. AppendCommitGroupFenced inserts pending tools in one statement.
	call := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(),
		CallID:     "call-1",
		Name:       "search",
		Arguments:  jsontext.Value(`{"q":"test"}`),
	}
	tracer.query = pgx.TraceQueryStartData{}
	var toolCommitRes store.AppendCommitGroupResult
	if err = tracedWorker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var appErr error
		toolCommitRes, appErr = leased.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:               tenantID,
			SessionID:              targetSession,
			Fence:                  sess.Fence(),
			ExpectedMainTrackIndex: &sess.MainTrackCommitIndex,
			ExpectedHeadIndex:      &sess.HeadCommitIndex,
			ExpectedCommitSeq:      &sess.CommitSeq,
			Commits: []store.CommitInput{
				{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}},
				{Payload: domain.ProviderRequestLogPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-4o"}},
			},
		})
		return appErr
	}); err != nil {
		t.Fatalf("AppendCommitGroupFenced (tool calls): %v", err)
	}
	explainCaptured("AppendCommitGroupFenced", "uq_agent_sessions_tenant_id", 2)
	sess.HeadCommitIndex = toolCommitRes.CommitIndex
	sess.MainTrackCommitIndex = toolCommitRes.CommitIndex
	sess.CommitSeq++

	// 3. SettlePendingToolsFenced settles tool call in 1 statement without reading agent_session_commits.
	tracer.query = pgx.TraceQueryStartData{}
	var settleRes store.AppendCommitGroupResult
	if err = tracedWorker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var setErr error
		settleRes, setErr = leased.SettlePendingTools(txCtx, tx, store.SettlePendingToolsParams{
			TenantID:             tenantID,
			SessionID:            targetSession,
			Fence:                sess.Fence(),
			ExpectedHeadIndex:    &sess.HeadCommitIndex,
			ExpectedCommitSeq:    &sess.CommitSeq,
			ExpectedPendingCalls: []domain.PendingToolCall{call},
			Settlements: []store.PendingToolSettlement{{
				ExpectedCall: call,
				Result:       domain.ToolResult{Output: jsontext.Value(`"ok"`)},
			}},
		})
		return setErr
	}); err != nil {
		t.Fatalf("SettlePendingToolsFenced: %v", err)
	}
	explainCaptured("SettlePendingToolsFenced", "uq_agent_sessions_tenant_id", 0)
	sess.HeadCommitIndex = settleRes.CommitIndex
	sess.MainTrackCommitIndex = settleRes.CommitIndex
	sess.CommitSeq++

	// 4. GetExistingSessionAdmission uses index scans on agent_sessions and agent_session_commits.
	tracer.query = pgx.TraceQueryStartData{}
	if err = db.SingleTenantRead(ctx, tracedWorker, tenantID, func(rCtx context.Context, r db.Reader) error {
		adm, admErr := st.GetExistingSessionAdmission(rCtx, r, store.ExistingSessionAdmissionParams{
			TenantID:         tenantID,
			SessionID:        targetSession,
			SourceEventIDs:   []string{"fresh-msg"},
			OpeningMessageID: "open-msg",
		})
		if admErr != nil {
			return admErr
		}
		if !adm.OpeningIsUserMessage || adm.HasRecordedSourceID || !adm.HasSettings {
			t.Fatalf("unexpected GetExistingSessionAdmission = %+v", adm)
		}
		return nil
	}); err != nil {
		t.Fatalf("GetExistingSessionAdmission: %v", err)
	}
	explainCaptured("GetExistingSessionAdmission", "uq_agent_sessions_tenant_id", 2)

	// 5. HasToolInstanceIDs uses an index scan on agent_session_commits cleanly without the dropped GIN index.
	if err = tracedWorker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, dupErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: targetSession, Fence: sess.Fence(),
			Commits: []store.CommitInput{{Payload: domain.CompletedToolPayload{Call: call.ToolCall()}}},
		})
		if !hasErrCode(dupErr, public.CodeClockConflict) {
			t.Fatalf("duplicate instance_id = %v, want CodeClockConflict", dupErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("duplicate instance_id check: %v", err)
	}
	explainCaptured("HasToolInstanceIDs", "", 1)
}

func TestReadCommittedConcurrentFencedCommitSeq(t *testing.T) {
	_, pools, st := openTestEnv(t)
	leased := st.WithLease("lease-epq-test")
	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	callA := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "call-a", Name: "tool_a", Arguments: jsontext.Value(`{"a":1}`),
	}
	callB := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "call-b", Name: "tool_b", Arguments: jsontext.Value(`{"b":2}`),
	}
	sess := seedPendingSessionForEPQ(t, pools.Worker, leased, tenantID, sessionID, []domain.PendingToolCall{callA, callB})

	// Tx1 settles a call while Tx2 waits to append at the old head. EvalPlanQual
	// must reject the stale commit_seq before Tx2 attempts a duplicate insert.
	runConcurrentAppendEPQ(t, pools.Worker, leased, sess, callA)

	// Part B: Tx2 calls SettlePendingToolsFenced for sibling callD with stale CommitSeq/head while
	// Tx1 holds FOR UPDATE and settles callC. Under READ COMMITTED EvalPlanQual, SettlePendingToolsFenced
	// must update 0 rows (zero 23505 abort) and fall back cleanly inside the same tx to settle callD.
	callC := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "call-c", Name: "tool_c", Arguments: jsontext.Value(`{"c":3}`),
	}
	callD := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "call-d", Name: "tool_d", Arguments: jsontext.Value(`{"d":4}`),
	}
	sessionID2 := public.NewSessionID()
	sess2 := seedPendingSessionForEPQ(t, pools.Worker, leased, tenantID, sessionID2, []domain.PendingToolCall{callC, callD})
	runConcurrentSettlePendingToolsEPQ(t, pools.Worker, leased, sess2, callC, callD)
}

func seedPendingSessionForEPQ(
	t *testing.T,
	pool *db.Pool,
	leased *store.Store,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	calls []domain.PendingToolCall,
) domain.Session {
	t.Helper()
	var sess domain.Session
	if err := pool.WithinTenantTx(t.Context(), tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var err error
		sess, _, err = leased.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
			TenantID: tenantID, ID: sessionID,
		}, []store.CommitInput{
			{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-4o"}},
			{Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}}},
		})
		if err != nil {
			return err
		}
		res, err := leased.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:               tenantID,
			SessionID:              sessionID,
			Fence:                  sess.Fence(),
			ExpectedMainTrackIndex: &sess.MainTrackCommitIndex,
			ExpectedHeadIndex:      &sess.HeadCommitIndex,
			ExpectedCommitSeq:      &sess.CommitSeq,
			Commits: []store.CommitInput{
				{Payload: domain.PendingToolsSnapshotPayload{Calls: calls}},
			},
		})
		if err != nil {
			return err
		}
		sess.HeadCommitIndex = res.CommitIndex
		sess.MainTrackCommitIndex = res.CommitIndex
		sess.CommitSeq++
		return nil
	}); err != nil {
		t.Fatalf("seedPendingSessionForEPQ: %v", err)
	}
	return sess
}

func runConcurrentAppendEPQ(
	t *testing.T,
	pool *db.Pool,
	leased *store.Store,
	staleSess domain.Session,
	callA domain.PendingToolCall,
) {
	t.Helper()
	ctx := t.Context()
	tx1Locked := make(chan struct{})
	releaseTx1 := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTx1) }) }
	defer release()
	tx1ErrCh := make(chan error, 1)
	tx2ErrCh := make(chan error, 1)

	go func() {
		tx1ErrCh <- pool.WithinTenantTx(ctx, staleSess.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			if _, err := leased.LockTurn(txCtx, tx, store.StopTurnParams{
				TenantID: staleSess.TenantID, SessionID: staleSess.ID, Fence: staleSess.Fence(),
			}); err != nil {
				close(tx1Locked)
				return err
			}
			close(tx1Locked)
			<-releaseTx1
			_, err := leased.SettlePendingTools(txCtx, tx, store.SettlePendingToolsParams{
				TenantID:  staleSess.TenantID,
				SessionID: staleSess.ID,
				Fence:     staleSess.Fence(),
				Settlements: []store.PendingToolSettlement{{
					ExpectedCall: callA,
					Result:       domain.ToolResult{Output: jsontext.Value(`"a"`)},
				}},
			})
			return err
		})
	}()

	<-tx1Locked
	go func() {
		tx2ErrCh <- pool.WithinTenantTx(ctx, staleSess.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			_, err := leased.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID:               staleSess.TenantID,
				SessionID:              staleSess.ID,
				Fence:                  staleSess.Fence(),
				ExpectedMainTrackIndex: &staleSess.MainTrackCommitIndex,
				ExpectedHeadIndex:      &staleSess.HeadCommitIndex,
				ExpectedCommitSeq:      &staleSess.CommitSeq,
				Commits:                []store.CommitInput{{Payload: domain.DiagnosticLogPayload{Code: public.CodeClockConflict, Message: "stale append"}}},
			})
			// A 23505 mapped to the same error code would leave the transaction aborted.
			if _, readErr := leased.GetSessionBaseline(txCtx, tx, staleSess.TenantID, staleSess.ID); readErr != nil {
				return readErr
			}
			return err
		})
	}()

	waitForPGQueryRowLock(t, pool, "AppendCommitGroupFenced")
	release()

	if err := <-tx1ErrCh; err != nil {
		t.Fatalf("tx1 leased settle failed: %v", err)
	}
	if err := <-tx2ErrCh; !hasErrCode(err, public.CodeClockConflict) {
		t.Fatalf("tx2 stale append err = %v, want %s", err, public.CodeClockConflict)
	}
	if err := pool.WithinTenantRead(ctx, staleSess.TenantID, func(rCtx context.Context, r db.Reader) error {
		base, baseErr := leased.GetSessionBaseline(rCtx, r, staleSess.TenantID, staleSess.ID)
		if baseErr != nil {
			return baseErr
		}
		if !base.TurnOpen || base.CommitSeq != staleSess.CommitSeq+1 {
			t.Fatalf("after concurrent append: open=%t, seq=%d, want true, %d", base.TurnOpen, base.CommitSeq, staleSess.CommitSeq+1)
		}
		return nil
	}); err != nil {
		t.Fatalf("query session version: %v", err)
	}
}

func runConcurrentSettlePendingToolsEPQ(
	t *testing.T,
	pool *db.Pool,
	leased *store.Store,
	staleSess domain.Session,
	callC domain.PendingToolCall,
	callD domain.PendingToolCall,
) {
	t.Helper()
	ctx := t.Context()
	tx1Locked := make(chan struct{})
	releaseTx1 := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTx1) }) }
	defer release()
	tx1ErrCh := make(chan error, 1)
	tx2ResCh := make(chan store.AppendCommitGroupResult, 1)
	tx2ErrCh := make(chan error, 1)

	go func() {
		tx1ErrCh <- pool.WithinTenantTx(ctx, staleSess.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			if _, err := leased.LockTurn(txCtx, tx, store.StopTurnParams{
				TenantID: staleSess.TenantID, SessionID: staleSess.ID, Fence: staleSess.Fence(),
			}); err != nil {
				close(tx1Locked)
				return err
			}
			close(tx1Locked)
			<-releaseTx1
			_, err := leased.SettlePendingTools(txCtx, tx, store.SettlePendingToolsParams{
				TenantID:  staleSess.TenantID,
				SessionID: staleSess.ID,
				Fence:     staleSess.Fence(),
				Settlements: []store.PendingToolSettlement{{
					ExpectedCall: callC,
					Result:       domain.ToolResult{Output: jsontext.Value(`"c"`)},
				}},
			})
			return err
		})
	}()

	<-tx1Locked
	go func() {
		var res store.AppendCommitGroupResult
		err := pool.WithinTenantTx(ctx, staleSess.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			var setErr error
			res, setErr = leased.SettlePendingTools(txCtx, tx, store.SettlePendingToolsParams{
				TenantID:             staleSess.TenantID,
				SessionID:            staleSess.ID,
				Fence:                staleSess.Fence(),
				ExpectedHeadIndex:    &staleSess.HeadCommitIndex,
				ExpectedCommitSeq:    &staleSess.CommitSeq,
				ExpectedPendingCalls: []domain.PendingToolCall{callC, callD},
				Settlements: []store.PendingToolSettlement{{
					ExpectedCall: callD,
					Result:       domain.ToolResult{Output: jsontext.Value(`"d"`)},
				}},
			})
			return setErr
		})
		tx2ResCh <- res
		tx2ErrCh <- err
	}()

	waitForPGQueryRowLock(t, pool, "SettlePendingToolsFenced")
	release()

	if err := <-tx1ErrCh; err != nil {
		t.Fatalf("tx1 settle callC failed: %v", err)
	}
	res2 := <-tx2ResCh
	if err := <-tx2ErrCh; err != nil {
		t.Fatalf("tx2 fallback settle callD failed (want clean fallback, zero 23505): %v", err)
	}
	wantIndex := staleSess.HeadCommitIndex + 2
	if res2.CommitIndex != wantIndex {
		t.Fatalf("tx2 CommitIndex = %d, want %d", res2.CommitIndex, wantIndex)
	}
	if err := pool.WithinTenantRead(ctx, staleSess.TenantID, func(rCtx context.Context, r db.Reader) error {
		finalState, err := leased.GetStateAt(rCtx, r, store.GetStateAtParams{TenantID: staleSess.TenantID, SessionID: staleSess.ID})
		if err != nil {
			return err
		}
		if len(finalState.PendingCalls) != 0 {
			t.Fatalf("remaining pending calls = %+v, want 0", finalState.PendingCalls)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify final state: %v", err)
	}
}

func waitForPGQueryRowLock(t *testing.T, pool *db.Pool, queryName string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		err := pool.RawPool().QueryRow(
			t.Context(),
			`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`,
			"%-- name: "+queryName+" %",
		).Scan(&waiting)
		if err != nil {
			t.Fatalf("poll pg_stat_activity for %s: %v", queryName, err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to block on row lock", queryName)
}

func assertExplainPlanTree(t *testing.T, queryName string, planJSON []byte, wantIndex string, wantMinTargetScans, wantMinCommitScans int) {
	t.Helper()
	var docs []explainDoc
	if err := json.Unmarshal(planJSON, &docs); err != nil || len(docs) == 0 {
		t.Fatalf("invalid EXPLAIN JSON for %s: %v\n%s", queryName, err, string(planJSON))
	}
	var commitScans, targetIndexScans int
	var walk func(node explainPlanNode)
	walk = func(node explainPlanNode) {
		if node.NodeType == "Seq Scan" {
			t.Fatalf("%s unexpectedly used Seq Scan on relation %q:\n%s", queryName, node.RelationName, string(planJSON))
		}
		if node.RelationName == "agent_session_commits" {
			switch node.NodeType {
			case "ModifyTable":
			case "Index Scan", "Index Only Scan", "Bitmap Heap Scan":
				commitScans++
			default:
				t.Fatalf("%s scanned agent_session_commits with %q instead of an index scan:\n%s", queryName, node.NodeType, string(planJSON))
			}
		}
		if matchesPlanIndex(node, wantIndex) &&
			(node.NodeType == "Index Scan" || node.NodeType == "Index Only Scan" || node.NodeType == "Bitmap Index Scan") {
			targetIndexScans++
		}
		for _, child := range node.Plans {
			walk(child)
		}
	}
	walk(docs[0].Plan)
	if wantMinCommitScans == 0 && commitScans != 0 {
		t.Fatalf("%s unexpectedly scanned agent_session_commits %d times", queryName, commitScans)
	}
	if commitScans < wantMinCommitScans {
		t.Fatalf("%s observed %d agent_session_commits index scans, want >= %d:\n%s", queryName, commitScans, wantMinCommitScans, string(planJSON))
	}
	if targetIndexScans < wantMinTargetScans && wantIndex != "" {
		t.Fatalf("%s observed %d scans on %s, want >= %d:\n%s", queryName, targetIndexScans, wantIndex, wantMinTargetScans, string(planJSON))
	}
}

func matchesPlanIndex(node explainPlanNode, want string) bool {
	if want != "uq_agent_sessions_tenant_id" {
		return node.IndexName == want
	}
	return node.IndexName == want &&
		strings.Contains(node.IndexCond, "(tenant_id = ") && strings.Contains(node.IndexCond, "(id = ")
}

// Trace a single synchronous caller without counting fixture setup or assertions.
func traceSessionQueries(t *testing.T, pool *db.Pool) (*db.Pool, *explainTracer) {
	t.Helper()
	tracer := &explainTracer{calls: make(map[string]int)}
	cfg := pool.RawPool().Config()
	cfg.ConnConfig.Tracer = tracer
	rawPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	traced := db.NewPool(rawPool)
	t.Cleanup(traced.Close)
	return traced, tracer
}

func formatExplainExecArgs(t *testing.T, queryName string, args []any) []string {
	t.Helper()
	out := make([]string, len(args))
	for i, arg := range args {
		switch v := arg.(type) {
		case uuid.UUID:
			out[i] = "'" + v.String() + "'::uuid"
		case int64:
			out[i] = strconv.FormatInt(v, 10) + "::bigint"
		case int32:
			out[i] = strconv.FormatInt(int64(v), 10) + "::int"
		case int:
			out[i] = strconv.Itoa(v) + "::int"
		default:
			t.Fatalf("unsupported EXPLAIN EXECUTE arg[%d] type %T for %s", i, arg, queryName)
		}
	}
	return out
}

func assertExplainNoSort(t *testing.T, queryName string, planJSON []byte) {
	t.Helper()
	var docs []explainDoc
	if err := json.Unmarshal(planJSON, &docs); err != nil || len(docs) == 0 {
		t.Fatalf("invalid EXPLAIN JSON for %s: %v\n%s", queryName, err, string(planJSON))
	}
	var walk func(node explainPlanNode)
	walk = func(node explainPlanNode) {
		if node.NodeType == "Sort" {
			t.Fatalf("%s unexpectedly introduced a Sort node:\n%s", queryName, string(planJSON))
		}
		for _, child := range node.Plans {
			walk(child)
		}
	}
	walk(docs[0].Plan)
}

func (tr *explainTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	tr.capture(data.SQL, data.Args)
	return ctx
}

func (*explainTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The first tenant read can share a batch with transaction and scope setup.
func (*explainTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (tr *explainTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	tr.capture(data.SQL, data.Args)
}

func (*explainTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (tr *explainTracer) capture(sql string, args []any) {
	if header, ok := strings.CutPrefix(sql, "-- name: "); ok {
		name, _, _ := strings.Cut(header, " ")
		tr.calls[name]++
		tr.query = pgx.TraceQueryStartData{SQL: sql, Args: args}
	}
}

func TestAgentCoreIsolatedRiverWakeups(t *testing.T) {
	ctx := t.Context()
	testDB, pools, _ := openTestEnv(t)

	migCfg := migrateConfigFor(testDB)
	shared := app.IsolatedWorkerRiverMigrateOptions()
	if err := kerneljobs.MigrateWithConfig(ctx, migCfg, shared); err != nil {
		t.Fatalf("migrate public river failed: %v", err)
	}
	cfg := agentsession.DefaultWakeupConfig()
	cfg.WakeupWorkers = 1
	if err := kerneljobs.MigrateWithConfig(ctx, migCfg, cfg.RiverMigrateOptions(shared)); err != nil {
		t.Fatalf("migrate agentcore_jobs river failed: %v", err)
	}

	startedFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	doneFirst := make(chan struct{})
	doneSecond := make(chan struct{})
	var deliveries atomic.Int32

	enqueuerClient, err := kerneljobs.NewEnqueuer(pools.App, kerneljobs.WithSchema(cfg.WakeupRiverSchema))
	if err != nil {
		t.Fatalf("NewEnqueuer failed: %v", err)
	}
	mod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{WakeupConfig: cfg})
	registry := kerneljobs.NewRegistry()
	wakeups := agentjobs.NewWakeupEnqueuer(enqueuerClient, cfg.WakeupMaxAttempts)
	agentjobs.RegisterWakeupWorkers(registry, agentjobs.WakeupWorkerOptions{
		Workers: cfg.WakeupWorkers, Timeout: cfg.WakeupTimeout,
		Handler: func(hCtx context.Context, _ domain.WakeupRequest) error {
			n := deliveries.Add(1)
			if n == 1 {
				close(startedFirst)
				select {
				case <-releaseFirst:
				case <-hCtx.Done():
					return hCtx.Err()
				}
				close(doneFirst)
				return nil
			}
			if n == 2 {
				close(doneSecond)
			}
			return nil
		},
	})

	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	// 1. Cross-reason coalescing while Available: steer + handoff -> 1 job.
	res1, err := wakeups.Enqueue(ctx, domain.WakeupRequest{TenantID: tenantID, SessionID: sessionID, Reason: domain.WakeupReasonSteer})
	if err != nil || res1.Deduplicated {
		t.Fatalf("first enqueue = (%+v, %v), want Deduplicated=false", res1, err)
	}
	res2, err := wakeups.Enqueue(ctx, domain.WakeupRequest{TenantID: tenantID, SessionID: sessionID, Reason: domain.WakeupReasonHandoff})
	if err != nil || !res2.Deduplicated || res2.JobID != res1.JobID {
		t.Fatalf("cross-reason enqueue = (%+v, %v), want Deduplicated=true with JobID=%d", res2, err, res1.JobID)
	}

	// 2. Verify schema isolation: 1 row in agentcore_jobs.river_job and 0 rows in public.river_job.
	migConn := testDB.OpenMigrator(t)
	var publicJobs, isolatedJobs int64
	if qErr := migConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.river_job`).Scan(&publicJobs); qErr != nil {
		t.Fatalf("count public.river_job: %v", qErr)
	}
	if qErr := migConn.QueryRow(ctx, `SELECT COUNT(*) FROM agentcore_jobs.river_job`).Scan(&isolatedJobs); qErr != nil {
		t.Fatalf("count agentcore_jobs.river_job: %v", qErr)
	}
	if publicJobs != 0 || isolatedJobs != 1 {
		t.Fatalf("schema isolation broken: public=%d agentcore_jobs=%d, want 0 and 1", publicJobs, isolatedJobs)
	}

	// 3. Start isolated River worker and verify wakeup coalescing across active River states
	// (including Running, required by River UniqueOpts) and follow-up delivery after completion.
	baseCfg := kerneljobs.DefaultWorkerConfig()
	baseCfg.FetchPollInterval = 25 * time.Millisecond
	baseCfg.FetchCooldown = 5 * time.Millisecond
	baseCfg.QueueWorkers = app.StandardQueueCapacities()
	baseCfg.QueuePolling = map[string]kerneljobs.QueuePollingConfig{
		app.QueueEventRelay:    {FetchPollInterval: 50 * time.Millisecond},
		public.WakeupQueueName: {FetchPollInterval: 25 * time.Millisecond, FetchCooldown: 5 * time.Millisecond},
	}
	workerCfg := mod.WakeupWorkerConfig(baseCfg)
	workerClient, err := kerneljobs.NewWorkerClient(pools.Worker, registry, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient failed: %v", err)
	}
	if startErr := workerClient.Start(ctx); startErr != nil {
		t.Fatalf("workerClient.Start failed: %v", startErr)
	}
	t.Cleanup(func() { _ = workerClient.Stop(context.WithoutCancel(ctx)) })

	select {
	case <-startedFirst:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for wakeup #1 to enter Running state")
	}

	txWakeups := agentjobs.NewWakeupEnqueuer(enqueuerClient, public.DefaultWakeupMaxAttempts)
	var whileRunningRes kerneljobs.InsertResult
	if txErr := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var enqErr error
		whileRunningRes, enqErr = txWakeups.EnqueueTx(txCtx, tx, domain.WakeupRequest{
			TenantID: tenantID, SessionID: sessionID, Reason: domain.WakeupReasonResume,
		})
		return enqErr
	}); txErr != nil {
		t.Fatalf("WakeupEnqueuer.EnqueueTx during Running failed: %v", txErr)
	}
	// River requires JobStateRunning in UniqueOpts.ByState, so an enqueue while Running coalesces
	// onto job #1; once job #1 commits Completed, a fresh EnqueueTx creates job #2 cleanly.
	if !whileRunningRes.Deduplicated || whileRunningRes.JobID != res1.JobID {
		t.Fatalf("enqueue while Running = %+v, want Deduplicated=true with JobID=%d", whileRunningRes, res1.JobID)
	}
	close(releaseFirst)
	select {
	case <-doneFirst:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for wakeup #1 handler to return")
	}

	if waitErr := workerClient.WaitUntilIdle(ctx, 10*time.Second); waitErr != nil {
		t.Fatalf("WaitUntilIdle after wakeup #1 failed: %v", waitErr)
	}

	var postCompleteRes kerneljobs.InsertResult
	if txErr := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		var enqErr error
		postCompleteRes, enqErr = txWakeups.EnqueueTx(txCtx, tx, domain.WakeupRequest{
			TenantID: tenantID, SessionID: sessionID, Reason: domain.WakeupReasonSteer,
		})
		return enqErr
	}); txErr != nil {
		t.Fatalf("post-completion EnqueueTx failed: %v", txErr)
	}
	if postCompleteRes.Deduplicated || postCompleteRes.JobID == res1.JobID {
		t.Fatalf("post-completion wakeup = %+v, want fresh job (Deduplicated=false)", postCompleteRes)
	}
	select {
	case <-doneSecond:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for follow-up wakeup #2 to execute")
	}
	if got := deliveries.Load(); got != 2 {
		t.Fatalf("total wakeup deliveries = %d, want 2", got)
	}
}

func TestAgentCoreChatVisibleReasoningIntervalsAndPagination(t *testing.T) {
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	sessionID := public.NewSessionID()

	// Seed session:
	// 1: UserMessage ("u1")
	// 2: hidden-only interval (whitespace, encrypted, signature, redacted)
	// 3: AssistantFinal ("a1")
	// 4: pure visible reasoning ("pure")
	// 5: AssistantFinal ("a2")
	// 6: private before + visible reasoning ("mid") + private middle + tool + visible note + private after
	// 7: AssistantFinal ("a3")
	// 8: trailing 33 visible items interleaved with private-state-only rows
	// Also inject malformed raw JSON rows via SQL to verify JSON predicates in SQL.
	if err := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sessionID, TenantID: tenantID, Now: now}); err != nil {
			return err
		}
		turn, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: sessionID, Now: now})
		if err != nil {
			return err
		}
		appendGroup := func(parts ...domain.CommitPayload) error {
			inputs := make([]store.CommitInput, len(parts))
			for i, p := range parts {
				inputs[i] = store.CommitInput{Payload: p}
			}
			_, err := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenantID, SessionID: sessionID, Fence: turn.Fence(), Commits: inputs, Now: now,
			})
			return err
		}
		if err := appendGroup(domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "u1"}}}); err != nil {
			return err
		}
		if err := appendGroup(
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: " \t\n\r\u000B\u00A0\u1680\u202F\u3000", EncryptedContent: "enc-blank"},
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "\u000B", EncryptedContent: "enc-vt"},
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc"},
			domain.ReasoningPayload{Protocol: llm.ProtocolGeminiInteractions, Signature: "sig"},
			domain.ReasoningPayload{Protocol: llm.ProtocolMessages, RedactedData: "red"},
		); err != nil {
			return err
		}
		if err := appendGroup(domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "a1"}}}); err != nil {
			return err
		}
		// Legacy record carrying only visible_text (no extra fields) must remain visible with count 1.
		if err := appendGroup(domain.ReasoningPayload{VisibleText: "pure"}); err != nil {
			return err
		}
		if err := appendGroup(domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "a2"}}}); err != nil {
			return err
		}
		if err := appendGroup(
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc-before"},
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "mid"},
			domain.ReasoningPayload{Protocol: llm.ProtocolGeminiInteractions, Signature: "sig-mid"},
			domain.CompletedToolPayload{Call: domain.ToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "c1", Name: "ls"}},
			domain.ProgressNotePayload{Message: "note"},
			domain.ReasoningPayload{Protocol: llm.ProtocolMessages, RedactedData: "red-after"},
			domain.ReasoningPayload{VisibleText: "v"},
			domain.ReasoningPayload{VisibleText: " v "},
			domain.ReasoningPayload{VisibleText: "\u000B", EncryptedContent: "enc-vt"},
		); err != nil {
			return err
		}
		if err := appendGroup(domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "a3"}}}); err != nil {
			return err
		}
		var trailing []domain.CommitPayload
		for range 33 {
			trailing = append(trailing, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc"})
			trailing = append(trailing, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "t"})
		}
		if err := appendGroup(trailing...); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	// Inject raw malformed Work.Reasoning rows into commit 2 (still hidden-only) and commit 6 (middle).
	rawTx, err := pools.App.RawPool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawTx.Rollback(ctx) }()
	if _, err := rawTx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := rawTx.Exec(ctx, `INSERT INTO public.agent_session_commits
		(id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload)
		VALUES
		(uuidv7(), $1, $2, 2, 10, 'Work.Reasoning', '{"type":"Work.Reasoning","encrypted_content":"enc-raw"}'::jsonb),
		(uuidv7(), $1, $2, 2, 11, 'Work.Reasoning', E'{"type":"Work.Reasoning","visible_text":" \\t\\n\\r\\u000B\u00A0\u1680\u202F\u3000"}'::jsonb),
		(uuidv7(), $1, $2, 2, 12, 'Work.Reasoning', '{"type":"Work.Reasoning","visible_text":123}'::jsonb),
		(uuidv7(), $1, $2, 2, 13, 'Work.Reasoning', '{"type":"Work.Reasoning","visible_text":null}'::jsonb),
		(uuidv7(), $1, $2, 2, 14, 'Work.Reasoning', E'{"type":"Work.Reasoning","visible_text":"\\u000B"}'::jsonb),
		(uuidv7(), $1, $2, 6, 10, 'Work.Reasoning', '{"type":"Work.Reasoning","encrypted_content":"enc-raw"}'::jsonb),
		(uuidv7(), $1, $2, 6, 11, 'Work.Reasoning', E'{"type":"Work.Reasoning","visible_text":" \\t\\n\\r\\u000B\u00A0\u1680\u202F\u3000"}'::jsonb),
		(uuidv7(), $1, $2, 6, 12, 'Work.Reasoning', '{"type":"Work.Reasoning","visible_text":123}'::jsonb),
		(uuidv7(), $1, $2, 6, 13, 'Work.Reasoning', '{"type":"Work.Reasoning","visible_text":null}'::jsonb),
		(uuidv7(), $1, $2, 6, 14, 'Work.Reasoning', E'{"type":"Work.Reasoning","visible_text":"\\u000B"}'::jsonb)`,
		tenantID, sessionID.UUID()); err != nil {
		t.Fatalf("insert raw malformed rows: %v", err)
	}
	if err := rawTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		page1, err := st.ListTopLevelIndex(rCtx, r, store.ListTopLevelIndexParams{
			TenantID: tenantID, SessionID: sessionID, Limit: 2, ChatHistory: true,
		})
		if err != nil {
			return err
		}
		if !page1.HasMore || len(page1.Entries) != 2 {
			t.Fatalf("page1 = %+v", page1)
		}
		// Entry 0 is a2 (5,0): preceded by pure visible reasoning at (4,0).
		e0 := page1.Entries[0]
		if e0.Record.CommitIndex != 5 ||
			e0.PrecedingWork.WorkCount != 0 || e0.PrecedingWork.ProgressNoteCount != 0 || e0.PrecedingWork.ReasoningCount != 1 ||
			e0.PrecedingWork.FirstPos == nil || *e0.PrecedingWork.FirstPos != (public.CommitPos{CommitIndex: 4, PartIndex: 0}) ||
			e0.PrecedingWork.LastPos == nil || *e0.PrecedingWork.LastPos != (public.CommitPos{CommitIndex: 4, PartIndex: 0}) {
			t.Fatalf("pure reasoning group mismatch: %+v", e0.PrecedingWork)
		}
		// Entry 1 is a3 (7,0): preceded by (6,1) "mid", (6,3) tool, (6,4) note, (6,6) "v", (6,7) " v ";
		// private rows (6,0)/(6,2)/(6,5) and vertical tab (6,8)/(6,14) are excluded.
		e1 := page1.Entries[1]
		if e1.Record.CommitIndex != 7 ||
			e1.PrecedingWork.WorkCount != 1 || e1.PrecedingWork.ProgressNoteCount != 1 || e1.PrecedingWork.ReasoningCount != 3 ||
			e1.PrecedingWork.FirstPos == nil || *e1.PrecedingWork.FirstPos != (public.CommitPos{CommitIndex: 6, PartIndex: 1}) ||
			e1.PrecedingWork.LastPos == nil || *e1.PrecedingWork.LastPos != (public.CommitPos{CommitIndex: 6, PartIndex: 7}) {
			t.Fatalf("mixed group mismatch: %+v", e1.PrecedingWork)
		}
		// TrailingWork holds 33 visible reasoning items at odd parts 1..65.
		if page1.TrailingWork.WorkCount != 0 || page1.TrailingWork.ProgressNoteCount != 0 || page1.TrailingWork.ReasoningCount != 33 ||
			page1.TrailingWork.FirstPos == nil || *page1.TrailingWork.FirstPos != (public.CommitPos{CommitIndex: 8, PartIndex: 1}) ||
			page1.TrailingWork.LastPos == nil || *page1.TrailingWork.LastPos != (public.CommitPos{CommitIndex: 8, PartIndex: 65}) {
			t.Fatalf("trailing work mismatch: %+v", page1.TrailingWork)
		}

		// Before page: entries u1 (1,0) and a1 (3,0). Hidden-only group 2 must yield empty PrecedingWork!
		before := e0.Record.Pos()
		page2, err := st.ListTopLevelIndex(rCtx, r, store.ListTopLevelIndexParams{
			TenantID: tenantID, SessionID: sessionID, Before: &before, Limit: 2, ChatHistory: true,
		})
		if err != nil || page2.HasMore || len(page2.Entries) != 2 {
			t.Fatalf("page2 = %+v, err = %v", page2, err)
		}
		if page2.Entries[1].Record.CommitIndex != 3 ||
			page2.Entries[1].PrecedingWork != (store.WorkIntervalSummary{}) {
			t.Fatalf("hidden-only group was not empty: %+v", page2.Entries[1].PrecedingWork)
		}

		// Positive Before pagination assertion hitting the pure visible reasoning group preceding a2 (5,0).
		beforeMixed := e1.Record.Pos()
		pageBeforeVisible, err := st.ListTopLevelIndex(rCtx, r, store.ListTopLevelIndexParams{
			TenantID: tenantID, SessionID: sessionID, Before: &beforeMixed, Limit: 1, ChatHistory: true,
		})
		if err != nil || !pageBeforeVisible.HasMore || len(pageBeforeVisible.Entries) != 1 {
			t.Fatalf("pageBeforeVisible = %+v, err = %v", pageBeforeVisible, err)
		}
		bv := pageBeforeVisible.Entries[0]
		if bv.Record.CommitIndex != 5 || bv.PrecedingWork.ReasoningCount != 1 ||
			bv.PrecedingWork.FirstPos == nil || *bv.PrecedingWork.FirstPos != (public.CommitPos{CommitIndex: 4, PartIndex: 0}) ||
			bv.PrecedingWork.LastPos == nil || *bv.PrecedingWork.LastPos != (public.CommitPos{CommitIndex: 4, PartIndex: 0}) {
			t.Fatalf("before visible reasoning group mismatch: %+v", bv.PrecedingWork)
		}

		// Observation mode (ChatHistory=false) preserves ReasoningCount=0 and counts Work.Reasoning in WorkCount.
		obs, err := st.ListTopLevelIndex(rCtx, r, store.ListTopLevelIndexParams{
			TenantID: tenantID, SessionID: sessionID, Limit: 2, ChatHistory: false,
		})
		if err != nil {
			return err
		}
		if obs.TrailingWork.ReasoningCount != 0 || obs.TrailingWork.WorkCount != 66 {
			t.Fatalf("observation trailing work changed: %+v", obs.TrailingWork)
		}

		// 32/33 pagination across ListChatWorkInPosSpan skips hidden rows before LIMIT.
		expectedRev := int64(0)
		p1, err := st.ListChatWorkInPosSpan(rCtx, r, store.ListCommitsInPosSpanParams{
			TenantID: tenantID, SessionID: sessionID, ExpectedRevertClock: &expectedRev,
			FromPos: page1.TrailingWork.FirstPos, ToPos: page1.TrailingWork.LastPos, Limit: 33,
		})
		if err != nil || len(p1) != 33 || p1[32].PartIndex != 65 {
			t.Fatalf("first 33 page mismatch: len=%d err=%v", len(p1), err)
		}
		nextFirst := p1[32].Pos()
		p2, err := st.ListChatWorkInPosSpan(rCtx, r, store.ListCommitsInPosSpanParams{
			TenantID: tenantID, SessionID: sessionID, ExpectedRevertClock: &expectedRev,
			FromPos: &nextFirst, ToPos: page1.TrailingWork.LastPos, Limit: 33,
		})
		if err != nil || len(p2) != 1 || p2[0].Pos() != nextFirst {
			t.Fatalf("second page mismatch: %+v err=%v", p2, err)
		}

		// Verify literal "v" / " v " are returned verbatim while private, vertical tab, and malformed rows in commit 6 are omitted.
		mixed, err := st.ListChatWorkInPosSpan(rCtx, r, store.ListCommitsInPosSpanParams{
			TenantID: tenantID, SessionID: sessionID, ExpectedRevertClock: &expectedRev,
			FromPos: &public.CommitPos{CommitIndex: 6, PartIndex: 0},
			ToPos:   &public.CommitPos{CommitIndex: 6, PartIndex: 20},
			Limit:   33,
		})
		if err != nil || len(mixed) != 5 ||
			mixed[0].Pos() != (public.CommitPos{CommitIndex: 6, PartIndex: 1}) ||
			mixed[1].Pos() != (public.CommitPos{CommitIndex: 6, PartIndex: 3}) ||
			mixed[2].Pos() != (public.CommitPos{CommitIndex: 6, PartIndex: 4}) ||
			mixed[3].Pos() != (public.CommitPos{CommitIndex: 6, PartIndex: 6}) ||
			mixed[4].Pos() != (public.CommitPos{CommitIndex: 6, PartIndex: 7}) {
			t.Fatalf("mixed expansion mismatch: %+v err=%v", mixed, err)
		}
		if rV, ok := mixed[3].Payload.(domain.ReasoningPayload); !ok || rV.VisibleText != "v" {
			t.Fatalf("literal v payload mismatch: %+v", mixed[3].Payload)
		}
		if rVPadded, ok := mixed[4].Payload.(domain.ReasoningPayload); !ok || rVPadded.VisibleText != " v " {
			t.Fatalf("padded v payload mismatch: %+v", mixed[4].Payload)
		}

		// Revert clock fence rejects stale revision; bounds and limit are required.
		staleRev := int64(99)
		if _, err := st.ListChatWorkInPosSpan(rCtx, r, store.ListCommitsInPosSpanParams{
			TenantID: tenantID, SessionID: sessionID, ExpectedRevertClock: &staleRev,
			FromPos: page1.TrailingWork.FirstPos, ToPos: page1.TrailingWork.LastPos, Limit: 33,
		}); !hasErrCode(err, public.CodeClockConflict) {
			t.Fatalf("expected clock conflict, got %v", err)
		}
		for _, bad := range []store.ListCommitsInPosSpanParams{
			{TenantID: tenantID, SessionID: sessionID, ToPos: page1.TrailingWork.LastPos, Limit: 10},
			{TenantID: tenantID, SessionID: sessionID, FromPos: page1.TrailingWork.FirstPos, Limit: 10},
			{TenantID: tenantID, SessionID: sessionID, FromPos: page1.TrailingWork.FirstPos, ToPos: page1.TrailingWork.LastPos, Limit: 0},
			{TenantID: tenantID, SessionID: sessionID, FromPos: page1.TrailingWork.FirstPos, ToPos: page1.TrailingWork.LastPos, Limit: 10, CommitTypes: []domain.CommitType{domain.CommitTypeWorkCompletedTool}},
		} {
			if _, err := st.ListChatWorkInPosSpan(rCtx, r, bad); !hasErrCode(err, public.CodeInvalidInput) {
				t.Fatalf("expected invalid input for %+v, got %v", bad, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verification read failed: %v", err)
	}
}
