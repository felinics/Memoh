package db

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	gucTenantID = "app.tenant_id"
	gucGlobalTx = "app.global_tx"
	gucActorID  = "app.actor_id"
)

var (
	scopedGUCRegex           = regexp.MustCompile(`^app\.[a-z][a-z0-9_]{1,62}$`)
	defaultScopedGUCSnapshot = buildScopedGUCSnapshot(nil)
)

type scopedGUCSnapshot struct {
	customNames           []string
	allNames              []string
	scopeResetSQL         string
	tenantScopeReadSQL    string
	tenantScopeRestoreSQL string
}

// Pool wraps a *pgxpool.Pool without exposing raw Exec/Query methods outside kernel/db/raw.
type Pool struct {
	raw.GlobalHandle
	pool            *pgxpool.Pool
	gucSnap         *scopedGUCSnapshot
	rollbackTimeout time.Duration
	poolName        string
	logger          *slog.Logger
	tracer          trace.Tracer
	txRetries       metric.Int64Counter
	rlsViolations   metric.Int64Counter
}

// Open connects a pgxpool.Pool with all PoolConfig timeouts and OTel instrumentation wired.
func Open(ctx context.Context, cfg PoolConfig) (*Pool, error) {
	pCfg, inst, err := buildPgxPoolConfigWithMetrics(cfg)
	if err != nil {
		return nil, err
	}
	gucSnap, err := buildPoolGUCSnapshot(cfg.ExtraResetGUCs)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, pCfg)
	if err != nil {
		return nil, fmt.Errorf("db: create pool: %w", err)
	}

	if !cfg.DisablePoolStats {
		if statsErr := otelpgx.RecordStats(
			pool,
			otelpgx.WithStatsAttributes(semconv.DBClientConnectionPoolName(inst.poolName)),
			otelpgx.WithStatsMeterProvider(inst.mp),
		); statsErr != nil {
			pool.Close()
			return nil, fmt.Errorf("db: record pool stats: %w", statsErr)
		}
	}

	return &Pool{
		GlobalHandle:    raw.NewGlobalHandle(pool),
		pool:            pool,
		gucSnap:         gucSnap,
		rollbackTimeout: cfg.RollbackTimeout,
		poolName:        inst.poolName,
		logger:          cfg.Logger,
		tracer:          inst.tp.Tracer(dbScopeName),
		txRetries:       inst.txRetries,
		rlsViolations:   inst.rlsViolations,
	}, nil
}

// NewPool wraps an existing *pgxpool.Pool using the default rollback timeout and default kernel scoped GUC snapshot.
func NewPool(pool *pgxpool.Pool) *Pool {
	var connCfg *pgx.ConnConfig
	if pool != nil && pool.Config() != nil {
		connCfg = pool.Config().ConnConfig
	}
	poolLabel := resolvePoolName(PoolConfig{}, connCfg)
	txRetries, rlsViolations, err := newDBMetrics(otel.GetMeterProvider())
	if err != nil {
		otel.Handle(err)
	}
	return &Pool{
		GlobalHandle:    raw.NewGlobalHandle(pool),
		pool:            pool,
		gucSnap:         defaultScopedGUCSnapshot,
		rollbackTimeout: DefaultPoolConfig().RollbackTimeout,
		poolName:        poolLabel,
		tracer:          otel.GetTracerProvider().Tracer(dbScopeName),
		txRetries:       txRetries,
		rlsViolations:   rlsViolations,
	}
}

// RawPool returns the underlying *pgxpool.Pool for worker engines (River) and lifecycle shutdown.
func (p *Pool) RawPool() *pgxpool.Pool {
	return p.pool
}

// Ping verifies database reachability for /readyz checks.
func (p *Pool) Ping(ctx context.Context) error {
	return p.pool.Ping(ctx)
}

// Close releases all connections in the pool.
func (p *Pool) Close() {
	if p != nil && p.pool != nil {
		p.pool.Close()
	}
}

func (p *Pool) effectiveGUCSnapshot() *scopedGUCSnapshot {
	if p != nil && p.gucSnap != nil {
		return p.gucSnap
	}
	return defaultScopedGUCSnapshot
}

func resolveScopeSnapshot(scope any) *scopedGUCSnapshot {
	if snap, ok := scope.(*scopedGUCSnapshot); ok && snap != nil {
		return snap
	}
	return defaultScopedGUCSnapshot
}

func buildPoolGUCSnapshot(extraNames []string) (*scopedGUCSnapshot, error) {
	if len(extraNames) == 0 {
		return defaultScopedGUCSnapshot, nil
	}
	seen := make(map[string]struct{}, len(extraNames))
	custom := make([]string, 0, len(extraNames))
	for _, name := range extraNames {
		if !scopedGUCRegex.MatchString(name) {
			return nil, fmt.Errorf("%w: %q must match ^app\\.[a-z][a-z0-9_]{1,62}$", ErrInvalidScopedGUC, name)
		}
		if name == gucTenantID || name == gucGlobalTx || name == gucActorID {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		custom = append(custom, name)
	}
	if len(custom) == 0 {
		return defaultScopedGUCSnapshot, nil
	}
	slices.Sort(custom)
	return buildScopedGUCSnapshot(custom), nil
}

func buildScopedGUCSnapshot(customNames []string) *scopedGUCSnapshot {
	allNames := make([]string, 0, 3+len(customNames))
	allNames = append(allNames, gucTenantID, gucGlobalTx, gucActorID)
	allNames = append(allNames, customNames...)

	resetParts := make([]string, 0, len(allNames))
	resetParts = append(resetParts,
		fmt.Sprintf("set_config('%s', $1, true)", gucTenantID),
		fmt.Sprintf("set_config('%s', $2, true)", gucGlobalTx),
		fmt.Sprintf("set_config('%s', $3, true)", gucActorID),
	)
	for _, name := range customNames {
		resetParts = append(resetParts, fmt.Sprintf("set_config('%s', '', true)", name))
	}

	readParts := make([]string, len(allNames))
	restoreParts := make([]string, len(allNames))
	for i, name := range allNames {
		readParts[i] = fmt.Sprintf("current_setting('%s', true)", name)
		restoreParts[i] = fmt.Sprintf("set_config('%s', $%d, true)", name, i+1)
	}

	return &scopedGUCSnapshot{
		customNames:           slices.Clone(customNames),
		allNames:              allNames,
		scopeResetSQL:         "SELECT " + strings.Join(resetParts, ", "),
		tenantScopeReadSQL:    "SELECT " + strings.Join(readParts, ", "),
		tenantScopeRestoreSQL: "SELECT " + strings.Join(restoreParts, ", "),
	}
}

func (p *Pool) getTracer() trace.Tracer {
	if p != nil && p.tracer != nil {
		return p.tracer
	}
	return otel.Tracer(dbScopeName)
}

func (p *Pool) effectivePoolName() string {
	if p != nil && p.poolName != "" {
		return p.poolName
	}
	return defaultPoolName
}

func (p *Pool) recordTxRetry(ctx context.Context, sqlState, outcome string) {
	if p == nil || p.txRetries == nil {
		return
	}
	p.txRetries.Add(
		ctx,
		1,
		metric.WithAttributes(
			semconv.DBClientConnectionPoolName(p.effectivePoolName()),
			attribute.String(attrSQLState, sqlState),
			attribute.String(attrOutcome, outcome),
		),
	)
}

func (p *Pool) checkRLSViolation(ctx context.Context, err error) {
	if p == nil || isRLSAlreadyRecorded(ctx) {
		return
	}
	observer := rlsObserver{
		poolName:      p.effectivePoolName(),
		logger:        p.logger,
		rlsViolations: p.rlsViolations,
	}
	observer.recordIfViolation(ctx, err)
}
