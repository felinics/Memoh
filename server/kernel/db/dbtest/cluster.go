package dbtest

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/internal/dockertest"
)

// Standard PostgreSQL 18 runtime and migration role identifiers.
const (
	// RoleMigrator owns schema DDL migrations and never bypasses RLS.
	RoleMigrator = "role_migrator"
	// RoleAppTenant is the customer-plane runtime role subject to tenant RLS policies.
	RoleAppTenant = "role_app_tenant"
	// RoleAdminRO is the staff read-only runtime role.
	RoleAdminRO = "role_admin_ro"
	// RoleAdminRW is the staff read-write runtime role.
	RoleAdminRW = "role_admin_rw"
	// RoleSystemRO is the NOLOGIN system reader role granted to role_worker with INHERIT FALSE.
	RoleSystemRO = "role_system_ro"
	// RoleWorker is the background worker runtime role that assumes role_system_ro via SET LOCAL ROLE.
	RoleWorker = "role_worker"
)

const (
	defaultPostgresImage     = "postgres:18-alpine"
	defaultTemplateDBName    = "template_db"
	defaultRequireIntEnv     = "REQUIRE_INTEGRATION"
	defaultClusterMaxConns   = "300"
	defaultTestRolePoolMax   = int32(4)
	postgresMajorVersion     = 18
	postgresVersionDivisor   = 10000
	randomPasswordByteLen    = 16
	randomDBSuffixByteLen    = 8
	postgresReadyTimeout     = 30 * time.Second
	postgresPingTimeout      = 1500 * time.Millisecond
	postgresPollInterval     = 200 * time.Millisecond
	dockerCleanupTimeout     = 15 * time.Second
	clusterStartTimeout      = 2 * time.Minute
	clusterCloseTimeout      = 30 * time.Second
	terminateWaitTimeout     = 5 * time.Second
	terminatePollInterval    = 10 * time.Millisecond
	databaseOperationTimeout = 15 * time.Second
	databaseCleanupOpTimeout = 15 * time.Second
)

var rePGIdentifier = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// RoleMembershipGrant describes a PostgreSQL GRANT <Role> TO <grantee> membership clause.
type RoleMembershipGrant struct {
	// Role is the parent role granted to the member role.
	Role string
	// InheritFalse enforces WITH INHERIT FALSE on the role grant.
	InheritFalse bool
}

// RoleSpec declares a PostgreSQL role, its least-privilege attributes, memberships, and grants.
type RoleSpec struct {
	// Name is the PostgreSQL role identifier.
	Name string
	// Login indicates whether the role is created with LOGIN (true) or NOLOGIN (false).
	Login bool
	// NoSuperuser enforces NOSUPERUSER on the role.
	NoSuperuser bool
	// NoBypassRLS enforces NOBYPASSRLS on the role so Row-Level Security policies always apply.
	NoBypassRLS bool
	// NoCreateDB enforces NOCREATEDB on the role.
	NoCreateDB bool
	// NoCreateRole enforces NOCREATEROLE on the role.
	NoCreateRole bool
	// GrantMemberships lists role memberships granted to this role.
	GrantMemberships []RoleMembershipGrant
	// DatabaseCreate grants CREATE ON DATABASE on the target database to this role.
	DatabaseCreate bool
	// SchemaPublicAll grants ALL ON SCHEMA public on the target database to this role.
	SchemaPublicAll bool
	// SchemaPublicUsage grants USAGE ON SCHEMA public on the target database to this role.
	SchemaPublicUsage bool
}

// ClusterSpec configures a shared ephemeral PostgreSQL 18 template container.
type ClusterSpec struct {
	// Image overrides the PostgreSQL Docker image (defaults to postgres:18-alpine).
	Image string
	// TemplateDBName overrides the migrated template database name (defaults to template_db).
	TemplateDBName string
	// Migrate optionally applies schema migrations once against the template database as role_migrator.
	Migrate func(ctx context.Context, cfg db.MigrateConfig) error
}

// TemplateCluster owns a single ephemeral PostgreSQL 18 container with a pre-migrated template database
// for millisecond per-test database cloning.
type TemplateCluster struct {
	containerID       string
	hostPort          string
	superuserPassword string
	templateDB        string
	rolePasswords     map[string]string
	cloneMu           sync.Mutex
	closeOnce         sync.Once
	closeErr          error
}

// ManagedCluster coordinates lazy, process-wide TemplateCluster sharing across a TestMain lifecycle.
// Zero Docker containers are started when a test run executes only unit tests or skips integration tests in -short mode.
type ManagedCluster struct {
	spec        ClusterSpec
	mu          sync.Mutex
	cluster     *TemplateCluster
	initErr     error
	initialized bool
}

// DockerAvailable reports whether the local Docker daemon is reachable for launching test containers.
func DockerAvailable() bool {
	return dockertest.Available()
}

// DefaultRoleSpecs returns the canonical declarative 6-role PostgreSQL 18 topology
// enforcing NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE across all roles.
func DefaultRoleSpecs() []RoleSpec {
	return []RoleSpec{
		{
			Name:            RoleMigrator,
			Login:           true,
			NoSuperuser:     true,
			NoBypassRLS:     true,
			NoCreateDB:      true,
			NoCreateRole:    true,
			DatabaseCreate:  true,
			SchemaPublicAll: true,
		},
		{
			Name:              RoleAppTenant,
			Login:             true,
			NoSuperuser:       true,
			NoBypassRLS:       true,
			NoCreateDB:        true,
			NoCreateRole:      true,
			SchemaPublicUsage: true,
		},
		{
			Name:              RoleAdminRO,
			Login:             true,
			NoSuperuser:       true,
			NoBypassRLS:       true,
			NoCreateDB:        true,
			NoCreateRole:      true,
			SchemaPublicUsage: true,
		},
		{
			Name:              RoleAdminRW,
			Login:             true,
			NoSuperuser:       true,
			NoBypassRLS:       true,
			NoCreateDB:        true,
			NoCreateRole:      true,
			SchemaPublicUsage: true,
		},
		{
			Name:              RoleSystemRO,
			Login:             false,
			NoSuperuser:       true,
			NoBypassRLS:       true,
			NoCreateDB:        true,
			NoCreateRole:      true,
			SchemaPublicUsage: true,
		},
		{
			Name:         RoleWorker,
			Login:        true,
			NoSuperuser:  true,
			NoBypassRLS:  true,
			NoCreateDB:   true,
			NoCreateRole: true,
			GrantMemberships: []RoleMembershipGrant{
				{Role: RoleSystemRO, InheritFalse: true},
			},
			SchemaPublicUsage: true,
		},
	}
}

// RequirePostgres skips the current test in -short mode unless REQUIRE_INTEGRATION=1 is set,
// and verifies that the local Docker daemon is reachable.
func RequirePostgres(tb testing.TB) {
	tb.Helper()
	RequirePostgresWithEnv(tb, "")
}

// RequirePostgresWithEnv behaves like RequirePostgres and additionally honors forceEnvVar=1
// to fail instead of skipping when integration execution is required.
func RequirePostgresWithEnv(tb testing.TB, forceEnvVar string) {
	tb.Helper()
	forced := os.Getenv(defaultRequireIntEnv) == "1" || (forceEnvVar != "" && os.Getenv(forceEnvVar) == "1")
	if testing.Short() && !forced {
		tb.Skip("skipping postgres integration test in -short mode")
	}
	if !DockerAvailable() {
		if forced {
			tb.Fatal("docker daemon is not reachable while postgres integration tests are required")
		}
		tb.Skip("docker daemon is not reachable")
	}
}

// StartTemplatePostgres launches one disposable PostgreSQL 18 container with fsync/synchronous_commit disabled,
// creates the canonical 6-role topology with random per-process passwords, prepares and optionally migrates
// a template database once, and terminates template sessions so NewDatabase can clone it cleanly.
func StartTemplatePostgres(ctx context.Context, spec ClusterSpec) (*TemplateCluster, error) {
	image := strings.TrimSpace(spec.Image)
	if image == "" {
		image = defaultPostgresImage
	}
	templateDB := strings.TrimSpace(spec.TemplateDBName)
	if templateDB == "" {
		templateDB = defaultTemplateDBName
	}
	if !rePGIdentifier.MatchString(templateDB) {
		return nil, fmt.Errorf("dbtest: invalid template database name %q", templateDB)
	}

	superPW, rolePWs, err := generateClusterPasswords()
	if err != nil {
		return nil, err
	}
	cid, err := startFastPostgresContainer(ctx, image, superPW)
	if err != nil {
		return nil, err
	}
	cluster := &TemplateCluster{
		containerID:       cid,
		superuserPassword: superPW,
		templateDB:        templateDB,
		rolePasswords:     rolePWs,
	}
	if err := cluster.bootstrap(ctx, spec.Migrate); err != nil {
		_ = cluster.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return cluster, nil
}

// StartCluster launches an ephemeral TemplateCluster with a bounded startup timeout and registers
// tb.Cleanup to close it with context.WithoutCancel(tb.Context()).
// Callers should gate integration tests with RequirePostgres or RequirePostgresWithEnv beforehand.
func StartCluster(tb testing.TB, spec ClusterSpec) *TemplateCluster {
	tb.Helper()

	startCtx, cancel := context.WithTimeout(tb.Context(), clusterStartTimeout)
	defer cancel()

	cluster, err := StartTemplatePostgres(startCtx, spec)
	if err != nil {
		tb.Fatalf("dbtest: start postgres cluster: %v", err)
	}
	tb.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(tb.Context()), clusterCloseTimeout)
		defer closeCancel()
		if closeErr := cluster.Close(closeCtx); closeErr != nil {
			tb.Errorf("dbtest: close postgres cluster: %v", closeErr)
		}
	})
	return cluster
}

// NewManagedCluster constructs a lazy process-wide ManagedCluster configured by spec without starting Docker.
func NewManagedCluster(spec ClusterSpec) *ManagedCluster {
	return &ManagedCluster{spec: spec}
}

// AssertSQLState asserts that err wraps a *pgconn.PgError whose SQLSTATE code equals wantSQLState.
func AssertSQLState(tb testing.TB, err error, wantSQLState string) {
	tb.Helper()
	if err == nil {
		tb.Fatalf("expected PostgreSQL SQLSTATE %s, got nil error", wantSQLState)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		tb.Fatalf("expected *pgconn.PgError with SQLSTATE %s, got %T (%v)", wantSQLState, err, err)
	}
	if pgErr.Code != wantSQLState {
		tb.Fatalf("PostgreSQL SQLSTATE = %s (%s), want %s", pgErr.Code, pgErr.Message, wantSQLState)
	}
}

// HostPort returns the loopback host:port endpoint of the backing PostgreSQL container.
func (c *TemplateCluster) HostPort() string {
	return c.hostPort
}

// TemplateDBName returns the name of the pre-migrated template database.
func (c *TemplateCluster) TemplateDBName() string {
	return c.templateDB
}

// RolePassword returns the generated per-process password for role, or empty string for NOLOGIN roles.
func (c *TemplateCluster) RolePassword(role string) string {
	return c.rolePasswords[role]
}

// NewDatabase clones the pre-migrated template database into a fresh isolated database, grants CREATE ON DATABASE
// to role_migrator, and registers tb.Cleanup to terminate active backends and drop the cloned database.
func (c *TemplateCluster) NewDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return c.createIsolatedDatabase(tb, true)
}

// NewEmptyDatabase creates a fresh unmigrated database with the canonical 6-role database and public-schema grants
// and registers tb.Cleanup to terminate active backends and drop it.
func (c *TemplateCluster) NewEmptyDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return c.createIsolatedDatabase(tb, false)
}

// Close force-removes the backing PostgreSQL container. Safe to call multiple times.
func (c *TemplateCluster) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dockerCleanupTimeout)
		defer cancel()
		out, err := exec.CommandContext(cleanCtx, "docker", "rm", "-f", c.containerID).CombinedOutput() //nolint:gosec // G204: validated hex container ID from docker run.
		if err != nil {
			c.closeErr = fmt.Errorf("dbtest: remove postgres container %s: %w (%s)", c.containerID, err, strings.TrimSpace(string(out)))
		}
	})
	return c.closeErr
}

// RunMain parses test flags, executes m, and closes any lazily started cluster before returning the exit code.
// Zero containers are launched if tests never call Acquire, NewDatabase, or NewEmptyDatabase.
func (mc *ManagedCluster) RunMain(m *testing.M) int {
	if !flag.Parsed() {
		flag.Parse()
	}
	defer func() {
		if err := mc.Close(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "dbtest: close managed postgres cluster: %v\n", err)
		}
	}()
	return m.Run()
}

// Acquire returns the shared TemplateCluster, starting it lazily on first use with a bounded timeout.
// Callers should gate integration tests with RequirePostgres or RequirePostgresWithEnv beforehand.
func (mc *ManagedCluster) Acquire(tb testing.TB) *TemplateCluster {
	tb.Helper()
	if mc == nil {
		tb.Fatal("dbtest: ManagedCluster must not be nil")
	}

	mc.mu.Lock()
	if !mc.initialized {
		startCtx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), clusterStartTimeout)
		mc.cluster, mc.initErr = StartTemplatePostgres(startCtx, mc.spec)
		cancel()
		mc.initialized = true
	}
	cluster, err := mc.cluster, mc.initErr
	mc.mu.Unlock()

	if err != nil {
		tb.Fatalf("dbtest: start managed postgres cluster: %v", err)
	}
	return cluster
}

// NewDatabase acquires the shared cluster and clones an isolated pre-migrated database for tb.
func (mc *ManagedCluster) NewDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return mc.Acquire(tb).NewDatabase(tb)
}

// NewEmptyDatabase acquires the shared cluster and creates an isolated unmigrated database for tb.
func (mc *ManagedCluster) NewEmptyDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return mc.Acquire(tb).NewEmptyDatabase(tb)
}

// Close tears down any lazily started PostgreSQL container. Safe to call multiple times or when never started.
func (mc *ManagedCluster) Close() error {
	if mc == nil {
		return nil
	}
	mc.mu.Lock()
	cluster := mc.cluster
	mc.cluster = nil
	mc.initErr = nil
	mc.initialized = false
	mc.mu.Unlock()

	if cluster == nil {
		return nil
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), clusterCloseTimeout)
	defer cancel()
	return cluster.Close(closeCtx)
}
