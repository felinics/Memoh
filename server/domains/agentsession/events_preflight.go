package agentsession

import (
	"context"
	"errors"
	"fmt"

	"github.com/felinics/memoh/v2/server/db/agentevents"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	primaryAgentSessionsRelation = "public.agent_sessions"
	primaryIntentsRelation       = "public.agent_session_completion_intents"
	agentEventsTableRelation     = "public.pending_events"
	agentEventsWorkerRole        = "role_worker"
	agentEventsAppTenantRole     = "role_app_tenant"
	agentEventsSystemReadRole    = "role_system_ro"
	sqlPrivilegeSelect           = "SELECT"

	// The system reader may inspect listeners only while the validated
	// metadata constraint depends on the expected validator.
	preflightSystemReadContractSQL = `
SELECT EXISTS (
    SELECT 1
    FROM pg_catalog.pg_constraint AS c
    JOIN pg_catalog.pg_depend AS d
      ON d.classid = 'pg_catalog.pg_constraint'::regclass AND d.objid = c.oid
    WHERE c.conrelid = 'public.pending_events'::regclass
      AND c.conname = 'chk_pending_events_listeners'
      AND c.contype = 'c' AND c.convalidated AND c.conenforced
      AND d.refclassid = 'pg_catalog.pg_proc'::regclass
      AND d.refobjid = pg_catalog.to_regprocedure(
          'public.pending_events_valid_listeners(jsonb,timestamptz,bigint,jsonb)')
) AND NOT EXISTS (
    SELECT tenant_id, event_id, occurred_at, deadline, completion_seq, listeners, created_at
    FROM public.pending_events WHERE false
)`

	preflightTenantLeastPrivilegeSQL = `
SELECT
    session_user::text,
    current_user::text,
    EXISTS (
        SELECT 1
        FROM pg_catalog.pg_roles
        WHERE rolname IN (session_user, current_user)
          AND (rolsuper OR rolbypassrls OR rolcreatedb OR rolcreaterole)
    ),
    EXISTS (
        SELECT 1
        FROM pg_catalog.pg_class AS c
        JOIN pg_catalog.pg_roles AS r ON r.oid = c.relowner
        WHERE c.oid = pg_catalog.to_regclass($1)
          AND (
              r.rolname IN (session_user, current_user)
              OR pg_catalog.pg_has_role(current_user, r.oid, 'MEMBER')
              OR pg_catalog.pg_has_role(session_user, r.oid, 'MEMBER')
          )
    ),
    pg_catalog.has_schema_privilege(current_user, 'public', 'CREATE')
        OR pg_catalog.has_schema_privilege(session_user, 'public', 'CREATE'),
    pg_catalog.has_table_privilege(current_user, $1, 'TRUNCATE')
        OR pg_catalog.has_table_privilege(current_user, $1, 'REFERENCES')
        OR pg_catalog.has_table_privilege(current_user, $1, 'TRIGGER')
        OR pg_catalog.has_table_privilege(current_user, $1, 'MAINTAIN')
        OR pg_catalog.has_table_privilege(session_user, $1, 'TRUNCATE')
        OR pg_catalog.has_table_privilege(session_user, $1, 'REFERENCES')
        OR pg_catalog.has_table_privilege(session_user, $1, 'TRIGGER')
        OR pg_catalog.has_table_privilege(session_user, $1, 'MAINTAIN'),
    pg_catalog.has_table_privilege(current_user, $1, 'SELECT WITH GRANT OPTION')
        OR pg_catalog.has_table_privilege(current_user, $1, 'INSERT WITH GRANT OPTION')
        OR pg_catalog.has_table_privilege(current_user, $1, 'UPDATE WITH GRANT OPTION')
        OR pg_catalog.has_table_privilege(current_user, $1, 'DELETE WITH GRANT OPTION')
        OR pg_catalog.has_table_privilege(session_user, $1, 'SELECT WITH GRANT OPTION')
        OR pg_catalog.has_table_privilege(session_user, $1, 'INSERT WITH GRANT OPTION')
        OR pg_catalog.has_table_privilege(session_user, $1, 'UPDATE WITH GRANT OPTION')
        OR pg_catalog.has_table_privilege(session_user, $1, 'DELETE WITH GRANT OPTION'),
    EXISTS (
        SELECT 1
        FROM pg_catalog.pg_roles AS r
        WHERE r.rolname = ANY($2::name[])
          AND (
              pg_catalog.pg_has_role(current_user, r.oid, 'MEMBER')
              OR pg_catalog.pg_has_role(current_user, r.oid, 'USAGE')
              OR pg_catalog.pg_has_role(current_user, r.oid, 'SET')
              OR pg_catalog.pg_has_role(session_user, r.oid, 'MEMBER')
              OR pg_catalog.pg_has_role(session_user, r.oid, 'USAGE')
              OR pg_catalog.pg_has_role(session_user, r.oid, 'SET')
          )
    )`
)

var agentEventsRuntimeTablePrivileges = []string{sqlPrivilegeSelect, "INSERT", "UPDATE", "DELETE"}

// PreflightAgentEventsMigrationTarget verifies BEFORE executing any DDL that the dedicated
// event migration target points to a distinct PostgreSQL database from primaryMig (either on
// a separate cluster or as a distinct non-empty database on the same PostgreSQL instance) and
// does not contain primary OLTP table public.agent_sessions.
func PreflightAgentEventsMigrationTarget(ctx context.Context, primaryMig, eventsMig db.MigrateConfig) error {
	if err := db.VerifyDistinctMigrateTargets(ctx, primaryMig, eventsMig, primaryAgentSessionsRelation); err != nil {
		return fmt.Errorf("agentsession: agent events migration preflight failed: %w", err)
	}
	return nil
}

// PreflightAllInOneAgentEventsMigrationTarget verifies BEFORE executing any DDL in all-in-one
// deployments that:
//  1. eventsMig targets a distinct PostgreSQL database from primaryMig and lacks public.agent_sessions.
//  2. eventsMig and eventsRuntime target the exact same physical PostgreSQL cluster and current_database()
//     (never relying on database name string comparison alone).
func PreflightAllInOneAgentEventsMigrationTarget(
	ctx context.Context,
	primaryMig, eventsMig db.MigrateConfig,
	eventsRuntime db.PoolConfig,
) error {
	if err := PreflightAgentEventsMigrationTarget(ctx, primaryMig, eventsMig); err != nil {
		return err
	}
	if err := db.VerifySameMigrateAndRuntimeTarget(ctx, eventsMig, eventsRuntime); err != nil {
		return fmt.Errorf("agentsession: agent events migrator and runtime target mismatch: %w", err)
	}
	return nil
}

// RunAgentEventMigrations applies the isolated Goose SQL migration stream for the dedicated
// AgentSession events PostgreSQL 18 database and grants least-privilege read access on
// public.goose_db_version (id, version_id, is_applied) to role_worker so standalone workers
// can verify the full required migration set at startup without migrator credentials.
func RunAgentEventMigrations(ctx context.Context, eventsMig db.MigrateConfig) error {
	hasPrimary, err := db.HasRelationMigrate(ctx, eventsMig, primaryAgentSessionsRelation)
	if err != nil {
		return fmt.Errorf("migrate agent events sql: preflight schema probe: %w", err)
	}
	if hasPrimary {
		return fmt.Errorf(
			"migrate agent events sql: target database contains primary table %s; verify agent_events_migrator.dsn points to the dedicated events database",
			primaryAgentSessionsRelation,
		)
	}
	if err := db.MigrateUp(ctx, eventsMig, agentevents.FS); err != nil {
		return fmt.Errorf("migrate agent events sql: %w", err)
	}
	if err := db.GrantGooseVersionReadOnly(ctx, eventsMig, agentEventsWorkerRole); err != nil {
		return fmt.Errorf("migrate agent events sql: grant worker goose history read: %w", err)
	}
	if err := db.GrantGooseVersionReadOnly(ctx, eventsMig, agentEventsAppTenantRole); err != nil {
		return fmt.Errorf("migrate agent events sql: grant app tenant goose history read: %w", err)
	}
	// Re-apply idempotent tenant DML grants so legacy 3-role event databases that
	// provision role_app_tenant after the grant migration was already recorded
	// recover cleanly upon re-running migrate-agent-events.
	if err := db.GrantTablePrivilegesIfRoleExists(ctx, eventsMig, agentEventsTableRelation, agentEventsAppTenantRole, agentEventsRuntimeTablePrivileges); err != nil {
		return fmt.Errorf("migrate agent events sql: grant app tenant pending_events DML: %w", err)
	}
	return nil
}

// PreflightDB verifies isolation, schema, runtime privileges, and watermarks without writes.
func (m AgentEventsMaintenance) PreflightDB(ctx context.Context) error {
	return m.preflightDB(ctx)
}

// PreflightTenantDB verifies dedicated event-store isolation, migrations, FORCE RLS,
// and strict tenant-only role least privilege for split RoleBusinessAPI and
// RoleClientConnector hosts. It fails closed if the pool points to the primary
// database, runs with SUPERUSER/BYPASSRLS, or holds any role_system_ro grant
// (such as role_worker).
func (m AgentEventsMaintenance) PreflightTenantDB(ctx context.Context) error {
	if m.primary == nil || m.events == nil {
		return errors.New("agentsession: primary and agent events pools are both required for tenant preflight")
	}
	if err := db.VerifyDistinctClusters(ctx, m.primary, m.events); err != nil {
		return fmt.Errorf("agentsession: agent events cluster isolation preflight failed: %w", err)
	}
	if err := verifyAgentEventsRelationIsolation(ctx, m.primary, m.events); err != nil {
		return err
	}
	if err := m.events.VerifyNoSystemReadRole(ctx); err != nil {
		return fmt.Errorf("agentsession: agent_events.db tenant role least-privilege preflight failed: %w", err)
	}
	if err := verifyAgentEventsTenantLeastPrivilege(ctx, m.events); err != nil {
		return fmt.Errorf("agentsession: agent_events.db tenant role capability ceiling preflight failed: %w", err)
	}
	return verifyAgentEventsMigrationsAndSchema(ctx, m.events)
}

// verifyAgentEventsTenantLeastPrivilege enforces an upper bound on the tenant
// event pool role: it must not own public.pending_events (rejects role_migrator),
// must not hold CREATE on schema public or TRUNCATE/REFERENCES/TRIGGER on
// public.pending_events, and must not inherit or switch into privileged roles.
func verifyAgentEventsTenantLeastPrivilege(ctx context.Context, eventsPool *db.Pool) error {
	var (
		sessionUser       string
		currentUser       string
		hasRoleAttrs      bool
		isTableOwner      bool
		canCreateSchema   bool
		hasExcessTable    bool
		hasGrantOption    bool
		hasPrivilegedRole bool
	)
	forbiddenRoles := []string{"role_migrator", "role_worker", "role_admin_ro", "role_admin_rw"}
	if err := eventsPool.RawPool().QueryRow(ctx, preflightTenantLeastPrivilegeSQL, agentEventsTableRelation, forbiddenRoles).Scan(
		&sessionUser, &currentUser, &hasRoleAttrs, &isTableOwner, &canCreateSchema, &hasExcessTable, &hasGrantOption, &hasPrivilegedRole,
	); err != nil {
		return fmt.Errorf("probe tenant role capability ceiling: %w", err)
	}
	switch {
	case sessionUser != agentEventsAppTenantRole:
		return fmt.Errorf("tenant runtime session_user must be %q, got %q", agentEventsAppTenantRole, sessionUser)
	case currentUser != agentEventsAppTenantRole:
		return fmt.Errorf("tenant runtime current_user must be %q, got %q", agentEventsAppTenantRole, currentUser)
	case hasRoleAttrs:
		return errors.New("tenant runtime role must have NOSUPERUSER, NOBYPASSRLS, NOCREATEDB, and NOCREATEROLE")
	case isTableOwner:
		return errors.New("tenant runtime role must not own public.pending_events (refusing migrator/owner credentials)")
	case canCreateSchema:
		return errors.New("tenant runtime role must not hold CREATE privilege on schema public")
	case hasExcessTable:
		return errors.New("tenant runtime role must not hold TRUNCATE, REFERENCES, TRIGGER, or MAINTAIN privileges on public.pending_events")
	case hasGrantOption:
		return errors.New("tenant runtime role must not hold WITH GRANT OPTION on public.pending_events")
	case hasPrivilegedRole:
		return errors.New("tenant runtime role must not hold migrator, worker, or admin role membership")
	default:
		return nil
	}
}

// PreflightDisabled performs a fail-closed primary-DB check before starting an
// agent worker with agent_events.enabled=false. It refuses startup if any active dynamic
// await_event wait (parked or open-turn) or unacknowledged completion relay intent remains,
// or if the check cannot execute reliably.
func (m AgentEventsMaintenance) PreflightDisabled(ctx context.Context) error {
	if err := m.VerifySafeToDisable(ctx); err != nil {
		return fmt.Errorf("agentsession: agent_events disable preflight failed: %w", err)
	}
	return nil
}

func (m AgentEventsMaintenance) preflightDB(ctx context.Context) error {
	if err := verifyAgentEventsStores(ctx, m.primary, m.events); err != nil {
		return err
	}
	if err := m.VerifyWatermarks(ctx); err != nil {
		return fmt.Errorf("agentsession: agent_events completion watermark preflight failed: %w", err)
	}
	return nil
}

func verifyAgentEventsStores(ctx context.Context, primaryPool, eventsPool *db.Pool) error {
	if primaryPool == nil || eventsPool == nil {
		return errors.New("agentsession: primary and agent events pools are both required for preflight")
	}
	if err := db.VerifyDistinctDatabases(ctx, primaryPool, eventsPool); err != nil {
		return fmt.Errorf("agentsession: agent events database isolation preflight failed: %w", err)
	}

	if err := verifyAgentEventsRelationIsolation(ctx, primaryPool, eventsPool); err != nil {
		return err
	}
	if err := eventsPool.VerifySystemReadRole(ctx, agentEventsTableRelation); err != nil {
		return fmt.Errorf("agentsession: agent_events.db role_system_ro scan contract failed: %w", err)
	}
	if err := verifyAgentEventsMigrationsAndSchema(ctx, eventsPool); err != nil {
		return err
	}
	return verifyAgentEventsSystemReadContract(ctx, eventsPool)
}

func verifyAgentEventsRelationIsolation(ctx context.Context, primaryPool, eventsPool *db.Pool) error {
	for _, primaryRel := range []string{primaryAgentSessionsRelation, primaryIntentsRelation} {
		eventsHasPrimaryRel, eErr := eventsPool.HasRelation(ctx, primaryRel)
		if eErr != nil {
			return fmt.Errorf("agentsession: probe agent events database schema for %s: %w", primaryRel, eErr)
		}
		if eventsHasPrimaryRel {
			return fmt.Errorf("agentsession: agent_events.db contains primary table %s; verify it points to the dedicated events database", primaryRel)
		}
		primaryHasRel, pErr := primaryPool.HasRelation(ctx, primaryRel)
		if pErr != nil {
			return fmt.Errorf("agentsession: probe primary database schema for %s: %w", primaryRel, pErr)
		}
		if !primaryHasRel {
			return fmt.Errorf("agentsession: primary database is missing required table %s; apply primary migrations before starting", primaryRel)
		}
	}

	rel := agentEventsTableRelation
	primaryHasEventRel, pErr := primaryPool.HasRelation(ctx, rel)
	if pErr != nil {
		return fmt.Errorf("agentsession: probe primary database schema for %s: %w", rel, pErr)
	}
	if primaryHasEventRel {
		return fmt.Errorf("agentsession: primary database contains isolated event table %s; keep event migrations on the dedicated events database", rel)
	}
	eventsHasRel, eErr := eventsPool.HasRelation(ctx, rel)
	if eErr != nil {
		return fmt.Errorf("agentsession: probe agent events database schema for %s: %w", rel, eErr)
	}
	if !eventsHasRel {
		return fmt.Errorf("agentsession: agent_events.db is missing required table %s; run migrate-agent-events before starting", rel)
	}
	return nil
}

func verifyAgentEventsMigrationsAndSchema(ctx context.Context, eventsPool *db.Pool) error {
	requiredVersions, err := db.RequiredMigrationVersions(agentevents.FS)
	if err != nil {
		return fmt.Errorf("agentsession: resolve required agent events migrations: %w", err)
	}
	if err := eventsPool.VerifyMigrationsApplied(ctx, requiredVersions); err != nil {
		return fmt.Errorf("agentsession: agent_events.db migrations are incomplete; run migrate-agent-events before starting: %w", err)
	}

	if err := eventsPool.VerifyTablePrivilegesAndForceRLS(ctx, agentEventsTableRelation, agentEventsRuntimeTablePrivileges); err != nil {
		return fmt.Errorf("agentsession: agent_events.db table privilege/RLS preflight failed: %w", err)
	}
	for _, col := range []string{"created_at", "updated_at"} {
		if err := eventsPool.VerifyColumnPrivilege(ctx, "", agentEventsTableRelation, col, sqlPrivilegeSelect, true); err != nil {
			return fmt.Errorf("agentsession: agent_events.db worker timestamp columns: %w", err)
		}
	}
	return nil
}

func verifyAgentEventsSystemReadContract(ctx context.Context, eventsPool *db.Pool) error {
	for _, col := range []string{"payload", "frozen_payloads", "completion_source_id"} {
		if err := eventsPool.VerifyColumnPrivilege(ctx, agentEventsSystemReadRole, agentEventsTableRelation, col, sqlPrivilegeSelect, false); err != nil {
			return fmt.Errorf("agentsession: agent_events.db role_system_ro column isolation check failed: %w", err)
		}
	}
	if err := eventsPool.VerifySystemReadContract(ctx, preflightSystemReadContractSQL); err != nil {
		return fmt.Errorf("agentsession: agent_events.db role_system_ro scan contract failed; check scheduling columns and chk_pending_events_listeners: %w", err)
	}
	return nil
}
