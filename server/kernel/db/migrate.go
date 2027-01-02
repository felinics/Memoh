package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/felinics/memoh/v2/server/kernel/config"
)

const (
	defaultMigrateConnectTimeout   = 10 * time.Second
	defaultMigrateLockTimeout      = 15 * time.Second
	defaultMigrateStatementTimeout = 5 * time.Minute

	pgParamLockTimeout      = "lock_timeout"
	pgParamStatementTimeout = "statement_timeout"
)

// MigrateConfig configures schema migration credentials and DDL timeouts isolated from runtime pools.
type MigrateConfig struct {
	// DSN is the PostgreSQL connection string used by the schema migrator.
	DSN config.Secret `json:"dsn"`
	// ConnectTimeout bounds initial TCP/TLS connection establishment for migrations.
	ConnectTimeout time.Duration `json:"connect_timeout"`
	// LockTimeout bounds how long DDL migration statements wait for table locks.
	LockTimeout time.Duration `json:"lock_timeout"`
	// StatementTimeout bounds maximum execution time for a single migration statement.
	StatementTimeout time.Duration `json:"statement_timeout"`
	// TLSAllowTLS12 relaxes minimum TLS version from TLS 1.3 to TLS 1.2 for legacy PostgreSQL servers when TLS is negotiated.
	TLSAllowTLS12 bool `json:"tls_allow_tls12,omitzero"`
}

// DefaultMigrateConfig returns safe connection, lock, and statement timeouts for DDL migrations.
func DefaultMigrateConfig() MigrateConfig {
	return MigrateConfig{
		ConnectTimeout:   defaultMigrateConnectTimeout,
		LockTimeout:      defaultMigrateLockTimeout,
		StatementTimeout: defaultMigrateStatementTimeout,
	}
}

// MigrateUp runs standard goose UTC-timestamp SQL migrations from the root of migrationsFS
// with out-of-order support using the default public.goose_db_version history table.
func MigrateUp(ctx context.Context, cfg MigrateConfig, migrationsFS fs.FS) error {
	if migrationsFS == nil {
		return errors.New("db: migrations fs is required")
	}
	connCfg, err := buildMigrateConnConfig(cfg)
	if err != nil {
		return err
	}

	sqlDB := stdlib.OpenDB(*connCfg)
	sqlDB.SetMaxOpenConns(1)
	defer func() { _ = sqlDB.Close() }()

	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("db: create postgres session locker: %w", err)
	}

	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		sqlDB,
		migrationsFS,
		goose.WithAllowOutofOrder(true),
		goose.WithSessionLocker(locker),
	)
	if err != nil {
		return fmt.Errorf("db: create goose provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("db: goose up: %w", err)
	}
	return nil
}

// RequiredMigrationVersions collects the sorted positive Goose SQL migration version IDs embedded
// at the root of migrationsFS. Startup preflight uses the complete set (never MAX(version_id))
// because MigrateUp runs with goose.WithAllowOutofOrder(true).
func RequiredMigrationVersions(migrationsFS fs.FS) ([]int64, error) {
	if migrationsFS == nil {
		return nil, errors.New("db: migrations fs is required")
	}
	entries, err := fs.ReadDir(migrationsFS, ".")
	if err != nil {
		return nil, fmt.Errorf("db: list migration files: %w", err)
	}
	seen := make(map[int64]struct{}, len(entries))
	versions := make([]int64, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok || prefix == "" {
			return nil, fmt.Errorf("db: invalid migration filename %q", entry.Name())
		}
		version, parseErr := strconv.ParseInt(prefix, 10, 64)
		if parseErr != nil || version <= 0 {
			return nil, fmt.Errorf("db: invalid migration version in %q", entry.Name())
		}
		if _, dup := seen[version]; dup {
			return nil, fmt.Errorf("db: duplicate migration version %d", version)
		}
		seen[version] = struct{}{}
		versions = append(versions, version)
	}
	if len(versions) == 0 {
		return nil, errors.New("db: no sql migration files found")
	}
	slices.Sort(versions)
	return versions, nil
}

// GrantGooseVersionReadOnly grants column-level SELECT (id, version_id, is_applied) on
// public.goose_db_version to roleName using migrator credentials so standalone workers can
// verify applied migration versions at startup without holding migrator privileges.
func GrantGooseVersionReadOnly(ctx context.Context, cfg MigrateConfig, roleName string) error {
	trimmedRole := strings.TrimSpace(roleName)
	if trimmedRole == "" {
		return errors.New("db: role name is required for goose metadata grant")
	}
	conn, err := connectMigratePreflight(ctx, cfg)
	if err != nil {
		return fmt.Errorf("db: connect migrator for goose metadata grant: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	return grantGooseVersionReadOnlyConn(ctx, conn, trimmedRole)
}

func grantGooseVersionReadOnlyConn(ctx context.Context, conn *pgx.Conn, roleName string) error {
	var canGrant bool
	if err := conn.QueryRow(ctx, `
		SELECT to_regclass('public.goose_db_version') IS NOT NULL
		   AND EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)
	`, roleName).Scan(&canGrant); err != nil {
		return fmt.Errorf("db: probe goose_db_version and role %q: %w", roleName, err)
	}
	if !canGrant {
		return nil
	}
	grantSQL := "GRANT SELECT (id, version_id, is_applied) ON public.goose_db_version TO " + pgx.Identifier{roleName}.Sanitize()
	if _, err := conn.Exec(ctx, grantSQL); err != nil {
		return fmt.Errorf("db: grant read-only goose_db_version metadata to %q: %w", roleName, err)
	}
	return nil
}

// GrantTablePrivilegesIfRoleExists idempotently grants the specified privileges
// on qualifiedTable to roleName when both the table and role exist. Used by
// migration runners so legacy databases that create a new least-privilege role
// after a grant migration was already recorded can recover by re-running migrate.
func GrantTablePrivilegesIfRoleExists(ctx context.Context, cfg MigrateConfig, qualifiedTable, roleName string, privileges []string) error {
	trimmedTable := strings.TrimSpace(qualifiedTable)
	trimmedRole := strings.TrimSpace(roleName)
	if trimmedTable == "" || trimmedRole == "" || len(privileges) == 0 {
		return errors.New("db: table, role name, and privileges are required")
	}
	schema, table, ok := strings.Cut(trimmedTable, ".")
	if !ok || schema == "" || table == "" {
		return fmt.Errorf("db: table %q must be schema-qualified", trimmedTable)
	}
	for _, priv := range privileges {
		switch priv {
		case "SELECT", "INSERT", "UPDATE", "DELETE":
		default:
			return fmt.Errorf("db: unsupported table privilege %q", priv)
		}
	}
	conn, err := connectMigratePreflight(ctx, cfg)
	if err != nil {
		return fmt.Errorf("db: connect migrator for table grant: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var canGrant bool
	if err := conn.QueryRow(ctx, `
		SELECT pg_catalog.to_regclass($1) IS NOT NULL
		   AND EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $2)
	`, trimmedTable, trimmedRole).Scan(&canGrant); err != nil {
		return fmt.Errorf("db: probe table %q and role %q: %w", trimmedTable, trimmedRole, err)
	}
	if !canGrant {
		return nil
	}
	grantSQL := "GRANT " + strings.Join(privileges, ", ") +
		" ON " + pgx.Identifier{schema, table}.Sanitize() +
		" TO " + pgx.Identifier{trimmedRole}.Sanitize()
	if _, err := conn.Exec(ctx, grantSQL); err != nil {
		return fmt.Errorf("db: grant %s on %s to %q: %w", strings.Join(privileges, ","), trimmedTable, trimmedRole, err)
	}
	return nil
}

// Validate enforces required migration DSN and positive DDL timeout bounds.
func (c MigrateConfig) Validate() error {
	var errs []error
	if c.DSN.IsEmpty() {
		errs = append(errs, errors.New("db: migrate dsn is required"))
	}
	if c.ConnectTimeout <= 0 {
		errs = append(errs, errors.New("db: migrate connect_timeout must be positive"))
	}
	if c.LockTimeout < time.Millisecond {
		errs = append(errs, errors.New("db: migrate lock_timeout must be >= 1ms"))
	}
	if c.StatementTimeout < time.Millisecond {
		errs = append(errs, errors.New("db: migrate statement_timeout must be >= 1ms"))
	}
	return errors.Join(errs...)
}

func buildMigrateConnConfig(cfg MigrateConfig) (*pgx.ConnConfig, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	connCfg, err := pgx.ParseConfig(cfg.DSN.ExposeSecret())
	if err != nil {
		return nil, fmt.Errorf("db: parse migrator dsn: %w", err)
	}
	connCfg.ConnectTimeout = cfg.ConnectTimeout
	applyInternalTLSToConnConfig(connCfg, cfg.TLSAllowTLS12)
	if connCfg.RuntimeParams == nil {
		connCfg.RuntimeParams = make(map[string]string, 2)
	}
	connCfg.RuntimeParams[pgParamLockTimeout] = strconv.FormatInt(cfg.LockTimeout.Milliseconds(), 10)
	connCfg.RuntimeParams[pgParamStatementTimeout] = strconv.FormatInt(cfg.StatementTimeout.Milliseconds(), 10)
	return connCfg, nil
}
