package dbtest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/internal/testenv"
)

// Standard PostgreSQL 18 runtime and migration role identifiers and test-infra environment variables.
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
	// PostgresDSNEnv names the external PostgreSQL 18 superuser DSN targeting the maintenance postgres database.
	PostgresDSNEnv = testenv.PostgresDSNEnv
	// AgentEventsPostgresDSNEnv names the external PostgreSQL 18 superuser DSN targeting the isolated events test cluster.
	AgentEventsPostgresDSNEnv = testenv.AgentEventsPostgresDSNEnv
	// PgBouncerAddrEnv names the optional PgBouncer transaction-pooler host:port fronting the test PG18 server.
	PgBouncerAddrEnv = testenv.PgBouncerAddrEnv
	// EmptyTemplateDBName is the shared empty template for the default role topology.
	EmptyTemplateDBName = "memoh_tpl_empty_v1"
)

const (
	defaultDevPGPort         = "15432"
	defaultDevEventsPGPort   = "15433"
	defaultPGPort            = "5432"
	devPGPortEnv             = "DEV_PG_PORT"
	devEventsPGPortEnv       = "DEV_EVENTS_PG_PORT"
	defaultTestRolePoolMax   = int32(4)
	adminPoolMaxConns        = int32(2)
	postgresMajorVersion     = 18
	postgresVersionDivisor   = 10000
	maxTemplateDBNameLen     = 50
	maxFingerprintNamespace  = 23
	randomDBSuffixByteLen    = 8
	stagingSuffixByteLen     = 4
	cloneRetryLimit          = 5
	cloneRetryDelay          = 50 * time.Millisecond
	postgresProbeTimeout     = 5 * time.Second
	clusterOpenTimeout       = 2 * time.Minute
	clusterCloseTimeout      = 30 * time.Second
	terminateWaitTimeout     = 5 * time.Second
	terminatePollInterval    = 10 * time.Millisecond
	databaseOperationTimeout = 15 * time.Second
	databaseCleanupOpTimeout = 15 * time.Second
	advisoryUnlockOpTimeout  = 5 * time.Second
	advisoryLockRolesKey     = "memoh:dbtest:roles:v1"
	advisoryLockTemplatePref = "memoh:dbtest:template:v1:"
	defaultPostgresName      = "postgres"
	migrationFingerprintSeed = "memoh:dbtest:migration-fingerprint:v1"
	roleDerivationTag        = "memoh-dbtest-role-v1"
)

var (
	rePGIdentifier         = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	verifiedPostgresCache  sync.Map
	verifiedPgBouncerCache sync.Map
)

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

// ClusterSpec configures a shared PostgreSQL 18 template database backed by DSNEnv (defaulting to MEMOH_TEST_POSTGRES_DSN).
type ClusterSpec struct {
	// DSNEnv optionally selects the environment variable supplying the external PostgreSQL 18 superuser DSN
	// (defaults to PostgresDSNEnv when empty).
	DSNEnv string
	// RoleSpecs optionally overrides DefaultRoleSpecs() when targeting a dedicated cluster with a distinct role topology.
	RoleSpecs []RoleSpec
	// TemplateKey names a content-addressed cross-process template database (typically built via MigrationFingerprint).
	// When empty and Migrate is nil, the role-specific empty template is reused; when empty and Migrate is non-nil,
	// an ephemeral template database is created and dropped on TemplateCluster.Close.
	TemplateKey string
	// Migrate optionally applies schema migrations once against the staging template database as role_migrator.
	Migrate func(ctx context.Context, cfg db.MigrateConfig) error
}

// TemplateCluster manages a pre-migrated template database on an external PostgreSQL 18 test instance
// for millisecond per-test database cloning with zero Docker subprocess calls.
type TemplateCluster struct {
	dsnEnv            string
	roleSpecs         []RoleSpec
	superUser         string
	superuserPassword string
	hostPort          string
	dsnQuery          url.Values
	templateDB        string
	emptyTemplateDB   string
	ephemeralTemplate bool
	rolePasswords     map[string]string
	adminPool         *pgxpool.Pool
	emptyReady        atomic.Bool
	closeOnce         sync.Once
	closeErr          error
}

// ManagedCluster coordinates lazy, process-wide TemplateCluster sharing across a TestMain lifecycle.
// Zero database connections are opened when a test run executes only unit tests or skips integration tests in -short mode.
type ManagedCluster struct {
	spec        ClusterSpec
	mu          sync.Mutex
	cluster     *TemplateCluster
	initErr     error
	initialized bool
}

type parsedPostgresDSN struct {
	raw      string
	user     string
	password string
	host     string
	port     string
	hostPort string
	database string
	query    url.Values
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

// AgentEventsRoleSpecs returns the migrator, system reader and worker for the dedicated events cluster.
func AgentEventsRoleSpecs() []RoleSpec {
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
		{
			Name:              RoleAppTenant,
			Login:             true,
			NoSuperuser:       true,
			NoBypassRLS:       true,
			NoCreateDB:        true,
			NoCreateRole:      true,
			SchemaPublicUsage: true,
		},
	}
}

// MigrationFingerprint computes a deterministic, PostgreSQL-safe template database name
// ("memoh_tpl_<namespace>_<16hex>", <= 50 chars so staging suffixes fit within PG's 63-byte identifier limit)
// over namespace, salt, DefaultRoleSpecs(), and all regular files inside fsys.
func MigrationFingerprint(namespace, salt string, fsys ...fs.FS) string {
	return MigrationFingerprintForRoles(namespace, salt, DefaultRoleSpecs(), fsys...)
}

// MigrationFingerprintForRoles computes a deterministic, PostgreSQL-safe template database name
// over namespace, salt, roleSpecs (falling back to DefaultRoleSpecs when empty), and all regular files inside fsys.
func MigrationFingerprintForRoles(namespace, salt string, roleSpecs []RoleSpec, fsys ...fs.FS) string {
	if len(roleSpecs) == 0 {
		roleSpecs = DefaultRoleSpecs()
	}
	cleanNS := sanitizeFingerprintNamespace(namespace)
	h := sha256.New()
	_, _ = h.Write([]byte(migrationFingerprintSeed + "\x00" + cleanNS + "\x00" + salt + "\x00"))
	writeRoleSpecsDigest(h, roleSpecs)
	for _, f := range fsys {
		if err := hashMigrationFS(h, f); err != nil {
			panic(fmt.Sprintf("dbtest: MigrationFingerprintForRoles(%q): %v", namespace, err))
		}
		_, _ = h.Write([]byte{0x01})
	}
	return "memoh_tpl_" + cleanNS + "_" + hex.EncodeToString(h.Sum(nil)[:8])
}

// RequirePostgres enforces the external PostgreSQL 18 environment contract (MEMOH_TEST_POSTGRES_DSN),
// skipping in -short mode or when unset unless MEMOH_REQUIRE_INTEGRATION=1, and failing closed
// whenever the DSN is set but invalid, unsafe, or unreachable.
func RequirePostgres(tb testing.TB) {
	tb.Helper()
	RequirePostgresForEnv(tb, PostgresDSNEnv, "")
}

// RequireAgentEventsPostgres enforces the external isolated events PostgreSQL 18 environment contract
// (MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN), skipping in -short mode or when unset unless MEMOH_REQUIRE_INTEGRATION=1.
func RequireAgentEventsPostgres(tb testing.TB) {
	tb.Helper()
	RequirePostgresForEnv(tb, AgentEventsPostgresDSNEnv, "")
}

// RequirePostgresWithEnv behaves like RequirePostgres and additionally honors forceEnvVar=1
// to fail instead of skipping when integration execution is required.
func RequirePostgresWithEnv(tb testing.TB, forceEnvVar string) {
	tb.Helper()
	RequirePostgresForEnv(tb, PostgresDSNEnv, forceEnvVar)
}

// RequirePostgresForEnv enforces the external PostgreSQL 18 environment contract for dsnEnv
// (defaulting to PostgresDSNEnv when blank) and optionally honors forceEnvVar=1.
func RequirePostgresForEnv(tb testing.TB, dsnEnv, forceEnvVar string) {
	tb.Helper()
	resolvedEnv := strings.TrimSpace(dsnEnv)
	if resolvedEnv == "" {
		resolvedEnv = PostgresDSNEnv
	}
	testenv.Gate(tb, "postgres", resolvedEnv, forceEnvVar, func(raw string) error {
		return verifyExternalPostgresDSNForEnv(resolvedEnv, raw)
	})
}

// RequirePgBouncer enforces the external PgBouncer transaction-pooler contract (MEMOH_TEST_PGBOUNCER_ADDR)
// and returns the verified loopback host:port endpoint.
func RequirePgBouncer(tb testing.TB) string {
	tb.Helper()
	return RequirePgBouncerWithEnv(tb, "")
}

// RequirePgBouncerWithEnv behaves like RequirePgBouncer and additionally honors forceEnvVar=1.
func RequirePgBouncerWithEnv(tb testing.TB, forceEnvVar string) string {
	tb.Helper()
	return testenv.Gate(tb, "pgbouncer", PgBouncerAddrEnv, forceEnvVar, verifyExternalPgBouncerAddr)
}

// OpenTemplateCluster connects to spec.DSNEnv (defaulting to MEMOH_TEST_POSTGRES_DSN), enforces the 4-layer
// dev-DB clobber guard, idempotently provisions spec.RoleSpecs (defaulting to DefaultRoleSpecs()) with
// deterministic cross-process passwords, and ensures the requested template database is atomically migrated
// and sealed for concurrent cloning.
func OpenTemplateCluster(ctx context.Context, spec ClusterSpec) (*TemplateCluster, error) {
	dsnEnv := spec.resolvedDSNEnv()
	rawDSN := strings.TrimSpace(os.Getenv(dsnEnv))
	if rawDSN == "" {
		return nil, fmt.Errorf("dbtest: %s is not set", dsnEnv)
	}
	parsed, err := validateAndProbeExternalPostgresDSN(ctx, dsnEnv, rawDSN)
	if err != nil {
		return nil, err
	}
	emptyTemplateDB := spec.emptyTemplateName()
	templateDB, ephemeral, err := resolveTemplateName(spec, emptyTemplateDB)
	if err != nil {
		return nil, err
	}
	adminPool, err := openMaintenancePool(ctx, parsed.raw)
	if err != nil {
		return nil, err
	}
	roleSpecs := spec.resolvedRoleSpecs()
	cluster := &TemplateCluster{
		dsnEnv:            dsnEnv,
		roleSpecs:         roleSpecs,
		superUser:         parsed.user,
		superuserPassword: parsed.password,
		hostPort:          parsed.hostPort,
		dsnQuery:          parsed.query,
		templateDB:        templateDB,
		emptyTemplateDB:   emptyTemplateDB,
		ephemeralTemplate: ephemeral,
		rolePasswords:     deriveRolePasswords(parsed.password, roleSpecs),
		adminPool:         adminPool,
	}
	if err := cluster.bootstrap(ctx, spec.Migrate); err != nil {
		_ = cluster.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return cluster, nil
}

// OpenCluster connects a TemplateCluster with a bounded timeout and registers tb.Cleanup to close it.
// Callers should gate integration tests with RequirePostgres or RequirePostgresWithEnv beforehand.
func OpenCluster(tb testing.TB, spec ClusterSpec) *TemplateCluster {
	tb.Helper()

	openCtx, cancel := context.WithTimeout(tb.Context(), clusterOpenTimeout)
	defer cancel()

	cluster, err := OpenTemplateCluster(openCtx, spec)
	if err != nil {
		tb.Fatalf("dbtest: open postgres cluster: %v", err)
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

// NewManagedCluster constructs a lazy process-wide ManagedCluster configured by spec without opening connections.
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

// NewDatabase clones the pre-migrated template database into a fresh isolated database, grants CREATE ON DATABASE
// to role_migrator, and registers tb.Cleanup to drop the cloned database with FORCE.
func (c *TemplateCluster) NewDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return c.createIsolatedDatabase(tb, true)
}

// NewEmptyDatabase clones the shared pre-granted empty template database into a fresh unmigrated database
// and registers tb.Cleanup to drop it with FORCE.
func (c *TemplateCluster) NewEmptyDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return c.createIsolatedDatabase(tb, false)
}

// Close releases the maintenance pool and drops any ephemeral ad-hoc template database. Safe to call multiple times.
func (c *TemplateCluster) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), clusterCloseTimeout)
		defer cancel()
		if c.ephemeralTemplate && c.templateDB != "" && c.adminPool != nil {
			if err := c.dropDatabase(cleanCtx, c.templateDB); err != nil {
				c.closeErr = fmt.Errorf("dbtest: drop ephemeral template %q: %w", c.templateDB, err)
			}
		}
		if c.adminPool != nil {
			c.adminPool.Close()
		}
	})
	return c.closeErr
}

// RunMain parses test flags, executes m, and closes all provided ManagedClusters in reverse order
// before returning the exit code.
func RunMain(m *testing.M, clusters ...*ManagedCluster) int {
	if !flag.Parsed() {
		flag.Parse()
	}
	defer func() {
		for _, mc := range slices.Backward(clusters) {
			if err := mc.Close(); err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "dbtest: close managed postgres cluster: %v\n", err)
			}
		}
	}()
	return m.Run()
}

func (s ClusterSpec) resolvedDSNEnv() string {
	if trimmed := strings.TrimSpace(s.DSNEnv); trimmed != "" {
		return trimmed
	}
	return PostgresDSNEnv
}

func (s ClusterSpec) resolvedRoleSpecs() []RoleSpec {
	if len(s.RoleSpecs) > 0 {
		return slices.Clone(s.RoleSpecs)
	}
	return DefaultRoleSpecs()
}

// RunMain parses test flags, executes m, and closes any lazily opened cluster before returning the exit code.
func (mc *ManagedCluster) RunMain(m *testing.M) int {
	return RunMain(m, mc)
}

// Acquire gates execution with RequirePostgresForEnv using mc's configured DSNEnv and returns the shared
// TemplateCluster, opening it lazily on first use.
func (mc *ManagedCluster) Acquire(tb testing.TB) *TemplateCluster {
	tb.Helper()
	if mc == nil {
		tb.Fatal("dbtest: ManagedCluster must not be nil")
	}
	RequirePostgresForEnv(tb, mc.spec.resolvedDSNEnv(), "")

	mc.mu.Lock()
	if !mc.initialized {
		openCtx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), clusterOpenTimeout)
		mc.cluster, mc.initErr = OpenTemplateCluster(openCtx, mc.spec)
		cancel()
		mc.initialized = true
	}
	cluster, err := mc.cluster, mc.initErr
	mc.mu.Unlock()

	if err != nil {
		tb.Fatalf("dbtest: open managed postgres cluster: %v", err)
	}
	return cluster
}

// NewDatabase acquires the shared cluster and clones an isolated pre-migrated database for tb.
func (mc *ManagedCluster) NewDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return mc.Acquire(tb).NewDatabase(tb)
}

// NewEmptyDatabase acquires the shared cluster and clones an isolated unmigrated database for tb.
func (mc *ManagedCluster) NewEmptyDatabase(tb testing.TB) *TestDatabase {
	tb.Helper()
	return mc.Acquire(tb).NewEmptyDatabase(tb)
}

// Close releases any lazily opened maintenance pool and ephemeral template. Safe to call multiple times.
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

func verifyExternalPostgresDSNForEnv(dsnEnv, rawDSN string) error {
	ctx, cancel := context.WithTimeout(context.Background(), postgresProbeTimeout)
	defer cancel()
	_, err := validateAndProbeExternalPostgresDSN(ctx, dsnEnv, rawDSN)
	return err
}

func validateAndProbeExternalPostgresDSN(ctx context.Context, dsnEnv, rawDSN string) (parsedPostgresDSN, error) {
	parsed, err := parseAndValidateExternalPostgresDSN(dsnEnv, rawDSN)
	if err != nil {
		return parsedPostgresDSN{}, err
	}
	if _, ok := verifiedPostgresCache.Load(parsed.raw); ok {
		return parsed, nil
	}
	if err := probeExternalPostgresServer(ctx, dsnEnv, parsed.raw); err != nil {
		return parsedPostgresDSN{}, err
	}
	verifiedPostgresCache.Store(parsed.raw, struct{}{})
	return parsed, nil
}

func parseAndValidateExternalPostgresDSN(dsnEnv, rawDSN string) (parsedPostgresDSN, error) {
	u, err := url.Parse(strings.TrimSpace(rawDSN))
	if err != nil {
		return parsedPostgresDSN{}, fmt.Errorf("dbtest: parse %s: %w", dsnEnv, err)
	}
	if u.Scheme != defaultPostgresName && u.Scheme != "postgresql" {
		return parsedPostgresDSN{}, fmt.Errorf("dbtest: %s scheme %q must be postgres or postgresql", dsnEnv, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return parsedPostgresDSN{}, fmt.Errorf("dbtest: %s must specify a host", dsnEnv)
	}
	if os.Getenv(testenv.AllowRemotePostgresEnv) != "1" && !testenv.IsLoopbackHost(host) {
		return parsedPostgresDSN{}, fmt.Errorf("dbtest: refusing non-loopback postgres host %q (set %s=1 to override)", host, testenv.AllowRemotePostgresEnv)
	}
	port := u.Port()
	if port == "" {
		port = defaultPGPort
	}
	if err := rejectDevPGPort(dsnEnv, port); err != nil {
		return parsedPostgresDSN{}, err
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if dbName != "" && dbName != defaultPostgresName {
		return parsedPostgresDSN{}, fmt.Errorf("dbtest: %s must target maintenance database \"postgres\" (or empty), got %q", dsnEnv, dbName)
	}
	if dbName == "" {
		u.Path = "/" + defaultPostgresName
	}
	if u.User == nil || u.User.Username() == "" {
		return parsedPostgresDSN{}, fmt.Errorf("dbtest: %s must include a superuser username", dsnEnv)
	}
	pw, _ := u.User.Password()
	q := u.Query()
	if q.Get("sslmode") == "" {
		q.Set("sslmode", "disable")
	}
	u.RawQuery = q.Encode()
	return parsedPostgresDSN{
		raw:      u.String(),
		user:     u.User.Username(),
		password: pw,
		host:     host,
		port:     port,
		hostPort: net.JoinHostPort(host, port),
		database: defaultPostgresName,
		query:    q,
	}, nil
}

func rejectDevPGPort(dsnEnv, port string) error {
	if port == defaultDevPGPort || port == defaultDevEventsPGPort {
		return fmt.Errorf("dbtest: refusing dev PostgreSQL port %s; point %s at dedicated test infrastructure", port, dsnEnv)
	}
	if devPort := strings.TrimSpace(os.Getenv(devPGPortEnv)); devPort != "" && port == devPort {
		return fmt.Errorf("dbtest: refusing %s=%s; point %s at dedicated test infrastructure", devPGPortEnv, devPort, dsnEnv)
	}
	if devEventsPort := strings.TrimSpace(os.Getenv(devEventsPGPortEnv)); devEventsPort != "" && port == devEventsPort {
		return fmt.Errorf("dbtest: refusing %s=%s; point %s at dedicated test infrastructure", devEventsPGPortEnv, devEventsPort, dsnEnv)
	}
	return nil
}

func probeExternalPostgresServer(ctx context.Context, dsnEnv, rawDSN string) error {
	probeCtx, cancel := context.WithTimeout(ctx, postgresProbeTimeout)
	defer cancel()

	conn, err := pgx.Connect(probeCtx, rawDSN)
	if err != nil {
		return fmt.Errorf("dbtest: connect %s: %w", dsnEnv, err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), advisoryUnlockOpTimeout)
		defer closeCancel()
		_ = conn.Close(closeCtx)
	}()

	var (
		version  int
		hasDevDB bool
	)
	const probeSQL = `SELECT current_setting('server_version_num')::int, EXISTS (SELECT 1 FROM pg_database WHERE datname IN ('memoh', 'memoh_agent_events'))`
	if scanErr := conn.QueryRow(probeCtx, probeSQL).Scan(&version, &hasDevDB); scanErr != nil {
		return fmt.Errorf("dbtest: probe external PostgreSQL server: %w", scanErr)
	}
	if version/postgresVersionDivisor != postgresMajorVersion {
		return fmt.Errorf("dbtest: expected PostgreSQL %d server, got server_version_num=%d", postgresMajorVersion, version)
	}
	if hasDevDB {
		return errors.New(`dbtest: refusing to run destructive tests against a PostgreSQL instance containing database "memoh" or "memoh_agent_events"; start dedicated test infra via 'mise run test:infra:up'`)
	}
	return nil
}

func verifyExternalPgBouncerAddr(rawAddr string) error {
	host, port, err := parseAndValidatePgBouncerAddr(rawAddr)
	if err != nil {
		return err
	}
	hostPort := net.JoinHostPort(host, port)
	if _, ok := verifiedPgBouncerCache.Load(hostPort); ok {
		return nil
	}
	var dialer net.Dialer
	dialCtx, cancel := context.WithTimeout(context.Background(), postgresProbeTimeout)
	defer cancel()
	conn, dialErr := dialer.DialContext(dialCtx, "tcp", hostPort)
	if dialErr != nil {
		return fmt.Errorf("dbtest: dial %s (%s): %w", PgBouncerAddrEnv, hostPort, dialErr)
	}
	_ = conn.Close()
	verifiedPgBouncerCache.Store(hostPort, struct{}{})
	return nil
}

func parseAndValidatePgBouncerAddr(rawAddr string) (string, string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(rawAddr))
	if err != nil || host == "" || port == "" {
		return "", "", fmt.Errorf("dbtest: invalid %s %q (expected host:port)", PgBouncerAddrEnv, rawAddr)
	}
	if os.Getenv(testenv.AllowRemotePostgresEnv) != "1" && !testenv.IsLoopbackHost(host) {
		return "", "", fmt.Errorf("dbtest: refusing non-loopback pgbouncer host %q (set %s=1 to override)", host, testenv.AllowRemotePostgresEnv)
	}
	if err := rejectDevPGPort(PgBouncerAddrEnv, port); err != nil {
		return "", "", err
	}
	return host, port, nil
}

func sanitizeFingerprintNamespace(ns string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(ns)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= maxFingerprintNamespace {
			break
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

func writeRoleSpecsDigest(h interface{ Write([]byte) (int, error) }, specs []RoleSpec) {
	for _, spec := range specs {
		_, _ = fmt.Fprintf(h, "role:%s:%t:%t:%t:%t:%t:%t:%t:%t\x00",
			spec.Name, spec.Login, spec.NoSuperuser, spec.NoBypassRLS,
			spec.NoCreateDB, spec.NoCreateRole, spec.DatabaseCreate,
			spec.SchemaPublicAll, spec.SchemaPublicUsage,
		)
		for _, g := range spec.GrantMemberships {
			_, _ = fmt.Fprintf(h, "grant:%s:%t\x00", g.Role, g.InheritFalse)
		}
	}
}

func hashMigrationFS(h interface{ Write([]byte) (int, error) }, fsys fs.FS) error {
	if fsys == nil {
		_, _ = h.Write([]byte("<nil>\x00"))
		return nil
	}
	var paths []string
	if err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			paths = append(paths, p)
		}
		return nil
	}); err != nil {
		return err
	}
	slices.Sort(paths)
	for _, p := range paths {
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return fmt.Errorf("read %q: %w", p, err)
		}
		_, _ = h.Write([]byte(p + "\x00" + strconv.Itoa(len(data)) + "\x00"))
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return nil
}

func (s ClusterSpec) emptyTemplateName() string {
	if len(s.RoleSpecs) == 0 {
		return EmptyTemplateDBName
	}
	// Schema grants are cloned with the database, even without migrations.
	return MigrationFingerprintForRoles("empty", "", s.RoleSpecs)
}

func resolveTemplateName(spec ClusterSpec, emptyTemplateDB string) (string, bool, error) {
	trimmed := strings.TrimSpace(spec.TemplateKey)
	if trimmed != "" {
		if !rePGIdentifier.MatchString(trimmed) || len(trimmed) > maxTemplateDBNameLen {
			return "", false, fmt.Errorf("dbtest: invalid template key %q (must match %s and be <= %d chars)", trimmed, rePGIdentifier.String(), maxTemplateDBNameLen)
		}
		return trimmed, false, nil
	}
	if spec.Migrate == nil {
		return emptyTemplateDB, false, nil
	}
	suffix, randErr := randomHex(randomDBSuffixByteLen)
	if randErr != nil {
		return "", false, fmt.Errorf("dbtest: generate ephemeral template suffix: %w", randErr)
	}
	return "memoh_tpl_ephem_" + suffix, true, nil
}
