package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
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
	gucTenantID             = "app.tenant_id"
	gucGlobalTx             = "app.global_tx"
	gucActorID              = "app.actor_id"
	verifyRLSRoleSQL        = "SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user"
	defaultRLSVerifyTimeout = 5 * time.Second
)

// Sentinel errors returned by pool role verification and scoped GUC restoration.
var (
	// ErrRLSBypassRole is returned when a pool requiring RLS enforcement connects as a PostgreSQL SUPERUSER or BYPASSRLS role.
	ErrRLSBypassRole = errors.New("db: tenant pool role must not have SUPERUSER or BYPASSRLS")
	// ErrRLSRoleUnverified is returned when EnforceTenantPoolRLS is called before the pool's PostgreSQL role has been verified.
	ErrRLSRoleUnverified = errors.New("db: tenant pool RLS role has not been verified")
	// ErrScopedGUCRestore is returned when restoring or clearing a transaction-local scoped GUC fails on an active transaction.
	ErrScopedGUCRestore = errors.New("db: restore scoped GUC failed")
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

type rlsRoleGuard struct {
	requireNonSuperuser atomic.Bool
	checked             atomic.Bool
	bypassErr           atomic.Pointer[error]
}

// Pool wraps a *pgxpool.Pool without exposing raw Exec/Query methods outside kernel/db/raw.
type Pool struct {
	raw.GlobalHandle
	pool             *pgxpool.Pool
	gucSnap          atomic.Pointer[scopedGUCSnapshot]
	roleGuard        *rlsRoleGuard
	rollbackTimeout  time.Duration
	rlsVerifyTimeout time.Duration
	poolName         string
	logger           *slog.Logger
	tracer           trace.Tracer
	txRetries        metric.Int64Counter
	rlsViolations    metric.Int64Counter
}

func (g *rlsRoleGuard) afterConnect(ctx context.Context, conn *pgx.Conn) error {
	if g.checked.Load() {
		if g.requireNonSuperuser.Load() {
			if errPtr := g.bypassErr.Load(); errPtr != nil && *errPtr != nil {
				return *errPtr
			}
		}
		return nil
	}
	return g.verifyRow(conn.QueryRow(ctx, verifyRLSRoleSQL))
}

func (g *rlsRoleGuard) verifyRow(row pgx.Row) error {
	err := verifyRoleEnforcesRLS(row)
	if err == nil {
		g.bypassErr.Store(nil)
		g.checked.Store(true)
		return nil
	}
	if errors.Is(err, ErrRLSBypassRole) {
		e := err
		g.bypassErr.Store(&e)
		g.checked.Store(true)
		if g.requireNonSuperuser.Load() {
			return e
		}
		return nil
	}
	return err
}

// Open connects a pgxpool.Pool with all PoolConfig timeouts and OTel instrumentation wired.
// When cfg.RequireRLSNonSuperuser is true, Open verifies that the connected PostgreSQL role has
// neither SUPERUSER nor BYPASSRLS privileges and closes the pool on failure.
func Open(ctx context.Context, cfg PoolConfig) (*Pool, error) {
	pCfg, inst, err := buildPgxPoolConfigWithMetrics(cfg)
	if err != nil {
		return nil, err
	}
	gucSnap, err := buildPoolGUCSnapshot(cfg.ExtraResetGUCs)
	if err != nil {
		return nil, err
	}
	roleGuard := &rlsRoleGuard{}
	roleGuard.requireNonSuperuser.Store(cfg.RequireRLSNonSuperuser)
	pCfg.AfterConnect = roleGuard.afterConnect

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

	rlsVerifyTimeout := cfg.ConnectTimeout
	if rlsVerifyTimeout <= 0 {
		rlsVerifyTimeout = defaultRLSVerifyTimeout
	}
	p := &Pool{
		GlobalHandle:     raw.NewGlobalHandle(pool),
		pool:             pool,
		roleGuard:        roleGuard,
		rollbackTimeout:  cfg.RollbackTimeout,
		rlsVerifyTimeout: rlsVerifyTimeout,
		poolName:         inst.poolName,
		logger:           cfg.Logger,
		tracer:           inst.tp.Tracer(dbScopeName),
		txRetries:        inst.txRetries,
		rlsViolations:    inst.rlsViolations,
	}
	p.gucSnap.Store(gucSnap)
	if cfg.RequireRLSNonSuperuser {
		if verifyErr := p.VerifyTenantPoolEnforcesRLS(ctx); verifyErr != nil {
			p.Close()
			return nil, verifyErr
		}
	} else {
		p.probeRolePrivileges(ctx, cfg.ConnectTimeout)
	}
	return p, nil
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
	p := &Pool{
		GlobalHandle:    raw.NewGlobalHandle(pool),
		pool:            pool,
		rollbackTimeout: DefaultPoolConfig().RollbackTimeout,
		poolName:        poolLabel,
		tracer:          otel.GetTracerProvider().Tracer(dbScopeName),
		txRetries:       txRetries,
		rlsViolations:   rlsViolations,
	}
	p.gucSnap.Store(defaultScopedGUCSnapshot)
	return p
}

// RawPool returns the underlying *pgxpool.Pool for worker engines (River) and lifecycle shutdown.
func (p *Pool) RawPool() *pgxpool.Pool {
	return p.pool
}

// Ping verifies database reachability for /readyz checks.
func (p *Pool) Ping(ctx context.Context) error {
	return p.pool.Ping(ctx)
}

// VerifyTenantPoolEnforcesRLS queries pg_roles for current_user and fails closed if the connected
// PostgreSQL role has SUPERUSER or BYPASSRLS privileges (which would bypass FORCE ROW LEVEL SECURITY).
func (p *Pool) VerifyTenantPoolEnforcesRLS(ctx context.Context) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot verify RLS role enforcement on nil pool")
	}
	err := verifyRoleEnforcesRLS(p.pool.QueryRow(ctx, verifyRLSRoleSQL))
	if p.roleGuard != nil {
		switch {
		case err == nil:
			p.roleGuard.bypassErr.Store(nil)
			p.roleGuard.checked.Store(true)
		case errors.Is(err, ErrRLSBypassRole):
			e := err
			p.roleGuard.bypassErr.Store(&e)
			p.roleGuard.checked.Store(true)
		}
	}
	return err
}

// EnforceTenantPoolRLS activates fail-closed RLS role enforcement on this pool.
// It returns ErrRLSBypassRole when the verified login role has SUPERUSER or BYPASSRLS privileges,
// and fails closed with ErrRLSRoleUnverified when the login role has not yet been verified.
// Subsequent connections also fail closed inside AfterConnect if the role bypasses RLS.
func (p *Pool) EnforceTenantPoolRLS() error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot enforce RLS role on nil pool")
	}
	if p.roleGuard == nil {
		return errors.New("db: pool was not opened with RLS role verification metadata")
	}
	p.roleGuard.requireNonSuperuser.Store(true)
	if !p.roleGuard.checked.Load() {
		return ErrRLSRoleUnverified
	}
	if errPtr := p.roleGuard.bypassErr.Load(); errPtr != nil && *errPtr != nil {
		return *errPtr
	}
	return nil
}

// EnforceTenantPoolRLSContext activates fail-closed RLS role enforcement on this pool and, if the
// login role has not yet been verified, synchronously runs VerifyTenantPoolEnforcesRLS with ctx
// (bounded by the pool's connect timeout when ctx has no deadline) before returning.
func (p *Pool) EnforceTenantPoolRLSContext(ctx context.Context) error {
	if p == nil || p.pool == nil {
		return errors.New("db: cannot enforce RLS role on nil pool")
	}
	if p.roleGuard == nil {
		return errors.New("db: pool was not opened with RLS role verification metadata")
	}
	p.roleGuard.requireNonSuperuser.Store(true)
	if p.roleGuard.checked.Load() {
		if errPtr := p.roleGuard.bypassErr.Load(); errPtr != nil && *errPtr != nil {
			return *errPtr
		}
		return nil
	}
	verifyCtx := ctx
	if _, hasDeadline := verifyCtx.Deadline(); !hasDeadline {
		timeout := p.rlsVerifyTimeout
		if timeout <= 0 {
			timeout = defaultRLSVerifyTimeout
		}
		var cancel context.CancelFunc
		verifyCtx, cancel = context.WithTimeout(verifyCtx, timeout)
		defer cancel()
	}
	return p.VerifyTenantPoolEnforcesRLS(verifyCtx)
}

func verifyRoleEnforcesRLS(row pgx.Row) error {
	var (
		roleName     string
		rolSuper     bool
		rolBypassRLS bool
	)
	if err := row.Scan(&roleName, &rolSuper, &rolBypassRLS); err != nil {
		return fmt.Errorf("db: verify tenant pool RLS role: %w", err)
	}
	if rolSuper || rolBypassRLS {
		return fmt.Errorf("%w: role %q has rolsuper=%t rolbypassrls=%t", ErrRLSBypassRole, roleName, rolSuper, rolBypassRLS)
	}
	return nil
}

// RegisterExtraResetGUCs validates and atomically merges additional transaction-local app.* GUCs
// into this pool's entry reset and WithTenantScope save/restore snapshot.
func (p *Pool) RegisterExtraResetGUCs(names ...string) error {
	if p == nil || len(names) == 0 {
		return nil
	}
	if err := validateScopedGUCNames(names); err != nil {
		return err
	}
	for {
		cur := p.gucSnap.Load()
		merged := make([]string, 0, len(names)+len(extraGUCNames(cur)))
		merged = append(merged, extraGUCNames(cur)...)
		merged = append(merged, names...)
		next, err := buildPoolGUCSnapshot(merged)
		if err != nil {
			return err
		}
		if cur != nil && slices.Equal(cur.customNames, next.customNames) {
			return nil
		}
		if p.gucSnap.CompareAndSwap(cur, next) {
			return nil
		}
	}
}

// ExtraResetGUCs returns a sorted defensive copy of domain-specific GUCs registered on this pool.
func (p *Pool) ExtraResetGUCs() []string {
	return slices.Clone(p.effectiveGUCSnapshot().customNames)
}

// Close releases all connections in the pool.
func (p *Pool) Close() {
	if p != nil && p.pool != nil {
		p.pool.Close()
	}
}

func (p *Pool) probeRolePrivileges(ctx context.Context, connectTimeout time.Duration) {
	if p == nil || p.pool == nil || p.roleGuard == nil {
		return
	}
	timeout := min(connectTimeout, 2*time.Second)
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if conn, err := p.pool.Acquire(probeCtx); err == nil {
		conn.Release()
	}
}

func (p *Pool) effectiveGUCSnapshot() *scopedGUCSnapshot {
	if p != nil {
		if snap := p.gucSnap.Load(); snap != nil {
			return snap
		}
	}
	return defaultScopedGUCSnapshot
}

func extraGUCNames(snap *scopedGUCSnapshot) []string {
	if snap == nil {
		return nil
	}
	return snap.customNames
}

func validateScopedGUCNames(names []string) error {
	for _, name := range names {
		if !scopedGUCRegex.MatchString(name) {
			return fmt.Errorf("%w: %q must match ^app\\.[a-z][a-z0-9_]{1,62}$", ErrInvalidScopedGUC, name)
		}
	}
	return nil
}

func isReservedKernelGUC(name string) bool {
	return name == gucTenantID || name == gucGlobalTx || name == gucActorID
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
