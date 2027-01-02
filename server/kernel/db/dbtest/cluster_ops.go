package dbtest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// TestDatabase holds per-test connection DSNs for an isolated cloned PostgreSQL 18 database.
type TestDatabase struct {
	// Name is the isolated PostgreSQL database name dropped on test cleanup.
	Name string
	// HostPort is the host:port endpoint of the backing external PostgreSQL 18 server.
	HostPort string
	// Migrator is the role_migrator DSN targeting this database.
	Migrator string
	// App is the role_app_tenant DSN targeting this database.
	App string
	// AdminRO is the role_admin_ro DSN targeting this database.
	AdminRO string
	// AdminRW is the role_admin_rw DSN targeting this database.
	AdminRW string
	// Worker is the role_worker DSN targeting this database.
	Worker string
	// Superuser is the postgres superuser DSN targeting this database.
	Superuser string
}

// RolePools bundles verified PostgreSQL 18 non-superuser, non-bypass-RLS runtime pools for a TestDatabase.
type RolePools struct {
	// App is the role_app_tenant pool.
	App *db.Pool
	// AdminRO is the role_admin_ro pool.
	AdminRO *db.Pool
	// AdminRW is the role_admin_rw pool.
	AdminRW *db.Pool
	// Worker is the role_worker pool.
	Worker *db.Pool
}

// PoolConfig builds a test-tuned db.PoolConfig targeting role on this database with maxConns
// (defaulting to 4 when maxConns <= 0), MinConns=0, and DisablePoolStats=true.
func (d *TestDatabase) PoolConfig(role string, maxConns int32) db.PoolConfig {
	if maxConns <= 0 {
		maxConns = defaultTestRolePoolMax
	}
	cfg := db.DefaultPoolConfig()
	cfg.PoolName = role
	cfg.MaxConns = maxConns
	cfg.MinConns = 0
	cfg.DisablePoolStats = true
	if d != nil {
		if dsn, ok := d.roleDSN(role); ok {
			cfg.DSN = config.NewSecret(dsn)
		}
	}
	return cfg
}

// PgBouncerPoolConfig builds a test-tuned db.PoolConfig targeting role on this database routed through pgbouncerAddr.
// It fails closed with an error if pgbouncerAddr is blank, role has no configured DSN, or DSN rewriting fails.
func (d *TestDatabase) PgBouncerPoolConfig(pgbouncerAddr, role string, maxConns int32) (db.PoolConfig, error) {
	addr := strings.TrimSpace(pgbouncerAddr)
	if addr == "" {
		return db.PoolConfig{}, errors.New("dbtest: pgbouncer address must not be empty")
	}
	cfg := d.PoolConfig(role, maxConns)
	if cfg.DSN.IsEmpty() {
		return db.PoolConfig{}, fmt.Errorf("dbtest: unsupported or unconfigured login role %q", role)
	}
	rewritten, err := rewriteDSNHostPort(cfg.DSN.ExposeSecret(), addr)
	if err != nil {
		return db.PoolConfig{}, fmt.Errorf("dbtest: rewrite DSN for PgBouncer %q: %w", addr, err)
	}
	cfg.DSN = config.NewSecret(rewritten)
	return cfg, nil
}

// OpenRolePool opens a verified PostgreSQL 18 NOSUPERUSER NOBYPASSRLS pool for role with maxConns
// (defaulting to 4 when <= 0) and registers tb.Cleanup(pool.Close).
func (d *TestDatabase) OpenRolePool(tb testing.TB, role string, maxConns int32) *db.Pool {
	tb.Helper()
	return d.openVerifiedRolePool(tb, role, d.PoolConfig(role, maxConns))
}

// OpenPgBouncerRolePool opens a verified PostgreSQL 18 NOSUPERUSER NOBYPASSRLS pool routed through pgbouncerAddr
// and registers tb.Cleanup(pool.Close).
func (d *TestDatabase) OpenPgBouncerRolePool(tb testing.TB, pgbouncerAddr, role string, maxConns int32) *db.Pool {
	tb.Helper()
	cfg, err := d.PgBouncerPoolConfig(pgbouncerAddr, role, maxConns)
	if err != nil {
		tb.Fatalf("dbtest: build PgBouncer pool config for %s: %v", role, err)
	}
	return d.openVerifiedRolePool(tb, role, cfg)
}

// OpenRolePools opens verified PostgreSQL 18 NOSUPERUSER NOBYPASSRLS runtime pools for App, AdminRO, AdminRW, and Worker
// and registers tb.Cleanup to close each pool before the test database is dropped.
func (d *TestDatabase) OpenRolePools(tb testing.TB) RolePools {
	tb.Helper()
	return RolePools{
		App:     d.OpenRolePool(tb, RoleAppTenant, defaultTestRolePoolMax),
		AdminRO: d.OpenRolePool(tb, RoleAdminRO, defaultTestRolePoolMax),
		AdminRW: d.OpenRolePool(tb, RoleAdminRW, defaultTestRolePoolMax),
		Worker:  d.OpenRolePool(tb, RoleWorker, defaultTestRolePoolMax),
	}
}

// OpenConn opens a verified PostgreSQL 18 NOSUPERUSER NOBYPASSRLS connection for role on this
// database and registers tb.Cleanup to close it.
func (d *TestDatabase) OpenConn(tb testing.TB, role string) *pgx.Conn {
	tb.Helper()
	if d == nil {
		tb.Fatal("dbtest: TestDatabase must not be nil")
	}
	dsn, ok := d.roleDSN(role)
	if !ok || dsn == "" {
		tb.Fatalf("dbtest: unsupported or unconfigured login role %q", role)
	}
	conn, err := pgx.Connect(tb.Context(), dsn)
	if err != nil {
		tb.Fatalf("dbtest: connect %s to %s: %v", role, d.Name, err)
	}
	tb.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), databaseCleanupOpTimeout)
		defer cancel()
		_ = conn.Close(cleanCtx)
	})
	verifyPG18Role(tb, conn, role)
	return conn
}

// OpenSuperuser opens a PostgreSQL 18 superuser connection to this database and registers tb.Cleanup
// to close it. Use exclusively for test-only fixture seeding and direct database-state observation,
// never as an application runtime connection.
func (d *TestDatabase) OpenSuperuser(tb testing.TB) *pgx.Conn {
	tb.Helper()
	if d == nil {
		tb.Fatal("dbtest: TestDatabase must not be nil")
	}
	if d.Superuser == "" {
		tb.Fatal("dbtest: TestDatabase.Superuser DSN must not be empty")
	}
	conn, err := pgx.Connect(tb.Context(), d.Superuser)
	if err != nil {
		tb.Fatalf("dbtest: connect superuser to %s: %v", d.Name, err)
	}
	tb.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), databaseCleanupOpTimeout)
		defer cancel()
		_ = conn.Close(cleanCtx)
	})
	return conn
}

// OpenMigrator opens a verified PostgreSQL 18 role_migrator connection and registers tb.Cleanup to close it.
func (d *TestDatabase) OpenMigrator(tb testing.TB) *pgx.Conn {
	tb.Helper()
	return d.OpenConn(tb, RoleMigrator)
}

func (d *TestDatabase) openVerifiedRolePool(tb testing.TB, role string, cfg db.PoolConfig) *db.Pool {
	tb.Helper()
	if d == nil {
		tb.Fatal("dbtest: TestDatabase must not be nil")
	}
	if dsn, ok := d.roleDSN(role); !ok || dsn == "" {
		tb.Fatalf("dbtest: unsupported or unconfigured login role %q", role)
	}
	pool, err := db.Open(tb.Context(), cfg)
	if err != nil {
		tb.Fatalf("dbtest: open %s pool: %v", role, err)
	}
	tb.Cleanup(pool.Close)
	verifyPG18Role(tb, pool.RawPool(), role)
	return pool
}

func (d *TestDatabase) roleDSN(role string) (string, bool) {
	switch role {
	case RoleMigrator:
		return d.Migrator, true
	case RoleAppTenant:
		return d.App, true
	case RoleAdminRO:
		return d.AdminRO, true
	case RoleAdminRW:
		return d.AdminRW, true
	case RoleWorker:
		return d.Worker, true
	default:
		return "", false
	}
}

func (c *TemplateCluster) bootstrap(ctx context.Context, migrateFn func(context.Context, db.MigrateConfig) error) error {
	if err := c.ensureRolesProvisioned(ctx); err != nil {
		return err
	}
	if err := c.ensureTemplateDatabase(ctx, c.templateDB, migrateFn); err != nil {
		return err
	}
	if c.templateDB == c.emptyTemplateDB {
		c.emptyReady.Store(true)
	}
	return nil
}

func (c *TemplateCluster) ensureRolesProvisioned(ctx context.Context) error {
	stamp := roleProvisionStamp(c.superuserPassword, c.roleSpecs)
	return c.withAdvisoryLock(ctx, hashLockKey(advisoryLockRolesKey), func(conn *pgxpool.Conn) error {
		var existing string
		const checkSQL = `SELECT COALESCE(shobj_description(oid, 'pg_authid'), '') FROM pg_roles WHERE rolname = $1`
		if err := conn.QueryRow(ctx, checkSQL, RoleMigrator).Scan(&existing); err == nil && existing == stamp {
			return nil
		}
		if err := applyIdempotentRoleDefinitions(ctx, conn, c.roleSpecs, c.rolePasswords); err != nil {
			return err
		}
		commentSQL := fmt.Sprintf("COMMENT ON ROLE %s IS '%s'", pgx.Identifier{RoleMigrator}.Sanitize(), stamp)
		if _, err := conn.Exec(ctx, commentSQL); err != nil {
			return fmt.Errorf("dbtest: stamp role version: %w", err)
		}
		return nil
	})
}

func (c *TemplateCluster) ensureTemplateDatabase(
	ctx context.Context,
	tplName string,
	migrateFn func(context.Context, db.MigrateConfig) error,
) error {
	return c.withAdvisoryLock(ctx, lockKeyTemplate(tplName), func(conn *pgxpool.Conn) error {
		exists, err := databaseExists(ctx, conn, tplName)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		c.cleanupOrphanedStagingDBs(ctx, conn, tplName)
		return c.buildAndPublishTemplate(ctx, conn, tplName, migrateFn)
	})
}

func (c *TemplateCluster) buildAndPublishTemplate(
	ctx context.Context,
	conn *pgxpool.Conn,
	tplName string,
	migrateFn func(context.Context, db.MigrateConfig) error,
) error {
	suffix, err := randomHex(stagingSuffixByteLen)
	if err != nil {
		return fmt.Errorf("dbtest: generate staging suffix: %w", err)
	}
	stgName := tplName + "_stg_" + suffix

	dropStaging := func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), databaseCleanupOpTimeout)
		defer cancel()
		_, _ = conn.Exec(cleanCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{stgName}.Sanitize()+" WITH (FORCE)")
	}
	if err := createDBWithGrants(ctx, conn, stgName, "", c.roleSpecs); err != nil {
		dropStaging()
		return err
	}
	if err := c.applyPublicSchemaGrants(ctx, stgName); err != nil {
		dropStaging()
		return err
	}
	if migrateFn != nil {
		mCfg := db.DefaultMigrateConfig()
		mCfg.DSN = config.NewSecret(c.roleDSN(RoleMigrator, stgName))
		if err := migrateFn(ctx, mCfg); err != nil {
			dropStaging()
			return fmt.Errorf("dbtest: migrate template database %q: %w", tplName, err)
		}
	}
	if err := c.finalizeAndRenameStaging(ctx, conn, stgName, tplName); err != nil {
		dropStaging()
		return err
	}
	return nil
}

func (c *TemplateCluster) finalizeAndRenameStaging(ctx context.Context, conn *pgxpool.Conn, stgName, tplName string) error {
	if err := terminateDatabaseBackendsOnConn(ctx, conn, stgName); err != nil {
		return err
	}
	lockSQL := "ALTER DATABASE " + pgx.Identifier{stgName}.Sanitize() + " WITH ALLOW_CONNECTIONS false"
	if _, err := conn.Exec(ctx, lockSQL); err != nil {
		return fmt.Errorf("dbtest: disable connections on staging %q: %w", stgName, err)
	}
	if err := terminateDatabaseBackendsOnConn(ctx, conn, stgName); err != nil {
		return err
	}
	renameSQL := fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", pgx.Identifier{stgName}.Sanitize(), pgx.Identifier{tplName}.Sanitize())
	if _, err := conn.Exec(ctx, renameSQL); err != nil {
		return fmt.Errorf("dbtest: publish template %q from %q: %w", tplName, stgName, err)
	}
	return nil
}

func (c *TemplateCluster) cleanupOrphanedStagingDBs(ctx context.Context, conn *pgxpool.Conn, tplName string) {
	const query = `
		SELECT d.datname
		FROM pg_database d
		WHERE starts_with(d.datname, $1)
		  AND NOT EXISTS (SELECT 1 FROM pg_stat_activity a WHERE a.datname = d.datname)`
	rows, err := conn.Query(ctx, query, tplName+"_stg_")
	if err != nil {
		return
	}
	var orphans []string
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr == nil && name != "" {
			orphans = append(orphans, name)
		}
	}
	rows.Close()
	for _, orphan := range orphans {
		_, _ = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{orphan}.Sanitize()+" WITH (FORCE)")
	}
}

func (c *TemplateCluster) applyPublicSchemaGrants(ctx context.Context, dbName string) error {
	conn, err := pgx.Connect(ctx, c.dsn(c.superUser, c.superuserPassword, dbName))
	if err != nil {
		return fmt.Errorf("dbtest: connect superuser to %q for schema grants: %w", dbName, err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var usageRoles []string
	for _, role := range c.roleSpecs {
		if role.SchemaPublicAll {
			sql := "GRANT ALL ON SCHEMA public TO " + pgx.Identifier{role.Name}.Sanitize()
			if _, execErr := conn.Exec(ctx, sql); execErr != nil {
				return fmt.Errorf("dbtest: grant public all to %s: %w", role.Name, execErr)
			}
		}
		if role.SchemaPublicUsage {
			usageRoles = append(usageRoles, pgx.Identifier{role.Name}.Sanitize())
		}
	}
	if len(usageRoles) > 0 {
		sql := "GRANT USAGE ON SCHEMA public TO " + strings.Join(usageRoles, ", ")
		if _, execErr := conn.Exec(ctx, sql); execErr != nil {
			return fmt.Errorf("dbtest: grant public usage: %w", execErr)
		}
	}
	return nil
}

func (c *TemplateCluster) createIsolatedDatabase(tb testing.TB, fromTemplate bool) *TestDatabase {
	tb.Helper()
	suffix, err := randomHex(randomDBSuffixByteLen)
	if err != nil {
		tb.Fatalf("dbtest: generate random database suffix: %v", err)
	}
	dbName := "test_db_" + suffix

	opCtx, cancel := context.WithTimeout(tb.Context(), databaseOperationTimeout)
	defer cancel()

	templateName := c.templateDB
	if !fromTemplate {
		templateName = c.emptyTemplateDB
		if !c.emptyReady.Load() {
			if ensureErr := c.ensureTemplateDatabase(opCtx, templateName, nil); ensureErr != nil {
				tb.Fatalf("dbtest: ensure empty template database: %v", ensureErr)
			}
			c.emptyReady.Store(true)
		}
	}

	if cloneErr := c.cloneFromTemplate(opCtx, dbName, templateName); cloneErr != nil {
		tb.Fatalf("dbtest: create database %s from template %s: %v", dbName, templateName, cloneErr)
	}

	tb.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(tb.Context()), databaseCleanupOpTimeout)
		defer cleanCancel()
		if dropErr := c.dropDatabase(cleanCtx, dbName); dropErr != nil {
			tb.Errorf("dbtest: cleanup drop database %s: %v", dbName, dropErr)
		}
	})

	return &TestDatabase{
		Name:      dbName,
		HostPort:  c.hostPort,
		Migrator:  c.optionalRoleDSN(RoleMigrator, dbName),
		App:       c.optionalRoleDSN(RoleAppTenant, dbName),
		AdminRO:   c.optionalRoleDSN(RoleAdminRO, dbName),
		AdminRW:   c.optionalRoleDSN(RoleAdminRW, dbName),
		Worker:    c.optionalRoleDSN(RoleWorker, dbName),
		Superuser: c.dsn(c.superUser, c.superuserPassword, dbName),
	}
}

func (c *TemplateCluster) cloneFromTemplate(ctx context.Context, dbName, templateName string) error {
	createSQL := fmt.Sprintf(
		"CREATE DATABASE %s TEMPLATE %s ALLOW_CONNECTIONS true",
		pgx.Identifier{dbName}.Sanitize(),
		pgx.Identifier{templateName}.Sanitize(),
	)
	if err := c.withAdvisoryLock(ctx, lockKeyTemplate(templateName), func(conn *pgxpool.Conn) error {
		return execWithObjectInUseRetry(ctx, conn, createSQL)
	}); err != nil {
		return fmt.Errorf("clone database %q from %q: %w", dbName, templateName, err)
	}
	return grantDatabaseCreateRoles(ctx, c.adminPool, dbName, c.roleSpecs)
}

func (c *TemplateCluster) dropDatabase(ctx context.Context, dbName string) error {
	_, err := c.adminPool.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
	return err
}

func (c *TemplateCluster) withAdvisoryLock(ctx context.Context, lockKey int64, fn func(*pgxpool.Conn) error) error {
	conn, err := c.adminPool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("dbtest: acquire maintenance conn: %w", err)
	}
	locked := false
	defer func() {
		if locked {
			unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), advisoryUnlockOpTimeout)
			defer cancel()
			if _, unlockErr := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockKey); unlockErr != nil {
				// Never return a connection with an unreleased advisory lock back to the pool.
				_ = conn.Conn().Close(unlockCtx)
			}
		}
		conn.Release()
	}()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		return fmt.Errorf("dbtest: acquire advisory lock %d: %w", lockKey, err)
	}
	locked = true
	return fn(conn)
}

func (c *TemplateCluster) optionalRoleDSN(role, dbName string) string {
	pw, ok := c.rolePasswords[role]
	if !ok {
		return ""
	}
	return c.dsn(role, pw, dbName)
}

func (c *TemplateCluster) roleDSN(role, dbName string) string {
	return c.dsn(role, c.rolePasswords[role], dbName)
}

func (c *TemplateCluster) dsn(user, password, dbName string) string {
	u := &url.URL{
		Scheme:   defaultPostgresName,
		User:     url.UserPassword(user, password),
		Host:     c.hostPort,
		Path:     "/" + dbName,
		RawQuery: c.dsnQuery.Encode(),
	}
	return u.String()
}

func openMaintenancePool(ctx context.Context, superDSN string) (*pgxpool.Pool, error) {
	pCfg, err := pgxpool.ParseConfig(superDSN)
	if err != nil {
		return nil, fmt.Errorf("dbtest: parse maintenance pool config: %w", err)
	}
	pCfg.MaxConns = adminPoolMaxConns
	pCfg.MinConns = 0
	pCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool, err := pgxpool.NewWithConfig(ctx, pCfg)
	if err != nil {
		return nil, fmt.Errorf("dbtest: open maintenance pool: %w", err)
	}
	return pool, nil
}

func deriveRolePasswords(superPW string, specs []RoleSpec) map[string]string {
	rolePWs := make(map[string]string, len(specs))
	for _, spec := range specs {
		if !spec.Login {
			continue
		}
		sum := sha256.Sum256([]byte(roleDerivationTag + ":" + superPW + ":" + spec.Name))
		rolePWs[spec.Name] = hex.EncodeToString(sum[:16])
	}
	return rolePWs
}

func roleProvisionStamp(superPW string, specs []RoleSpec) string {
	h := sha256.New()
	_, _ = h.Write([]byte(roleDerivationTag + ":stamp:" + superPW + "\x00"))
	writeRoleSpecsDigest(h, specs)
	return "memoh_dbtest_roles_v1_" + hex.EncodeToString(h.Sum(nil)[:8])
}

func applyIdempotentRoleDefinitions(ctx context.Context, conn *pgxpool.Conn, specs []RoleSpec, rolePasswords map[string]string) error {
	for _, spec := range specs {
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, spec.Name).Scan(&exists); err != nil {
			return fmt.Errorf("dbtest: check role %s: %w", spec.Name, err)
		}
		verb := "CREATE ROLE"
		if exists {
			verb = "ALTER ROLE"
		}
		sql := buildRoleStatementSQL(verb, spec, rolePasswords[spec.Name])
		if _, err := conn.Exec(ctx, sql); err != nil {
			return fmt.Errorf("dbtest: %s %s: %w", strings.ToLower(verb), spec.Name, err)
		}
	}
	for _, spec := range specs {
		for _, grant := range spec.GrantMemberships {
			sql := fmt.Sprintf("GRANT %s TO %s", pgx.Identifier{grant.Role}.Sanitize(), pgx.Identifier{spec.Name}.Sanitize())
			if grant.InheritFalse {
				sql += " WITH INHERIT FALSE"
			}
			if _, err := conn.Exec(ctx, sql); err != nil {
				return fmt.Errorf("dbtest: grant %s to %s: %w", grant.Role, spec.Name, err)
			}
		}
	}
	return nil
}

func buildRoleStatementSQL(verb string, spec RoleSpec, password string) string {
	parts := []string{verb, pgx.Identifier{spec.Name}.Sanitize()}
	if spec.Login {
		parts = append(parts, "LOGIN", "PASSWORD", "'"+password+"'")
	} else {
		parts = append(parts, "NOLOGIN")
	}
	if spec.NoSuperuser {
		parts = append(parts, "NOSUPERUSER")
	}
	if spec.NoBypassRLS {
		parts = append(parts, "NOBYPASSRLS")
	}
	if spec.NoCreateDB {
		parts = append(parts, "NOCREATEDB")
	}
	if spec.NoCreateRole {
		parts = append(parts, "NOCREATEROLE")
	}
	return strings.Join(parts, " ")
}

func createDBWithGrants(ctx context.Context, conn *pgxpool.Conn, dbName, templateName string, specs []RoleSpec) error {
	createSQL := "CREATE DATABASE " + pgx.Identifier{dbName}.Sanitize()
	if templateName != "" {
		createSQL += " TEMPLATE " + pgx.Identifier{templateName}.Sanitize()
	}
	if _, err := conn.Exec(ctx, createSQL); err != nil {
		return fmt.Errorf("create database %q: %w", dbName, err)
	}
	return grantDatabaseCreateRoles(ctx, conn, dbName, specs)
}

func grantDatabaseCreateRoles(
	ctx context.Context,
	exec interface {
		Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	},
	dbName string,
	specs []RoleSpec,
) error {
	for _, spec := range specs {
		if spec.Login {
			connectSQL := fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", pgx.Identifier{dbName}.Sanitize(), pgx.Identifier{spec.Name}.Sanitize())
			if _, err := exec.Exec(ctx, connectSQL); err != nil {
				return fmt.Errorf("grant connect on %q to %s: %w", dbName, spec.Name, err)
			}
		}
		if spec.DatabaseCreate {
			grantSQL := fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s", pgx.Identifier{dbName}.Sanitize(), pgx.Identifier{spec.Name}.Sanitize())
			if _, err := exec.Exec(ctx, grantSQL); err != nil {
				return fmt.Errorf("grant create on %q to %s: %w", dbName, spec.Name, err)
			}
		}
	}
	return nil
}

func databaseExists(ctx context.Context, conn *pgxpool.Conn, dbName string) (bool, error) {
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, dbName).Scan(&exists); err != nil {
		return false, fmt.Errorf("dbtest: check database %q: %w", dbName, err)
	}
	return exists, nil
}

func terminateDatabaseBackendsOnConn(ctx context.Context, conn *pgxpool.Conn, dbName string) error {
	deadline := time.Now().Add(terminateWaitTimeout)
	for {
		if _, err := conn.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName); err != nil {
			return fmt.Errorf("dbtest: terminate backends on %q: %w", dbName, err)
		}
		var active int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName).Scan(&active); err != nil {
			return fmt.Errorf("dbtest: count active backends on %q: %w", dbName, err)
		}
		if active == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("dbtest: %d backend(s) still connected to %q after %s", active, dbName, terminateWaitTimeout)
		}
		timer := time.NewTimer(terminatePollInterval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func execWithObjectInUseRetry(ctx context.Context, conn *pgxpool.Conn, sql string) error {
	var lastErr error
	for attempt := range cloneRetryLimit {
		_, err := conn.Exec(ctx, sql)
		if err == nil {
			return nil
		}
		pgErr, isPG := errors.AsType[*pgconn.PgError](err)
		if !isPG || pgErr.Code != pgerrcode.ObjectInUse || attempt == cloneRetryLimit-1 {
			return err
		}
		lastErr = err
		timer := time.NewTimer(cloneRetryDelay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return lastErr
}

func verifyPG18Role(tb testing.TB, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, wantRole string,
) {
	tb.Helper()
	var (
		name    string
		super   bool
		bypass  bool
		version int
	)
	const query = `SELECT rolname, rolsuper, rolbypassrls, current_setting('server_version_num')::int FROM pg_roles WHERE rolname = current_user`
	if err := q.QueryRow(tb.Context(), query).Scan(&name, &super, &bypass, &version); err != nil {
		tb.Fatalf("dbtest: verify role %s: %v", wantRole, err)
	}
	if name != wantRole || super || bypass || version/postgresVersionDivisor != postgresMajorVersion {
		tb.Fatalf("dbtest: expected PostgreSQL %d role %s (NOSUPERUSER NOBYPASSRLS), got %s super=%t bypass=%t version=%d",
			postgresMajorVersion, wantRole, name, super, bypass, version)
	}
}

func rewriteDSNHostPort(rawDSN, newHostPort string) (string, error) {
	host, port, err := net.SplitHostPort(newHostPort)
	if err != nil || strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("invalid host:port %q", newHostPort)
	}
	u, err := url.Parse(rawDSN)
	if err != nil {
		return "", err
	}
	u.Host = net.JoinHostPort(host, port)
	return u.String(), nil
}

func lockKeyTemplate(tplName string) int64 {
	return hashLockKey(advisoryLockTemplatePref + tplName)
}

func hashLockKey(key string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	// Truncate high bit so the advisory lock key stays deterministic and non-negative across architectures.
	return int64(h.Sum64() & 0x7fffffffffffffff)
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
