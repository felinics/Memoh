package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	defaultPoolMaxConns               = 40
	defaultPoolMinConns               = 2
	defaultPoolMaxConnLifetime        = 30 * time.Minute
	defaultPoolMaxConnLifetimeJitter  = 5 * time.Minute
	defaultPoolMaxConnIdleTime        = 10 * time.Minute
	defaultPoolHealthCheckPeriod      = 30 * time.Second
	defaultPoolConnectTimeout         = 5 * time.Second
	defaultPoolStatementTimeout       = 15 * time.Second
	defaultPoolLockTimeout            = 3 * time.Second
	defaultPoolIdleInTxSessionTimeout = 30 * time.Second
	defaultPoolRollbackTimeout        = 5 * time.Second

	dbScopeName                   = "github.com/felinics/memoh/v2/server/kernel/db"
	defaultPoolName               = "default"
	metricDBTxRetries             = "db.tx.retries"
	metricDBRLSViolations         = "db.rls.violations"
	metricUnitRetry               = "{retry}"
	metricUnitViolation           = "{violation}"
	pgParamIdleInTxSessionTimeout = "idle_in_transaction_session_timeout"
	sqlcNameCommentPrefix         = "-- name:"
)

var sqlcQueryNameRegex = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)

type (
	rlsRecordedCtxKey struct{}
	batchRLSCtxKey    struct{}

	rlsObserver struct {
		poolName      string
		logger        *slog.Logger
		rlsViolations metric.Int64Counter
	}

	rlsObservingTracer struct {
		*otelpgx.Tracer
		observer rlsObserver
	}

	dbPoolInstrumentation struct {
		poolName      string
		tp            trace.TracerProvider
		mp            metric.MeterProvider
		txRetries     metric.Int64Counter
		rlsViolations metric.Int64Counter
	}
)

// PoolConfig configures a PostgreSQL runtime connection pool compatible with direct RDS connections and managed transaction pooling.
type PoolConfig struct {
	// DSN is the PostgreSQL connection string for runtime queries.
	DSN config.Secret `json:"dsn"`
	// MaxConns limits the maximum number of connections in the pool.
	MaxConns int32 `json:"max_conns"`
	// MinConns sets the minimum idle connections maintained by the pool.
	MinConns int32 `json:"min_conns"`
	// MaxConnLifetime bounds the maximum lifetime of a pooled connection.
	MaxConnLifetime time.Duration `json:"max_conn_lifetime"`
	// MaxConnLifetimeJitter adds random jitter to MaxConnLifetime to avoid thundering herds.
	MaxConnLifetimeJitter time.Duration `json:"max_conn_lifetime_jitter"`
	// MaxConnIdleTime closes connections that remain idle longer than this duration.
	MaxConnIdleTime time.Duration `json:"max_conn_idle_time"`
	// HealthCheckPeriod sets how frequently idle connections are health-checked.
	HealthCheckPeriod time.Duration `json:"health_check_period"`
	// ConnectTimeout bounds TCP/TLS connection establishment for new pool connections.
	ConnectTimeout time.Duration `json:"connect_timeout"`
	// StatementTimeout sets the PostgreSQL statement_timeout runtime parameter.
	StatementTimeout time.Duration `json:"statement_timeout"`
	// LockTimeout sets the PostgreSQL lock_timeout runtime parameter.
	LockTimeout time.Duration `json:"lock_timeout"`
	// IdleInTxSessionTimeout aborts sessions left idle inside an open transaction.
	IdleInTxSessionTimeout time.Duration `json:"idle_in_tx_session_timeout"`
	// RollbackTimeout bounds cleanup Rollback calls when a transaction aborts.
	RollbackTimeout time.Duration `json:"rollback_timeout"`
	// PoolName overrides the db.client.connection.pool.name telemetry attribute (defaults to User@Host:Port/Database).
	PoolName string `json:"pool_name,omitzero"`
	// DisablePoolStats skips registering periodic pgxpool.Stat() OTel callbacks (useful for short-lived migration pools).
	DisablePoolStats bool `json:"disable_pool_stats,omitzero"`
	// ExtraResetGUCs lists additional domain-specific transaction-local PostgreSQL GUCs matching ^app\.[a-z][a-z0-9_]{1,62}$
	// that are cleared on transaction entry and saved/restored across WithTenantScope transitions.
	ExtraResetGUCs []string `json:"extra_reset_gucs,omitzero"`
	// TLSAllowTLS12 relaxes minimum TLS version from TLS 1.3 to TLS 1.2 for legacy PostgreSQL servers when TLS is negotiated.
	TLSAllowTLS12 bool `json:"tls_allow_tls12,omitzero"`
	// RequireRLSNonSuperuser verifies during Open that the connected PostgreSQL role has neither SUPERUSER nor BYPASSRLS privileges.
	RequireRLSNonSuperuser bool `json:"-"`
	// MeterProvider optionally overrides the OTel MeterProvider used for pgxpool and db.* metrics.
	MeterProvider metric.MeterProvider `json:"-"`
	// TracerProvider optionally overrides the OTel TracerProvider used for pgx and transaction spans.
	TracerProvider trace.TracerProvider `json:"-"`
	// Logger optionally receives structured WARN logs on PostgreSQL 42501 RLS denials and transaction retry exhaustion.
	Logger *slog.Logger `json:"-"`
}

// DefaultPoolConfig returns production-hardened PostgreSQL pool defaults.
func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		MaxConns:               defaultPoolMaxConns,
		MinConns:               defaultPoolMinConns,
		MaxConnLifetime:        defaultPoolMaxConnLifetime,
		MaxConnLifetimeJitter:  defaultPoolMaxConnLifetimeJitter,
		MaxConnIdleTime:        defaultPoolMaxConnIdleTime,
		HealthCheckPeriod:      defaultPoolHealthCheckPeriod,
		ConnectTimeout:         defaultPoolConnectTimeout,
		StatementTimeout:       defaultPoolStatementTimeout,
		LockTimeout:            defaultPoolLockTimeout,
		IdleInTxSessionTimeout: defaultPoolIdleInTxSessionTimeout,
		RollbackTimeout:        defaultPoolRollbackTimeout,
	}
}

// Validate enforces connection pool bounds and timeout invariants.
func (c PoolConfig) Validate() error {
	var errs []error
	if c.DSN.IsEmpty() {
		errs = append(errs, errors.New("db: dsn is required"))
	}
	if c.MaxConns < 1 {
		errs = append(errs, errors.New("db: max_conns must be >= 1"))
	}
	if c.MinConns < 0 || c.MinConns > c.MaxConns {
		errs = append(errs, errors.New("db: min_conns must be between 0 and max_conns"))
	}
	errs = append(errs, c.validateTimeouts()...)
	for _, guc := range c.ExtraResetGUCs {
		if !scopedGUCRegex.MatchString(guc) {
			errs = append(errs, fmt.Errorf("%w: %q must match ^app\\.[a-z][a-z0-9_]{1,62}$", ErrInvalidScopedGUC, guc))
		}
	}
	return errors.Join(errs...)
}

func (c PoolConfig) validateTimeouts() []error {
	var errs []error
	if c.MaxConnLifetime <= 0 {
		errs = append(errs, errors.New("db: max_conn_lifetime must be positive"))
	}
	if c.MaxConnLifetimeJitter <= 0 {
		errs = append(errs, errors.New("db: max_conn_lifetime_jitter must be positive"))
	} else if c.MaxConnLifetime > 0 && c.MaxConnLifetimeJitter >= c.MaxConnLifetime {
		errs = append(errs, errors.New("db: max_conn_lifetime_jitter must be less than max_conn_lifetime"))
	}
	if c.MaxConnIdleTime <= 0 {
		errs = append(errs, errors.New("db: max_conn_idle_time must be positive"))
	}
	if c.HealthCheckPeriod <= 0 {
		errs = append(errs, errors.New("db: health_check_period must be positive"))
	}
	if c.ConnectTimeout <= 0 {
		errs = append(errs, errors.New("db: connect_timeout must be positive"))
	}
	if c.StatementTimeout < time.Millisecond {
		errs = append(errs, errors.New("db: statement_timeout must be >= 1ms"))
	}
	if c.LockTimeout < time.Millisecond {
		errs = append(errs, errors.New("db: lock_timeout must be >= 1ms"))
	}
	if c.IdleInTxSessionTimeout < time.Millisecond {
		errs = append(errs, errors.New("db: idle_in_tx_session_timeout must be >= 1ms"))
	}
	if c.RollbackTimeout <= 0 {
		errs = append(errs, errors.New("db: rollback_timeout must be positive"))
	}
	return errs
}

func buildPgxPoolConfig(cfg PoolConfig) (*pgxpool.Config, error) {
	pCfg, _, err := buildPgxPoolConfigWithMetrics(cfg)
	return pCfg, err
}

func buildPgxPoolConfigWithMetrics(cfg PoolConfig) (*pgxpool.Config, dbPoolInstrumentation, error) {
	if err := cfg.Validate(); err != nil {
		return nil, dbPoolInstrumentation{}, err
	}
	pCfg, err := pgxpool.ParseConfig(cfg.DSN.ExposeSecret())
	if err != nil {
		return nil, dbPoolInstrumentation{}, fmt.Errorf("db: parse pool config: %w", err)
	}
	pCfg.MaxConns = cfg.MaxConns
	pCfg.MinConns = cfg.MinConns
	pCfg.MaxConnLifetime = cfg.MaxConnLifetime
	pCfg.MaxConnLifetimeJitter = cfg.MaxConnLifetimeJitter
	pCfg.MaxConnIdleTime = cfg.MaxConnIdleTime
	pCfg.HealthCheckPeriod = cfg.HealthCheckPeriod
	pCfg.ConnConfig.ConnectTimeout = cfg.ConnectTimeout
	applyInternalTLSToConnConfig(pCfg.ConnConfig, cfg.TLSAllowTLS12)
	if pCfg.ConnConfig.RuntimeParams == nil {
		pCfg.ConnConfig.RuntimeParams = make(map[string]string, 3)
	}
	pCfg.ConnConfig.RuntimeParams[pgParamStatementTimeout] = strconv.FormatInt(cfg.StatementTimeout.Milliseconds(), 10)
	pCfg.ConnConfig.RuntimeParams[pgParamLockTimeout] = strconv.FormatInt(cfg.LockTimeout.Milliseconds(), 10)
	pCfg.ConnConfig.RuntimeParams[pgParamIdleInTxSessionTimeout] = strconv.FormatInt(cfg.IdleInTxSessionTimeout.Milliseconds(), 10)
	// Transaction poolers can change the backend connection between transactions; avoid named server-side PREPARE.
	pCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
	poolName := resolvePoolName(cfg, pCfg.ConnConfig)
	tp, mp := resolveProviders(cfg)
	txRetries, rlsViolations, metricsErr := newDBMetrics(mp)
	if metricsErr != nil {
		return nil, dbPoolInstrumentation{}, metricsErr
	}
	observer := rlsObserver{
		poolName:      poolName,
		logger:        cfg.Logger,
		rlsViolations: rlsViolations,
	}
	// WithSpanNameFunc appends only validated sqlc "-- name: <Ident>" identifiers to the SQL verb while
	// WithMetricOperationName keeps metric cardinality bounded to bare SQL verbs and
	// WithDisableSQLStatementInAttributes suppresses db.query.text and query parameters so PII never leaks.
	baseTracer := otelpgx.NewTracer(
		otelpgx.WithDisableSQLStatementInAttributes(),
		otelpgx.WithSpanNameFunc(sqlSpanName),
		otelpgx.WithMetricOperationName(otelpgx.SQLOperationName),
		otelpgx.WithTracerProvider(tp),
		otelpgx.WithMeterProvider(mp),
		otelpgx.WithTracerAttributes(semconv.DBClientConnectionPoolName(poolName)),
		otelpgx.WithMeterAttributes(semconv.DBClientConnectionPoolName(poolName)),
	)
	pCfg.ConnConfig.Tracer = &rlsObservingTracer{
		Tracer:   baseTracer,
		observer: observer,
	}
	return pCfg, dbPoolInstrumentation{
		poolName:      poolName,
		tp:            tp,
		mp:            mp,
		txRetries:     txRetries,
		rlsViolations: rlsViolations,
	}, nil
}

func sqlSpanName(stmt string) string {
	op := otelpgx.SQLOperationName(context.Background(), stmt)
	if queryName := extractSQLCQueryName(stmt); queryName != "" {
		return op + " " + queryName
	}
	return op
}

func extractSQLCQueryName(stmt string) string {
	trimmed := strings.TrimSpace(stmt)
	rest, ok := strings.CutPrefix(trimmed, sqlcNameCommentPrefix)
	if !ok {
		return ""
	}
	firstLine, _, _ := strings.Cut(rest, "\n")
	fields := strings.Fields(firstLine)
	if len(fields) == 0 || !sqlcQueryNameRegex.MatchString(fields[0]) {
		return ""
	}
	return fields[0]
}

func (o rlsObserver) recordIfViolation(ctx context.Context, err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != pgerrcode.InsufficientPrivilege {
		return false
	}
	if o.rlsViolations != nil {
		o.rlsViolations.Add(
			ctx,
			1,
			metric.WithAttributes(semconv.DBClientConnectionPoolName(o.poolName)),
		)
	}
	if o.logger != nil {
		o.logger.WarnContext(ctx, "db_rls_violation",
			slog.String("pool", o.poolName),
			slog.String("sql_state", pgErr.Code),
			slog.String("table", pgErr.TableName),
			slog.String("message", pgErr.Message),
		)
	}
	markRLSRecorded(ctx)
	return true
}

func withRLSRecordTracker(ctx context.Context) context.Context {
	return context.WithValue(ctx, rlsRecordedCtxKey{}, &atomic.Bool{})
}

func markRLSRecorded(ctx context.Context) {
	if ctx == nil {
		return
	}
	if recorded, ok := ctx.Value(rlsRecordedCtxKey{}).(*atomic.Bool); ok && recorded != nil {
		recorded.Store(true)
	}
}

func isRLSAlreadyRecorded(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	recorded, ok := ctx.Value(rlsRecordedCtxKey{}).(*atomic.Bool)
	return ok && recorded != nil && recorded.Load()
}

func (t *rlsObservingTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	t.Tracer.TraceQueryEnd(ctx, conn, data)
	if data.Err != nil {
		t.observer.recordIfViolation(ctx, data.Err)
	}
}

func (t *rlsObservingTracer) TraceBatchStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	batchCtx := context.WithValue(ctx, batchRLSCtxKey{}, &atomic.Bool{})
	return t.Tracer.TraceBatchStart(batchCtx, conn, data)
}

func (t *rlsObservingTracer) TraceBatchQuery(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	t.Tracer.TraceBatchQuery(ctx, conn, data)
	if data.Err != nil && t.observer.recordIfViolation(ctx, data.Err) {
		if seen, ok := ctx.Value(batchRLSCtxKey{}).(*atomic.Bool); ok && seen != nil {
			seen.Store(true)
		}
	}
}

func (t *rlsObservingTracer) TraceBatchEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchEndData) {
	t.Tracer.TraceBatchEnd(ctx, conn, data)
	if data.Err == nil {
		return
	}
	if seen, ok := ctx.Value(batchRLSCtxKey{}).(*atomic.Bool); ok && seen != nil && seen.Load() {
		return
	}
	t.observer.recordIfViolation(ctx, data.Err)
}

func (t *rlsObservingTracer) TraceCopyFromEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceCopyFromEndData) {
	t.Tracer.TraceCopyFromEnd(ctx, conn, data)
	if data.Err != nil {
		t.observer.recordIfViolation(ctx, data.Err)
	}
}

func resolveProviders(cfg PoolConfig) (trace.TracerProvider, metric.MeterProvider) {
	tp := cfg.TracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	mp := cfg.MeterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	return tp, mp
}

func resolvePoolName(cfg PoolConfig, connCfg *pgx.ConnConfig) string {
	if trimmed := strings.TrimSpace(cfg.PoolName); trimmed != "" {
		return trimmed
	}
	if connCfg != nil {
		return fmt.Sprintf("%s@%s:%d/%s", connCfg.User, connCfg.Host, connCfg.Port, connCfg.Database)
	}
	return defaultPoolName
}

func newDBMetrics(mp metric.MeterProvider) (metric.Int64Counter, metric.Int64Counter, error) {
	meter := mp.Meter(dbScopeName)
	retries, err := meter.Int64Counter(
		metricDBTxRetries,
		metric.WithUnit(metricUnitRetry),
		metric.WithDescription("Count of PostgreSQL transaction serialization/deadlock retries and exhausted attempts."),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("db: create tx retries counter: %w", err)
	}
	rlsViolations, err := meter.Int64Counter(
		metricDBRLSViolations,
		metric.WithUnit(metricUnitViolation),
		metric.WithDescription("Count of PostgreSQL RLS insufficient_privilege (42501) errors."),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("db: create rls violations counter: %w", err)
	}
	return retries, rlsViolations, nil
}

func applyInternalTLSToConnConfig(connCfg *pgx.ConnConfig, allowTLS12 bool) {
	if connCfg == nil {
		return
	}
	opts := kcrypto.TLSOptions{AllowTLS12: allowTLS12}
	if connCfg.TLSConfig != nil {
		connCfg.TLSConfig = kcrypto.ApplyInternalTLS(connCfg.TLSConfig, opts)
	}
	for _, fb := range connCfg.Fallbacks {
		if fb != nil && fb.TLSConfig != nil {
			fb.TLSConfig = kcrypto.ApplyInternalTLS(fb.TLSConfig, opts)
		}
	}
}
