package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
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
	defaultSchemaName       = "public"
)

var reValidSchemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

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

// MigrateUp runs standard goose UTC-timestamp SQL migrations with out-of-order support (-allow-missing)
// using the default goose_db_version history table.
func MigrateUp(ctx context.Context, cfg MigrateConfig, migrationsFS fs.FS, dir string) error {
	return MigrateUpWithTable(ctx, cfg, migrationsFS, dir, "")
}

// MigrateUpWithTable runs goose UTC-timestamp SQL migrations with out-of-order support,
// tracking applied versions in tableName when non-empty (or default goose_db_version when empty).
// When tableName is schema-qualified (e.g. "<schema>.goose_db_version"), the target schema is ensured first.
func MigrateUpWithTable(ctx context.Context, cfg MigrateConfig, migrationsFS fs.FS, dir, tableName string) error {
	schemaName, hasSchema, err := parseQualifiedSchemaName(tableName)
	if err != nil {
		return err
	}
	connCfg, err := buildMigrateConnConfig(cfg)
	if err != nil {
		return err
	}
	subFS, err := resolveMigrationsFS(migrationsFS, dir)
	if err != nil {
		return err
	}

	sqlDB := stdlib.OpenDB(*connCfg)
	sqlDB.SetMaxOpenConns(1)
	defer func() { _ = sqlDB.Close() }()

	if hasSchema && schemaName != defaultSchemaName {
		if ensureErr := ensureTargetSchema(ctx, sqlDB, schemaName); ensureErr != nil {
			return ensureErr
		}
	}

	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("db: create postgres session locker for %q: %w", dir, err)
	}

	opts := []goose.ProviderOption{
		goose.WithAllowOutofOrder(true),
		goose.WithSessionLocker(locker),
	}
	if tableName != "" {
		opts = append(opts, goose.WithTableName(tableName))
	}

	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		sqlDB,
		subFS,
		opts...,
	)
	if err != nil {
		return fmt.Errorf("db: create goose provider for %q: %w", dir, err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("db: goose up %q: %w", dir, err)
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

func resolveMigrationsFS(migrationsFS fs.FS, dir string) (fs.FS, error) {
	cleaned := strings.TrimSpace(dir)
	if cleaned == "" || cleaned == "." {
		return migrationsFS, nil
	}
	subFS, err := fs.Sub(migrationsFS, cleaned)
	if err != nil {
		return nil, fmt.Errorf("db: sub migrations fs %q: %w", dir, err)
	}
	return subFS, nil
}

func parseQualifiedSchemaName(tableName string) (string, bool, error) {
	trimmed := strings.TrimSpace(tableName)
	schemaName, tblPart, hasSchema := strings.Cut(trimmed, ".")
	if !hasSchema {
		return "", false, nil
	}
	if !reValidSchemaName.MatchString(schemaName) || !reValidSchemaName.MatchString(tblPart) {
		return "", false, fmt.Errorf("db: invalid schema-qualified version table %q", tableName)
	}
	return schemaName, true, nil
}

func ensureTargetSchema(ctx context.Context, sqlDB *sql.DB, schemaName string) error {
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin ensure migration schema %q: %w", schemaName, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('memoh.migrate.schema.' || $1, 0))", schemaName); err != nil {
		return fmt.Errorf("db: lock migration schema %q: %w", schemaName, err)
	}
	ddl := "CREATE SCHEMA IF NOT EXISTS " + pgx.Identifier{schemaName}.Sanitize() //nolint:gosec // G202: schemaName validated against ^[a-z_][a-z0-9_]*$ and pgx.Identifier-sanitized
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("db: ensure migration schema %q: %w", schemaName, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit migration schema %q: %w", schemaName, err)
	}
	return nil
}
