package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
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
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

const (
	waitIndex      = "idx_agent_session_execution_waits_lookup"
	waitWorkspace  = "wks_01j00000000000000000000001"
	waitExecution  = "exec_01j00000000000000000000001"
	otherExecution = "exec_01j00000000000000000000002"
)

func TestExecutionWaitIndexRoundTrip(t *testing.T) {
	ctx := t.Context()
	database := sharedCluster.NewEmptyDatabase(t)
	cfg, err := pgx.ParseConfig(database.Migrator)
	if err != nil {
		t.Fatal(err)
	}
	conn := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = conn.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, conn, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	// Check the initial schema before any later migration can change it.
	sources := provider.ListSources()
	i := slices.IndexFunc(sources, func(src *goose.Source) bool {
		return strings.HasSuffix(src.Path, "_agentcore_storage.sql")
	})
	if i < 0 {
		t.Fatal("initial session storage migration not found")
	}
	up := func() {
		t.Helper()
		if _, upErr := provider.UpTo(ctx, sources[i].Version); upErr != nil {
			t.Fatalf("Up: %v", upErr)
		}
		var valid bool
		checkErr := conn.QueryRowContext(ctx, `SELECT indisready AND indisvalid AND indpred IS NULL
			AND (SELECT count(*) = 3 FROM pg_catalog.pg_class
			    WHERE oid IN ('public.agent_sessions'::regclass, 'public.agent_session_commits'::regclass,
			        'public.agent_session_execution_waits'::regclass) AND relrowsecurity AND relforcerowsecurity)
			AND EXISTS (SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid = 'public.agent_sessions'::regclass
			    AND attname = 'pending_dispatch_source' AND NOT attisdropped
			    AND NOT attnotnull AND atttypid = 'text'::regtype AND attcollation = '"C"'::regcollation)
			AND pg_get_indexdef(indexrelid) LIKE '%USING btree (tenant_id, workspace_id, execution_id, agent_session_id, commit_index DESC, part_index DESC)'
			AND EXISTS (SELECT 1 FROM pg_catalog.pg_trigger t JOIN pg_catalog.pg_proc f ON f.oid = t.tgfoid
			    WHERE t.tgrelid = 'public.agent_session_commits'::regclass AND t.tgname = 'trg_agent_session_execution_waits'
			      AND f.oid = 'public.agent_session_index_execution_waits()'::regprocedure
			      AND t.tgenabled = 'O' AND t.tgqual IS NOT NULL AND NOT f.prosecdef
			      AND pg_get_triggerdef(t.oid) LIKE '% AFTER INSERT ON % FOR EACH ROW WHEN %Snapshot.PendingTools%')
			FROM pg_catalog.pg_index WHERE indexrelid = to_regclass($1)
			AND indrelid = 'public.agent_session_execution_waits'::regclass`, "public."+waitIndex).Scan(&valid)
		if checkErr != nil || !valid {
			t.Fatalf("expected forced RLS, dispatch receipt, active pending trigger and usable wait index after Up: valid=%t, err=%v", valid, checkErr)
		}
	}
	up()
	if _, err = provider.Down(ctx); err != nil {
		t.Fatalf("Down: %v", err)
	}
	var removed bool
	err = conn.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL
		AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_trigger WHERE tgname = 'trg_agent_session_execution_waits')
		AND to_regprocedure('public.agent_session_index_execution_waits()') IS NULL
		AND to_regclass('public.agent_session_execution_waits') IS NULL
		AND to_regclass('public.agent_session_commits') IS NULL
		AND to_regclass('public.agent_sessions') IS NULL`, "public."+waitIndex).Scan(&removed)
	if err != nil || !removed {
		t.Fatalf("Down must remove session storage and its wait projection: removed=%t, err=%v", removed, err)
	}
	up()
}

func TestExecutionWaitLookupUnderWorkerRLS(t *testing.T) {
	ctx := t.Context()
	database := sharedCluster.NewDatabase(t)
	worker := database.OpenRolePool(t, dbtest.RoleWorker, 2)
	tracer := &explainTracer{prefix: "-- name: FindExecutionWaits "}
	cfg := worker.RawPool().Config()
	cfg.ConnConfig.Tracer = tracer
	raw, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	traced := db.NewPool(raw)
	t.Cleanup(traced.Close)
	st := store.New()
	a, b := uuid.NewV7(), uuid.NewV7()
	cursor, live := seedExecutionWaits(t, worker, a, true)
	_, peer := seedExecutionWaits(t, worker, b, false)
	if _, err = database.OpenMigrator(t).Exec(ctx, `VACUUM ANALYZE public.agent_sessions, public.agent_session_commits, public.agent_session_execution_waits`); err != nil {
		t.Fatal(err)
	}
	var protected, hidden bool
	err = raw.QueryRow(ctx, `SELECT current_user = 'role_worker' AND count(*) = 3
		AND bool_and(relrowsecurity AND relforcerowsecurity AND row_security_active(oid)),
		NOT EXISTS (SELECT 1 FROM public.agent_sessions) AND NOT EXISTS (SELECT 1 FROM public.agent_session_commits)
		AND NOT EXISTS (SELECT 1 FROM public.agent_session_execution_waits)
		FROM pg_catalog.pg_class WHERE oid IN ('public.agent_sessions'::regclass, 'public.agent_session_commits'::regclass,
		    'public.agent_session_execution_waits'::regclass)`).Scan(&protected, &hidden)
	if err != nil || !protected || !hidden {
		t.Fatalf("unscoped worker: forced RLS=%t, all rows hidden=%t, err=%v", protected, hidden, err)
	}
	for _, tc := range []struct {
		name            string
		scope, tenant   uuid.UUID
		workspace, exec string
		after, next     uuid.UUID
		want            []store.ExecutionWait
		explain         bool
	}{
		{"historical page", a, a, waitWorkspace, waitExecution, uuid.Nil(), cursor, nil, true},
		{"latest instances", a, a, waitWorkspace, waitExecution, cursor, uuid.Nil(), live, true},
		{"other tenant", b, b, waitWorkspace, waitExecution, uuid.Nil(), uuid.Nil(), peer, false},
		{"wrong tenant scope", a, b, waitWorkspace, waitExecution, uuid.Nil(), uuid.Nil(), nil, false},
		{"wrong workspace first page", a, a, "wks_01j00000000000000000000002", waitExecution, uuid.Nil(), uuid.Nil(), nil, true},
		{"wrong workspace", a, a, "wks_01j00000000000000000000002", waitExecution, cursor, uuid.Nil(), nil, false},
		{"absent execution", a, a, waitWorkspace, "exec_01j00000000000000000000003", uuid.Nil(), uuid.Nil(), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer.query = pgx.TraceQueryStartData{}
			var got []store.ExecutionWait
			var next uuid.UUID
			err := traced.WithinTenantTx(t.Context(), tc.scope, nil, func(ctx context.Context, tx db.Tx) error {
				var findErr error
				got, next, findErr = st.FindExecutionWaits(ctx, tx, tc.tenant, tc.workspace, tc.exec, tc.after)
				return findErr
			})
			if err != nil || next != tc.next || !slices.Equal(got, tc.want) {
				t.Fatalf("waits=%v next=%v err=%v, want %v next=%v", got, next, err, tc.want, tc.next)
			}
			if tc.explain {
				explainExecutionWaits(t, worker, tc.scope, tracer.query)
			}
		})
	}
}

func TestExecutionWaitKeysFollowCommitDeletion(t *testing.T) {
	ctx := t.Context()
	database := sharedCluster.NewDatabase(t)
	app := database.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	worker := database.OpenRolePool(t, dbtest.RoleWorker, 2)
	tenant := uuid.NewV7()
	_, live := seedExecutionWaits(t, app, tenant, false)
	session := live[0].SessionID
	var previous string
	tx := executionWaitTx(t, worker, tenant)
	err := tx.QueryRow(ctx, `SELECT payload #>> '{calls,0,instance_id}' FROM public.agent_session_commits
		WHERE tenant_id = $1 AND agent_session_id = $2 AND commit_index = 1 AND part_index = 0`, tenant, session.UUID()).Scan(&previous)
	if err != nil || previous == "" {
		t.Fatalf("original instance: %q, err=%v", previous, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// Each snapshot contributes one key per distinct binding, not per instance.
	// Truncate the tail as a tenant writer; it cannot directly delete keys.
	for _, step := range []struct {
		keep, keys int
		want       []store.ExecutionWait
	}{
		{3, 4, live},
		{1, 1, []store.ExecutionWait{{SessionID: session, InstanceID: previous}}},
		{0, 0, nil},
	} {
		write := executionWaitTx(t, app, tenant)
		if _, err := write.Exec(ctx, `DELETE FROM public.agent_session_commits
			WHERE tenant_id = $1 AND agent_session_id = $2 AND commit_index > $3`, tenant, session.UUID(), step.keep); err != nil {
			t.Fatal(err)
		}
		if err := write.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		read := executionWaitTx(t, worker, tenant)
		var keys int
		err := read.QueryRow(ctx, `SELECT count(*) FROM public.agent_session_execution_waits WHERE agent_session_id = $1`, session.UUID()).Scan(&keys)
		if err != nil || keys != step.keys {
			t.Fatalf("keep %d: keys=%d, want %d, err=%v", step.keep, keys, step.keys, err)
		}
		if err = read.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var got []store.ExecutionWait
		var next uuid.UUID
		err = worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
			var findErr error
			got, next, findErr = store.New().FindExecutionWaits(ctx, tx, tenant, waitWorkspace, waitExecution, uuid.Nil())
			return findErr
		})
		if err != nil || next != uuid.Nil() || !slices.Equal(got, step.want) {
			t.Fatalf("keep %d: waits=%v next=%v err=%v, want %v", step.keep, got, next, err, step.want)
		}
	}
}

func TestExecutionWaitKeyGuards(t *testing.T) {
	ctx := t.Context()
	database := sharedCluster.NewDatabase(t)
	app := database.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	worker := database.OpenRolePool(t, dbtest.RoleWorker, 2)
	tenant := uuid.NewV7()
	_, live := seedExecutionWaits(t, worker, tenant, false)
	session := live[0].SessionID.UUID()
	for _, pool := range []*db.Pool{app, worker} {
		tx := executionWaitTx(t, pool, tenant)
		_, err := tx.Exec(ctx, `INSERT INTO public.agent_session_execution_waits
			(tenant_id, agent_session_id, commit_index, part_index, workspace_id, execution_id)
			VALUES ($1, $2, 1, 0, $3, $4)`, tenant, session, waitWorkspace, otherExecution)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
			t.Fatalf("expected direct wait insertion to be denied, got %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tx := executionWaitTx(t, worker, tenant)
	var restricted bool
	err := tx.QueryRow(ctx, `SELECT NOT has_table_privilege('role_app_tenant', oid, 'SELECT, UPDATE, DELETE, TRUNCATE')
		AND NOT has_table_privilege('role_worker', oid, 'UPDATE, DELETE, TRUNCATE')
		AND NOT has_table_privilege('role_admin_ro', oid, 'SELECT')
		AND NOT has_table_privilege('role_admin_rw', oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE')
		AND NOT has_table_privilege('role_system_ro', oid, 'SELECT')
		FROM pg_catalog.pg_class WHERE oid = 'public.agent_session_execution_waits'::regclass`).Scan(&restricted)
	if err != nil || !restricted {
		t.Fatalf("unexpected wait key grants: restricted=%t, err=%v", restricted, err)
	}
	const appendWaits = `INSERT INTO public.agent_session_commits
		(id, tenant_id, agent_session_id, commit_index, commit_type, payload)
		SELECT uuidv7(), $1, $2, $3, 'Snapshot.PendingTools', jsonb_build_object('type', 'Snapshot.PendingTools',
		    'calls', jsonb_agg(jsonb_build_object('kind', 'await_event', 'workspace_id', $4::text,
		    'execution_id', 'exec_' || lpad(n::text, 26, '0'), 'dispatch_id', uuidv7(), 'instance_id', uuidv7())))
		FROM generate_series(1, $5::int) AS n`
	if _, err = tx.Exec(ctx, appendWaits, tenant, session, 4, waitWorkspace, 32); err != nil {
		t.Fatal(err)
	}
	child, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = child.Exec(ctx, appendWaits, tenant, session, 5, waitWorkspace, 33)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != pgerrcode.CheckViolation {
		t.Fatalf("expected overflow to reject the entire snapshot, got %v", err)
	}
	if err = child.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var keys, commits int
	err = tx.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM public.agent_session_commits WHERE commit_index >= 4)
		FROM public.agent_session_execution_waits WHERE commit_index >= 4`).Scan(&keys, &commits)
	if err != nil || keys != 32 || commits != 1 {
		t.Fatalf("keys=%d commits=%d err=%v, want 32 keys and one snapshot", keys, commits, err)
	}
}

func executionWaitTx(t *testing.T, pool *db.Pool, tenant uuid.UUID) pgx.Tx {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.RawPool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
		t.Fatal(err)
	}
	return tx
}

func seedExecutionWaits(t *testing.T, pool *db.Pool, tenant uuid.UUID, withHistory bool) (uuid.UUID, []store.ExecutionWait) {
	t.Helper()
	ctx := t.Context()
	tx := executionWaitTx(t, pool, tenant)
	deadline := time.Now().UTC().Add(time.Hour)
	call := func(kind domain.PendingCallKind, id, execution string) domain.PendingToolCall {
		name := string(kind)
		if kind == domain.PendingCallKindAwaitExecution {
			name = "start_execution"
		}
		return domain.PendingToolCall{
			Kind: kind, Name: name, CallID: id, InstanceID: domain.NewToolInstanceID(), TimeoutAt: &deadline,
			WorkspaceID: waitWorkspace, ExecutionID: execution, DispatchID: uuid.NewV7().String(),
		}
	}
	add := func(session uuid.UUID, index, part int, payload domain.CommitPayload) {
		t.Helper()
		kind, body, err := domain.MarshalCommitPayload(payload)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `INSERT INTO public.agent_session_commits
			(id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload)
			VALUES (uuidv7(), $1, $2, $3, $4, $5, $6)`, tenant, session, index, part, string(kind), body)
		if err != nil {
			t.Fatal(err)
		}
	}
	// One full page of historical matches must advance even without a live wait.
	const pageSize = 32
	count := 1
	if withHistory {
		count += pageSize
	}
	ids := make([]uuid.UUID, count)
	for i := range ids {
		ids[i] = uuid.NewV7()
	}
	slices.SortFunc(ids, uuid.UUID.Compare)
	live := ids[len(ids)-1]
	var cursor uuid.UUID
	for i, id := range ids {
		open := i != pageSize-1
		if _, err := tx.Exec(ctx, `INSERT INTO public.agent_sessions (tenant_id, id, turn_clock, turn_open)
			VALUES ($1, $2, 1, $3)`, tenant, id, open); err != nil {
			t.Fatal(err)
		}
		old := call(domain.PendingCallKindAwaitEvent, "reused", waitExecution)
		snapshot := domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{old}}
		add(id, 1, 0, snapshot)
		add(id, 2, 0, snapshot)
		if id != live {
			cursor = id
			if open {
				add(id, 3, 0, domain.PendingToolsSnapshotPayload{})
			}
		}
	}
	// A later part supersedes the earlier wait, not the provider's reused call ID.
	start := call(domain.PendingCallKindAwaitExecution, "reused", waitExecution)
	event := call(domain.PendingCallKindAwaitEvent, "event", waitExecution)
	add(live, 2, 1, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{
		start, call(domain.PendingCallKindStartExecution, "not-waiting", waitExecution),
		call(domain.PendingCallKindAwaitEvent, "other", otherExecution), event,
	}})
	add(live, 3, 0, domain.ProgressNotePayload{Message: "still waiting"})
	if withHistory {
		seedWaitPlanCardinality(t, tx, tenant)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return cursor, []store.ExecutionWait{
		{SessionID: public.SessionIDFromUUID(live), InstanceID: start.InstanceID},
		{SessionID: public.SessionIDFromUUID(live), InstanceID: event.InstanceID},
	}
}

func seedWaitPlanCardinality(t *testing.T, tx pgx.Tx, tenant uuid.UUID) {
	t.Helper()
	// Keep each trigger-heavy insert within the worker statement timeout.
	// The offset preserves distinct execution IDs across all batches.
	const (
		total               = 100_000
		snapshotsPerSession = 10
		sessionsPerBatch    = 1_000
		batchSize           = snapshotsPerSession * sessionsPerBatch
	)
	const insert = `WITH sessions AS (
		INSERT INTO public.agent_sessions (id, tenant_id, turn_clock, turn_open)
		SELECT uuidv7(), $1, 1, true FROM generate_series(1, $3::int)
		RETURNING id, tenant_id
	)
	INSERT INTO public.agent_session_commits (id, tenant_id, agent_session_id, commit_index, commit_type, payload)
	SELECT uuidv7(), tenant_id, id, n, 'Snapshot.PendingTools',
		jsonb_build_object('type', 'Snapshot.PendingTools', 'calls', jsonb_build_array(jsonb_build_object(
			'kind', 'await_event', 'name', 'await_event', 'instance_id', uuidv7(), 'call_id', n::text,
			'workspace_id', $2::text, 'execution_id', 'exec_' || lpad(($5::bigint + row_number() OVER ())::text, 26, '0'),
			'dispatch_id', uuidv7(), 'timeout_at', now() + interval '1 hour')))
	FROM sessions CROSS JOIN generate_series(1, $4::int) AS n`
	for offset := 0; offset < total; offset += batchSize {
		tag, err := tx.Exec(t.Context(), insert, tenant, waitWorkspace, sessionsPerBatch, snapshotsPerSession, offset)
		if err != nil || tag.RowsAffected() != batchSize {
			t.Fatalf("seeded %d unrelated wait snapshots at offset %d, want %d: %v", tag.RowsAffected(), offset, batchSize, err)
		}
	}
	var keys int
	err := tx.QueryRow(t.Context(), `SELECT count(*) FROM public.agent_session_execution_waits
		WHERE tenant_id = $1 AND execution_id NOT IN ($2, $3)`, tenant, waitExecution, otherExecution).Scan(&keys)
	if err != nil || keys != total {
		t.Fatalf("indexed %d unrelated waits, want 100000: %v", keys, err)
	}
}

func explainExecutionWaits(t *testing.T, worker *db.Pool, tenant uuid.UUID, query pgx.TraceQueryStartData) {
	t.Helper()
	if !strings.HasPrefix(query.SQL, "-- name: FindExecutionWaits ") {
		t.Fatal("did not capture the production wait lookup")
	}
	tx := executionWaitTx(t, worker, tenant)
	var plan []byte
	if err := tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON)\n"+query.SQL, query.Args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	assertExplainPlanTree(t, "FindExecutionWaits", plan, waitIndex, 1, 2)
	// An index scan on the tenant prefix alone still grows with unrelated history.
	type node struct {
		Index string `json:"Index Name"`
		Cond  string `json:"Index Cond"`
		Plans []node `json:"Plans"`
	}
	var docs []struct{ Plan node }
	if err := json.Unmarshal(plan, &docs); err != nil || len(docs) != 1 {
		t.Fatalf("invalid wait lookup plan: %v\n%s", err, plan)
	}
	queue := []node{docs[0].Plan}
	for len(queue) > 0 {
		n := queue[0]
		queue = append(queue[1:], n.Plans...)
		if n.Index != waitIndex {
			continue
		}
		for _, key := range []string{"tenant_id", "workspace_id", "execution_id", "agent_session_id"} {
			if !strings.Contains(n.Cond, key) {
				t.Fatalf("wait index did not seek on %s: %s", key, n.Cond)
			}
		}
	}
}
