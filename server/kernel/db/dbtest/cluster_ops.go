package dbtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/internal/dockertest"
)

// TestDatabase holds per-test connection DSNs for an isolated cloned PostgreSQL 18 database.
type TestDatabase struct {
	// Name is the isolated PostgreSQL database name dropped on test cleanup.
	Name string
	// HostPort is the loopback host:port endpoint of the backing PostgreSQL 18 container.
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

// OpenRolePool opens a verified PostgreSQL 18 NOSUPERUSER NOBYPASSRLS pool for role with maxConns
// (defaulting to 4 when <= 0) and registers tb.Cleanup(pool.Close).
func (d *TestDatabase) OpenRolePool(tb testing.TB, role string, maxConns int32) *db.Pool {
	tb.Helper()
	if d == nil {
		tb.Fatal("dbtest: TestDatabase must not be nil")
	}
	if dsn, ok := d.roleDSN(role); !ok || dsn == "" {
		tb.Fatalf("dbtest: unsupported or unconfigured login role %q", role)
	}
	pool, err := db.Open(tb.Context(), d.PoolConfig(role, maxConns))
	if err != nil {
		tb.Fatalf("dbtest: open %s pool: %v", role, err)
	}
	tb.Cleanup(pool.Close)
	verifyPG18Role(tb, pool.RawPool(), role)
	return pool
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

// OpenMigrator opens a verified PostgreSQL 18 role_migrator connection and registers tb.Cleanup to close it.
func (d *TestDatabase) OpenMigrator(tb testing.TB) *pgx.Conn {
	tb.Helper()
	conn, err := pgx.Connect(tb.Context(), d.Migrator)
	if err != nil {
		tb.Fatalf("dbtest: connect role_migrator to %s: %v", d.Name, err)
	}
	tb.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), databaseCleanupOpTimeout)
		defer cancel()
		_ = conn.Close(cleanCtx)
	})
	verifyPG18Role(tb, conn, RoleMigrator)
	return conn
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
	hostPort, err := dockertest.DiscoverPublishedPort(ctx, c.containerID, "5432/tcp")
	if err != nil {
		return fmt.Errorf("dbtest: %w", err)
	}
	c.hostPort = hostPort

	if err := waitForPostgresReadyErr(ctx, c.dsn("postgres", c.superuserPassword, "postgres")); err != nil {
		return err
	}
	if err := c.provisionRolesAndTemplate(ctx); err != nil {
		return err
	}
	if migrateFn != nil {
		mCfg := db.DefaultMigrateConfig()
		mCfg.DSN = config.NewSecret(c.roleDSN(RoleMigrator, c.templateDB))
		if err := migrateFn(ctx, mCfg); err != nil {
			return fmt.Errorf("dbtest: migrate template database %q: %w", c.templateDB, err)
		}
	}
	return c.terminateDatabaseBackends(ctx, c.templateDB)
}

func (c *TemplateCluster) provisionRolesAndTemplate(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, c.dsn("postgres", c.superuserPassword, "postgres"))
	if err != nil {
		return fmt.Errorf("dbtest: connect postgres superuser: %w", err)
	}
	if err := applyRoleDefinitions(ctx, conn, c.rolePasswords); err != nil {
		_ = conn.Close(ctx)
		return err
	}
	if err := createDBWithGrants(ctx, conn, c.templateDB, ""); err != nil {
		_ = conn.Close(ctx)
		return err
	}
	if err := conn.Close(ctx); err != nil {
		return fmt.Errorf("dbtest: close postgres bootstrap conn: %w", err)
	}
	return c.applyPublicSchemaGrants(ctx, c.templateDB)
}

func (c *TemplateCluster) applyPublicSchemaGrants(ctx context.Context, dbName string) error {
	conn, err := pgx.Connect(ctx, c.dsn("postgres", c.superuserPassword, dbName))
	if err != nil {
		return fmt.Errorf("dbtest: connect superuser to %q for schema grants: %w", dbName, err)
	}
	defer func() { _ = conn.Close(ctx) }()

	var usageRoles []string
	for _, role := range DefaultRoleSpecs() {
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

	templateName := ""
	if fromTemplate {
		templateName = c.templateDB
	}

	c.cloneMu.Lock()
	createErr := c.createDatabaseLocked(opCtx, dbName, templateName)
	c.cloneMu.Unlock()
	if createErr != nil {
		tb.Fatalf("dbtest: create database %s: %v", dbName, createErr)
	}

	if !fromTemplate {
		if err := c.applyPublicSchemaGrants(opCtx, dbName); err != nil {
			tb.Fatalf("dbtest: apply schema grants to %s: %v", dbName, err)
		}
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
		Migrator:  c.roleDSN(RoleMigrator, dbName),
		App:       c.roleDSN(RoleAppTenant, dbName),
		AdminRO:   c.roleDSN(RoleAdminRO, dbName),
		AdminRW:   c.roleDSN(RoleAdminRW, dbName),
		Worker:    c.roleDSN(RoleWorker, dbName),
		Superuser: c.dsn("postgres", c.superuserPassword, dbName),
	}
}

func (c *TemplateCluster) createDatabaseLocked(ctx context.Context, dbName, templateName string) error {
	conn, err := pgx.Connect(ctx, c.dsn("postgres", c.superuserPassword, "postgres"))
	if err != nil {
		return fmt.Errorf("connect superuser: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	return createDBWithGrants(ctx, conn, dbName, templateName)
}

func (c *TemplateCluster) dropDatabase(ctx context.Context, dbName string) error {
	if err := c.terminateDatabaseBackends(ctx, dbName); err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, c.dsn("postgres", c.superuserPassword, "postgres"))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()

	_, err = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize())
	return err
}

func (c *TemplateCluster) terminateDatabaseBackends(ctx context.Context, dbName string) error {
	conn, err := pgx.Connect(ctx, c.dsn("postgres", c.superuserPassword, "postgres"))
	if err != nil {
		return fmt.Errorf("dbtest: connect superuser to terminate backends on %q: %w", dbName, err)
	}
	defer func() { _ = conn.Close(ctx) }()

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

func (c *TemplateCluster) roleDSN(role, dbName string) string {
	return c.dsn(role, c.rolePasswords[role], dbName)
}

func (c *TemplateCluster) dsn(user, password, dbName string) string {
	return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", user, password, c.hostPort, dbName)
}

func generateClusterPasswords() (string, map[string]string, error) {
	superPW, err := randomHex(randomPasswordByteLen)
	if err != nil {
		return "", nil, fmt.Errorf("dbtest: generate superuser password: %w", err)
	}
	specs := DefaultRoleSpecs()
	rolePWs := make(map[string]string, len(specs))
	for _, spec := range specs {
		if !spec.Login {
			continue
		}
		pw, err := randomHex(randomPasswordByteLen)
		if err != nil {
			return "", nil, fmt.Errorf("dbtest: generate password for %s: %w", spec.Name, err)
		}
		rolePWs[spec.Name] = pw
	}
	return superPW, rolePWs, nil
}

func startFastPostgresContainer(ctx context.Context, image, superPW string) (string, error) {
	var stderr bytes.Buffer
	// PostgreSQL 18 declares VOLUME /var/lib/postgresql (with PGDATA=/var/lib/postgresql/18/docker);
	// backing it with a lazy-allocated tmpfs keeps ephemeral test clusters in RAM and avoids runner disk pressure.
	cmd := exec.CommandContext( //nolint:gosec // G204: fixed docker binary and validated test container flags.
		ctx,
		"docker", "run", "-d", "--rm",
		"--tmpfs", "/var/lib/postgresql:rw,noexec,nosuid,size=1g",
		"-e", "POSTGRES_PASSWORD="+superPW,
		"-p", "127.0.0.1::5432",
		image,
		"-c", "fsync=off",
		"-c", "synchronous_commit=off",
		"-c", "full_page_writes=off",
		"-c", "wal_level=minimal",
		"-c", "max_wal_senders=0",
		"-c", "max_wal_size=256MB",
		"-c", "max_connections="+defaultClusterMaxConns,
	)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("dbtest: docker run %s failed: %w\n%s", image, err, strings.TrimSpace(stderr.String()))
	}
	cid := strings.TrimSpace(string(out))
	if !dockertest.IsHexContainerID(cid) {
		return "", fmt.Errorf("dbtest: unexpected docker container ID %q", cid)
	}
	return cid, nil
}

func waitForPostgresReadyErr(ctx context.Context, superDSN string) error {
	deadline := time.Now().Add(postgresReadyTimeout)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, postgresPingTimeout)
		conn, connErr := pgx.Connect(pingCtx, superDSN)
		if connErr == nil {
			_ = conn.Close(pingCtx)
			cancel()
			return nil
		}
		cancel()
		if time.Now().After(deadline) {
			return fmt.Errorf("dbtest: postgres container did not become ready within %s: %w", postgresReadyTimeout, connErr)
		}
		timer := time.NewTimer(postgresPollInterval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("dbtest: context canceled waiting for postgres container: %w", ctx.Err())
		}
	}
}

func applyRoleDefinitions(ctx context.Context, conn *pgx.Conn, rolePasswords map[string]string) error {
	specs := DefaultRoleSpecs()
	for _, spec := range specs {
		sql := buildCreateRoleSQL(spec, rolePasswords[spec.Name])
		if _, err := conn.Exec(ctx, sql); err != nil {
			return fmt.Errorf("dbtest: create role %s: %w", spec.Name, err)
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

func buildCreateRoleSQL(spec RoleSpec, password string) string {
	var parts []string
	parts = append(parts, "CREATE ROLE", pgx.Identifier{spec.Name}.Sanitize())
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

func createDBWithGrants(ctx context.Context, conn *pgx.Conn, dbName, templateName string) error {
	createSQL := "CREATE DATABASE " + pgx.Identifier{dbName}.Sanitize()
	if templateName != "" {
		createSQL += " TEMPLATE " + pgx.Identifier{templateName}.Sanitize()
	}
	if _, err := conn.Exec(ctx, createSQL); err != nil {
		return fmt.Errorf("create database %q: %w", dbName, err)
	}
	for _, spec := range DefaultRoleSpecs() {
		if !spec.DatabaseCreate {
			continue
		}
		grantSQL := fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s", pgx.Identifier{dbName}.Sanitize(), pgx.Identifier{spec.Name}.Sanitize())
		if _, err := conn.Exec(ctx, grantSQL); err != nil {
			return fmt.Errorf("grant create on %q to %s: %w", dbName, spec.Name, err)
		}
	}
	return nil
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

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
