package db

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	inspectBaseClusterIdentitySQL = `
SELECT
    pg_catalog.current_database(),
    COALESCE(pg_catalog.inet_server_addr()::text, ''),
    COALESCE(pg_catalog.inet_server_port(), 0),
    pg_catalog.pg_postmaster_start_time(),
    pg_catalog.pg_conf_load_time(),
    pg_catalog.version()`
	inspectSystemIdentifierSQL = `SELECT system_identifier::text FROM pg_catalog.pg_control_system()`
	checkRelationExistsSQL     = `SELECT pg_catalog.to_regclass($1) IS NOT NULL`
	checkCurrentUserSQL        = `SELECT current_user`
	checkSystemReadPolicySQL   = `
SELECT coalesce(
    bool_or(cmd = 'SELECT' AND roles = ARRAY[current_user] AND qual = 'true')
    AND bool_and(permissive = 'PERMISSIVE'), false)
FROM pg_catalog.pg_policies
WHERE schemaname = $1 AND tablename = $2 AND cmd IN ('SELECT', 'ALL')
  AND EXISTS (
      SELECT 1 FROM unnest(roles) AS r
      WHERE r = 'public'::name OR pg_catalog.pg_has_role(current_user, r, 'USAGE')
  )`
	systemReadRoleName        = "role_system_ro"
	gooseVersionTableRelation = "public.goose_db_version"
)

type preflightQueryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ClusterIdentity captures non-privileged PostgreSQL cluster and database identifiers
// used to detect accidental misconfiguration pointing two data planes at the same cluster
// or pointing runtime and migrator DSNs at different instances.
type ClusterIdentity struct {
	// SystemIdentifier is the cluster-wide PostgreSQL system identifier when pg_control_system() is readable, or empty if revoked.
	SystemIdentifier string
	// DatabaseName is the connected database reported by current_database().
	DatabaseName string
	// ServerAddr is the server IP reported by inet_server_addr(), or empty on Unix domain sockets.
	ServerAddr string
	// ServerPort is the server TCP port reported by inet_server_port(), or 0 on Unix domain sockets.
	ServerPort int
	// PostmasterStartTime is the PostgreSQL postmaster start timestamp reported by pg_postmaster_start_time().
	PostmasterStartTime time.Time
	// ConfLoadTime is the configuration load timestamp reported by pg_conf_load_time().
	ConfLoadTime time.Time
	// ServerVersion is the PostgreSQL server version string reported by version().
	ServerVersion string
}

// InspectClusterIdentity reads non-privileged PostgreSQL cluster and database metadata from p.
// It uses pg_control_system() when permitted by the server and degrades gracefully to endpoint and
// postmaster metadata if a managed PostgreSQL provider revokes EXECUTE on pg_control_system().
func (p *Pool) InspectClusterIdentity(ctx context.Context) (ClusterIdentity, error) {
	if p == nil || p.pool == nil {
		return ClusterIdentity{}, errors.New("db: cannot inspect cluster identity on nil pool")
	}
	return inspectClusterIdentity(ctx, p.pool)
}

func inspectClusterIdentity(ctx context.Context, q preflightQueryRower) (ClusterIdentity, error) {
	var id ClusterIdentity
	if err := q.QueryRow(ctx, inspectBaseClusterIdentitySQL).Scan(
		&id.DatabaseName,
		&id.ServerAddr,
		&id.ServerPort,
		&id.PostmasterStartTime,
		&id.ConfLoadTime,
		&id.ServerVersion,
	); err != nil {
		return ClusterIdentity{}, fmt.Errorf("db: inspect base cluster identity: %w", err)
	}
	id.ServerVersion = strings.TrimSpace(id.ServerVersion)

	var sysID string
	err := q.QueryRow(ctx, inspectSystemIdentifierSQL).Scan(&sysID)
	switch {
	case err == nil:
		id.SystemIdentifier = strings.TrimSpace(sysID)
	case isInsufficientPrivilege(err):
		// Managed PostgreSQL deployments may revoke pg_control_system() from non-superusers;
		// callers fall back to postmaster start-time, config-load, version, and endpoint comparison.
	default:
		return ClusterIdentity{}, fmt.Errorf("db: inspect cluster system identifier: %w", err)
	}
	return id, nil
}

// SameCluster reports whether a and b identify the same underlying PostgreSQL cluster or database instance.
// Used for mutual exclusion checks, so ambiguous fallback signals fail closed toward true.
func SameCluster(a, b ClusterIdentity) bool {
	if a.SystemIdentifier != "" && b.SystemIdentifier != "" {
		return a.SystemIdentifier == b.SystemIdentifier
	}
	if !samePostmasterStart(a, b) || (a.ServerVersion != "" && b.ServerVersion != "" && a.ServerVersion != b.ServerVersion) {
		return false
	}
	// When pg_control_system() is revoked, exact microsecond postmaster start-time equality
	// with non-conflicting version identifies the same PostgreSQL postmaster even across
	// distinct databases, VIPs, IPv4/IPv6 endpoints, or Unix domain sockets.
	return sameServerEndpoint(a, b) || (a.DatabaseName != "" && a.DatabaseName == b.DatabaseName) ||
		a.ConfLoadTime.IsZero() || b.ConfLoadTime.IsZero() || a.ConfLoadTime.Equal(b.ConfLoadTime)
}

// SameDatabaseTarget positively proves that a and b connect to the exact same physical PostgreSQL cluster
// AND the exact same current_database(). Unlike SameCluster (which leans closed toward rejection on
// uncertainty), SameDatabaseTarget fails closed to false whenever cluster identity cannot be positively proven
// (for example matching only DatabaseName across two distinct servers or missing postmaster metadata).
func SameDatabaseTarget(a, b ClusterIdentity) bool {
	if a.DatabaseName == "" || a.DatabaseName != b.DatabaseName {
		return false
	}
	if a.SystemIdentifier != "" && b.SystemIdentifier != "" {
		return a.SystemIdentifier == b.SystemIdentifier
	}
	return samePostmasterStart(a, b) && !a.ConfLoadTime.IsZero() && a.ConfLoadTime.Equal(b.ConfLoadTime) &&
		a.ServerVersion != "" && a.ServerVersion == b.ServerVersion
}

func samePostmasterStart(a, b ClusterIdentity) bool {
	return !a.PostmasterStartTime.IsZero() && !b.PostmasterStartTime.IsZero() && a.PostmasterStartTime.Equal(b.PostmasterStartTime)
}

func sameServerEndpoint(a, b ClusterIdentity) bool {
	return a.ServerAddr != "" && a.ServerAddr == b.ServerAddr &&
		a.ServerPort > 0 && a.ServerPort == b.ServerPort
}

// VerifyDistinctClusters fails closed when primaryPool and secondaryPool connect to the same PostgreSQL cluster.
func VerifyDistinctClusters(ctx context.Context, primaryPool, secondaryPool *Pool) error {
	if primaryPool == nil || secondaryPool == nil {
		return errors.New("db: both pools are required to verify distinct clusters")
	}
	primaryID, err := primaryPool.InspectClusterIdentity(ctx)
	if err != nil {
		return fmt.Errorf("db: inspect primary cluster identity: %w", err)
	}
	secondaryID, err := secondaryPool.InspectClusterIdentity(ctx)
	if err != nil {
		return fmt.Errorf("db: inspect secondary cluster identity: %w", err)
	}
	if SameCluster(primaryID, secondaryID) {
		return fmt.Errorf(
			"db: primary database %q and isolated secondary database %q point to the same PostgreSQL cluster",
			primaryID.DatabaseName,
			secondaryID.DatabaseName,
		)
	}
	return nil
}

// VerifyDistinctDatabases fails closed when primaryPool and secondaryPool connect to the same
// PostgreSQL database on the same cluster, or when they share a cluster and either database name
// cannot be determined. Distinct non-empty databases on the same PostgreSQL cluster and physically
// distinct clusters are both allowed.
func VerifyDistinctDatabases(ctx context.Context, primaryPool, secondaryPool *Pool) error {
	if primaryPool == nil || secondaryPool == nil {
		return errors.New("db: both pools are required to verify distinct databases")
	}
	primaryID, err := primaryPool.InspectClusterIdentity(ctx)
	if err != nil {
		return fmt.Errorf("db: inspect primary cluster identity: %w", err)
	}
	secondaryID, err := secondaryPool.InspectClusterIdentity(ctx)
	if err != nil {
		return fmt.Errorf("db: inspect secondary cluster identity: %w", err)
	}
	return checkDistinctDatabaseIdentities(primaryID, secondaryID, "isolated secondary database")
}

// checkDistinctDatabaseIdentities verifies that two inspected identities do not resolve to the
// same PostgreSQL database on the same cluster (failing closed when cluster matches and either
// database name is empty).
func checkDistinctDatabaseIdentities(primaryID, secondaryID ClusterIdentity, secondaryLabel string) error {
	if !SameCluster(primaryID, secondaryID) {
		return nil
	}
	if primaryID.DatabaseName == "" || secondaryID.DatabaseName == "" {
		return fmt.Errorf(
			"db: primary database %q and %s %q point to the same PostgreSQL cluster without distinct database names",
			primaryID.DatabaseName,
			secondaryLabel,
			secondaryID.DatabaseName,
		)
	}
	if primaryID.DatabaseName == secondaryID.DatabaseName {
		return fmt.Errorf(
			"db: primary database %q and %s %q point to the same PostgreSQL cluster and database",
			primaryID.DatabaseName,
			secondaryLabel,
			secondaryID.DatabaseName,
		)
	}
	return nil
}

// VerifyDistinctMigrateTargets connects directly with short-lived migrator connections and fails closed
// before any DDL runs when primaryCfg and secondaryCfg resolve to the same PostgreSQL database on the
// same cluster (or when either database name cannot be determined on the same cluster), or when
// forbiddenSecondaryRelation already exists in secondaryCfg. Distinct non-empty databases on the same
// PostgreSQL cluster are allowed.
func VerifyDistinctMigrateTargets(
	ctx context.Context,
	primaryCfg, secondaryCfg MigrateConfig,
	forbiddenSecondaryRelation string,
) error {
	primaryConn, err := connectMigratePreflight(ctx, primaryCfg)
	if err != nil {
		return fmt.Errorf("db: connect primary migrator preflight: %w", err)
	}
	defer func() { _ = primaryConn.Close(context.WithoutCancel(ctx)) }()

	secondaryConn, err := connectMigratePreflight(ctx, secondaryCfg)
	if err != nil {
		return fmt.Errorf("db: connect secondary migrator preflight: %w", err)
	}
	defer func() { _ = secondaryConn.Close(context.WithoutCancel(ctx)) }()

	primaryID, err := inspectClusterIdentity(ctx, primaryConn)
	if err != nil {
		return fmt.Errorf("db: inspect primary migration cluster identity: %w", err)
	}
	secondaryID, err := inspectClusterIdentity(ctx, secondaryConn)
	if err != nil {
		return fmt.Errorf("db: inspect secondary migration cluster identity: %w", err)
	}
	if err := checkDistinctDatabaseIdentities(primaryID, secondaryID, "isolated secondary migration target"); err != nil {
		return err
	}
	if trimmed := strings.TrimSpace(forbiddenSecondaryRelation); trimmed != "" {
		exists, relErr := hasRelation(ctx, secondaryConn, trimmed)
		if relErr != nil {
			return relErr
		}
		if exists {
			return fmt.Errorf(
				"db: isolated secondary migration target %q contains forbidden relation %s",
				secondaryID.DatabaseName,
				trimmed,
			)
		}
	}
	return nil
}

// VerifySameMigrateAndRuntimeTarget connects with short-lived connections for both migCfg and runtimeCfg
// and verifies before any DDL runs that both target the exact same physical PostgreSQL cluster and
// current_database() (never relying on database name equality alone).
func VerifySameMigrateAndRuntimeTarget(ctx context.Context, migCfg MigrateConfig, runtimeCfg PoolConfig) error {
	migConn, err := connectMigratePreflight(ctx, migCfg)
	if err != nil {
		return fmt.Errorf("db: connect migrator target identity preflight: %w", err)
	}
	defer func() { _ = migConn.Close(context.WithoutCancel(ctx)) }()

	runtimeConn, err := connectPoolPreflight(ctx, runtimeCfg)
	if err != nil {
		return fmt.Errorf("db: connect runtime target identity preflight: %w", err)
	}
	defer func() { _ = runtimeConn.Close(context.WithoutCancel(ctx)) }()

	migID, err := inspectClusterIdentity(ctx, migConn)
	if err != nil {
		return fmt.Errorf("db: inspect migrator target identity: %w", err)
	}
	runtimeID, err := inspectClusterIdentity(ctx, runtimeConn)
	if err != nil {
		return fmt.Errorf("db: inspect runtime target identity: %w", err)
	}
	if !SameDatabaseTarget(migID, runtimeID) {
		return fmt.Errorf(
			"db: migrator target (db=%q, sysid=%q) and runtime target (db=%q, sysid=%q) do not resolve to the same PostgreSQL cluster and database",
			migID.DatabaseName,
			migID.SystemIdentifier,
			runtimeID.DatabaseName,
			runtimeID.SystemIdentifier,
		)
	}
	return nil
}

// HasRelationMigrate checks whether qualifiedName exists on the database targeted by cfg using a short-lived connection.
func HasRelationMigrate(ctx context.Context, cfg MigrateConfig, qualifiedName string) (bool, error) {
	conn, err := connectMigratePreflight(ctx, cfg)
	if err != nil {
		return false, fmt.Errorf("db: connect migrator relation probe: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	return hasRelation(ctx, conn, qualifiedName)
}

func connectMigratePreflight(ctx context.Context, cfg MigrateConfig) (*pgx.Conn, error) {
	connCfg, err := buildMigrateConnConfig(cfg)
	if err != nil {
		return nil, err
	}
	return pgx.ConnectConfig(ctx, connCfg)
}

func connectPoolPreflight(ctx context.Context, cfg PoolConfig) (*pgx.Conn, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	connCfg, err := pgx.ParseConfig(cfg.DSN.ExposeSecret())
	if err != nil {
		return nil, fmt.Errorf("db: parse runtime preflight dsn: %w", err)
	}
	if cfg.ConnectTimeout > 0 {
		connCfg.ConnectTimeout = cfg.ConnectTimeout
	}
	applyInternalTLSToConnConfig(connCfg, cfg.TLSAllowTLS12)
	return pgx.ConnectConfig(ctx, connCfg)
}

// HasRelation reports whether qualifiedName (for example "public.pending_events") resolves in p via to_regclass.
func (p *Pool) HasRelation(ctx context.Context, qualifiedName string) (bool, error) {
	if p == nil || p.pool == nil {
		return false, errors.New("db: cannot check relation on nil pool")
	}
	return hasRelation(ctx, p.pool, qualifiedName)
}

func hasRelation(ctx context.Context, q preflightQueryRower, qualifiedName string) (bool, error) {
	trimmed := strings.TrimSpace(qualifiedName)
	if trimmed == "" {
		return false, errors.New("db: qualified relation name must not be empty")
	}
	var exists bool
	if err := q.QueryRow(ctx, checkRelationExistsSQL, trimmed).Scan(&exists); err != nil {
		return false, fmt.Errorf("db: check relation %q: %w", trimmed, err)
	}
	return exists, nil
}

// VerifyMigrationsApplied verifies that every version in requiredVersions is currently applied
// (latest row per version_id has is_applied = true) in public.goose_db_version.
func (p *Pool) VerifyMigrationsApplied(ctx context.Context, requiredVersions []int64) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot verify applied migrations on nil pool")
	}
	if len(requiredVersions) == 0 {
		return errors.New("db: required migration versions list must not be empty")
	}
	hasTable, err := hasRelation(ctx, p.pool, gooseVersionTableRelation)
	if err != nil {
		return err
	}
	if !hasTable {
		return fmt.Errorf("db: migration history table %s is missing", gooseVersionTableRelation)
	}

	const query = `
SELECT DISTINCT ON (version_id) version_id, is_applied
FROM public.goose_db_version
WHERE version_id = ANY($1::bigint[])
ORDER BY version_id ASC, id DESC`
	rows, err := p.pool.Query(ctx, query, requiredVersions)
	if err != nil {
		return fmt.Errorf("db: query applied migration versions from %s: %w", gooseVersionTableRelation, err)
	}
	defer rows.Close()
	applied := make(map[int64]bool, len(requiredVersions))
	for rows.Next() {
		var version int64
		var isApplied bool
		if scanErr := rows.Scan(&version, &isApplied); scanErr != nil {
			return fmt.Errorf("db: scan applied migration version: %w", scanErr)
		}
		applied[version] = isApplied
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("db: iterate applied migration versions: %w", err)
	}
	return checkRequiredMigrations(requiredVersions, applied)
}

func checkRequiredMigrations(requiredVersions []int64, applied map[int64]bool) error {
	var missing []int64
	for _, want := range requiredVersions {
		if !applied[want] {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("db: required migration versions are not applied: %v", missing)
	}
	return nil
}

// VerifyTablePrivilegesAndForceRLS verifies that qualifiedTable exists, has both ENABLE and FORCE
// ROW LEVEL SECURITY active, and grants all requiredPrivileges to the pool's current_user.
func (p *Pool) VerifyTablePrivilegesAndForceRLS(ctx context.Context, qualifiedTable string, requiredPrivileges []string) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot verify table privileges on nil pool")
	}
	trimmed := strings.TrimSpace(qualifiedTable)
	if trimmed == "" {
		return errors.New("db: qualified table name must not be empty")
	}
	var (
		rlsEnabled bool
		rlsForced  bool
	)
	const rlsSQL = `
SELECT c.relrowsecurity, c.relforcerowsecurity
FROM pg_catalog.pg_class AS c
WHERE c.oid = pg_catalog.to_regclass($1)`
	if err := p.pool.QueryRow(ctx, rlsSQL, trimmed).Scan(&rlsEnabled, &rlsForced); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("db: required table %s does not exist", trimmed)
		}
		return fmt.Errorf("db: inspect RLS status for %s: %w", trimmed, err)
	}
	if !rlsEnabled || !rlsForced {
		return fmt.Errorf("db: table %s must have ENABLE and FORCE ROW LEVEL SECURITY (enabled=%t, forced=%t)", trimmed, rlsEnabled, rlsForced)
	}
	for _, priv := range requiredPrivileges {
		var allowed bool
		if err := p.pool.QueryRow(ctx, `SELECT pg_catalog.has_table_privilege(current_user, $1, $2)`, trimmed, priv).Scan(&allowed); err != nil {
			return fmt.Errorf("db: check %s privilege on %s: %w", priv, trimmed, err)
		}
		if !allowed {
			return fmt.Errorf("db: runtime role lacks %s privilege on %s", priv, trimmed)
		}
	}
	return nil
}

// VerifyColumnPrivilege checks that columnName exists on qualifiedTable and that roleName
// (or current_user when roleName is empty) has exactly wantAllowed for privilege (for example "SELECT").
func (p *Pool) VerifyColumnPrivilege(ctx context.Context, roleName, qualifiedTable, columnName, privilege string, wantAllowed bool) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot verify column privilege on nil pool")
	}
	trimmedTable := strings.TrimSpace(qualifiedTable)
	trimmedCol := strings.TrimSpace(columnName)
	if trimmedTable == "" || trimmedCol == "" {
		return errors.New("db: qualified table and column names must not be empty")
	}
	var colExists bool
	const existsSQL = `
SELECT EXISTS (
    SELECT 1
    FROM pg_catalog.pg_attribute
    WHERE attrelid = pg_catalog.to_regclass($1)
      AND attname = $2
      AND attnum > 0
      AND NOT attisdropped
)`
	if err := p.pool.QueryRow(ctx, existsSQL, trimmedTable, trimmedCol).Scan(&colExists); err != nil {
		return fmt.Errorf("db: check column %s.%s existence: %w", trimmedTable, trimmedCol, err)
	}
	if !colExists {
		return fmt.Errorf("db: required column %s.%s does not exist", trimmedTable, trimmedCol)
	}

	var allowed bool
	role := strings.TrimSpace(roleName)
	var row pgx.Row
	if role == "" {
		role = "current_user"
		row = p.pool.QueryRow(ctx, `SELECT pg_catalog.has_column_privilege(current_user, $1, $2, $3)`, trimmedTable, trimmedCol, privilege)
	} else {
		row = p.pool.QueryRow(ctx, `SELECT pg_catalog.has_column_privilege($1, $2, $3, $4)`, role, trimmedTable, trimmedCol, privilege)
	}
	if err := row.Scan(&allowed); err != nil {
		return fmt.Errorf("db: check %s privilege on %s.%s: %w", privilege, trimmedTable, trimmedCol, err)
	}
	if allowed != wantAllowed {
		return fmt.Errorf("db: role %s column privilege %s on %s.%s = %t, want %t", role, privilege, trimmedTable, trimmedCol, allowed, wantAllowed)
	}
	return nil
}

// VerifySystemReadRole checks the switch-only role grant and the effective
// cross-tenant read policies of each schema-qualified table.
func (p *Pool) VerifySystemReadRole(ctx context.Context, tables ...string) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot verify system read role on nil pool")
	}
	// Check before SET ROLE: an inheriting worker would combine its payload
	// grants with the system reader's unrestricted row visibility.
	var inherits bool
	if err := p.pool.QueryRow(ctx, `SELECT pg_catalog.pg_has_role(current_user, $1::name, 'USAGE')`, systemReadRoleName).Scan(&inherits); err != nil {
		return fmt.Errorf("db: check %s membership: %w", systemReadRoleName, err)
	}
	if inherits {
		return fmt.Errorf("db: runtime role must not inherit %s; grant WITH INHERIT FALSE", systemReadRoleName)
	}
	return p.WithinSystemRead(ctx, func(txCtx context.Context, r GlobalReader) error {
		conn := raw.UnwrapGlobalReader(r)
		var activeRole string
		if err := conn.QueryRow(txCtx, checkCurrentUserSQL).Scan(&activeRole); err != nil {
			return fmt.Errorf("db: verify %s switch capability: %w", systemReadRoleName, err)
		}
		if activeRole != systemReadRoleName {
			return fmt.Errorf("db: expected active role %q inside WithinSystemRead, got %q", systemReadRoleName, activeRole)
		}
		for _, table := range tables {
			schema, name, _ := strings.Cut(table, ".")
			var visible bool
			if err := conn.QueryRow(txCtx, checkSystemReadPolicySQL, schema, name).Scan(&visible); err != nil {
				return fmt.Errorf("db: verify %s policies on %s: %w", systemReadRoleName, table, err)
			}
			if !visible {
				return fmt.Errorf("db: %s requires unrestricted SELECT on %s", systemReadRoleName, table)
			}
		}
		return nil
	})
}

// VerifySystemReadContract requires a single true result under role_system_ro.
func (p *Pool) VerifySystemReadContract(ctx context.Context, sql string, args ...any) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot run system read query on nil pool")
	}
	return p.WithinSystemRead(ctx, func(txCtx context.Context, r GlobalReader) error {
		var valid bool
		if err := raw.UnwrapActiveGlobalTx(r).QueryRow(txCtx, sql, args...).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return errors.New("db: system read contract not satisfied")
		}
		return nil
	})
}

// VerifyNoSystemReadRole rejects superuser/BYPASSRLS roles as well as any role
// holding MEMBER, USAGE, or SET privilege on role_system_ro. Tenant-scoped API
// and client-connector processes use this guard on dedicated event pools so
// cross-tenant worker credentials cannot be misconfigured on customer-facing
// hosts.
func (p *Pool) VerifyNoSystemReadRole(ctx context.Context) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot verify tenant-only role on nil pool")
	}
	if err := p.VerifyTenantPoolEnforcesRLS(ctx); err != nil {
		return err
	}
	var (
		sessionDiffers bool
		hasSystemRole  bool
		sessionBypass  bool
	)
	if err := p.pool.QueryRow(ctx, `
SELECT
    session_user <> current_user,
    COALESCE((
        SELECT pg_catalog.pg_has_role(current_user, oid, 'MEMBER')
            OR pg_catalog.pg_has_role(current_user, oid, 'USAGE')
            OR pg_catalog.pg_has_role(current_user, oid, 'SET')
            OR pg_catalog.pg_has_role(session_user, oid, 'MEMBER')
            OR pg_catalog.pg_has_role(session_user, oid, 'USAGE')
            OR pg_catalog.pg_has_role(session_user, oid, 'SET')
        FROM pg_catalog.pg_roles
        WHERE rolname = $1
    ), false),
    EXISTS (
        SELECT 1
        FROM pg_catalog.pg_roles
        WHERE rolname = session_user
          AND (rolsuper OR rolbypassrls)
    )`, systemReadRoleName).Scan(&sessionDiffers, &hasSystemRole, &sessionBypass); err != nil {
		return fmt.Errorf("db: check %s absence: %w", systemReadRoleName, err)
	}
	if sessionBypass {
		return fmt.Errorf("%w: session_user holds SUPERUSER or BYPASSRLS", ErrRLSBypassRole)
	}
	if sessionDiffers {
		return errors.New("db: tenant runtime connection session_user must equal current_user")
	}
	if hasSystemRole {
		return fmt.Errorf("db: tenant runtime role must not hold %s membership, USAGE, or SET privilege", systemReadRoleName)
	}
	return nil
}

func isInsufficientPrivilege(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == pgerrcode.InsufficientPrivilege
}
