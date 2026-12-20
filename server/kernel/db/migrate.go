package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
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
