package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strconv"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	baseRetryBackoff    = 10 * time.Millisecond
	maxRetryBackoff     = 250 * time.Millisecond
	maxRetryBackoffShft = 6

	attrTenantID            = "tenant.id"
	attrActorID             = "actor.id"
	attrSQLState            = "sql_state"
	attrOutcome             = "outcome"
	outcomeRetried          = "retried"
	outcomeExhausted        = "exhausted"
	gucGlobalTxOn           = "on"
	setLocalRoleSystemROSQL = "SET LOCAL ROLE role_system_ro"
	setStatementTimeoutSQL  = "SELECT set_config('statement_timeout', $1, true)"
	readActorScopeSQL       = "SELECT current_setting('app.actor_id', true)"
	setActorScopeSQL        = "SELECT set_config('app.actor_id', $1, true)"
)

type (
	inTxCtxKey   struct{}
	scopedTxSpec struct {
		spanName   string
		spanAttrs  []attribute.KeyValue
		preErr     error
		accessMode pgx.TxAccessMode
		opts       *TxOptions
		tenantID   string
		globalTx   string
		actorID    string
		setupLabel string
		roleSQL    string
		roleLabel  string
	}
)

// WithTenantScope sets transaction-local RLS context on an existing global transaction, clears
// app.global_tx, app.actor_id, and the originating pool's ExtraResetGUCs for the nested scope, and
// restores every prior GUC value in a defer on return.
// On error the caller must still abort the outer transaction so no partial tenant write commits.
func WithTenantScope(ctx context.Context, tx GlobalTx, tenantID uuid.UUID, fn func(context.Context, Tx) error) error {
	if tenantID == uuid.Nil() {
		return ErrInvalidTenantID
	}
	pgxTx, scope := raw.UnwrapScopedReaderTx(tx)
	snap := resolveScopeSnapshot(scope)
	return withTenantScope(ctx, pgxTx, snap, tenantID, func(scCtx context.Context, inner pgx.Tx) error {
		return fn(scCtx, raw.NewTxWithScope(inner, snap))
	})
}

// WithTenantReadScope temporarily switches transaction-local RLS context on an active Tx or GlobalTx,
// clears app.global_tx, app.actor_id, and the originating pool's ExtraResetGUCs for the nested scope,
// passes a compile-time read-only Reader to fn, and restores every prior GUC value in a defer on return.
// On database error the caller must still abort the outer transaction.
func WithTenantReadScope(ctx context.Context, s ScopedReader, tenantID uuid.UUID, fn func(context.Context, Reader) error) error {
	if tenantID == uuid.Nil() {
		return ErrInvalidTenantID
	}
	pgxTx, scope := raw.UnwrapScopedReaderTx(s)
	snap := resolveScopeSnapshot(scope)
	return withTenantScope(ctx, pgxTx, snap, tenantID, func(scCtx context.Context, inner pgx.Tx) error {
		return fn(scCtx, raw.NewTenantReader(inner))
	})
}

// WithActorScope temporarily sets transaction-local app.actor_id on an active read-write transaction (Tx or GlobalTx),
// preserving app.tenant_id, app.global_tx, and any other GUCs, and restores the prior app.actor_id value in a defer on return.
func WithActorScope(ctx context.Context, tx WriteTx, actorID uuid.UUID, fn func(context.Context) error) (retErr error) {
	if actorID == uuid.Nil() {
		return ErrInvalidActorID
	}
	pgxTx := raw.UnwrapWriteTx(tx)

	var prev *string
	if err := pgxTx.QueryRow(ctx, readActorScopeSQL).Scan(&prev); err != nil {
		return fmt.Errorf("db: read actor scope: %w", err)
	}
	if _, err := pgxTx.Exec(ctx, setActorScopeSQL, actorID.String()); err != nil {
		return fmt.Errorf("db: set actor scope: %w", err)
	}
	defer func() {
		prevVal := ""
		if prev != nil {
			prevVal = *prev
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultPoolRollbackTimeout)
		defer cancel()
		if _, err := pgxTx.Exec(restoreCtx, setActorScopeSQL, prevVal); err != nil {
			if errors.Is(err, pgx.ErrTxClosed) || (retErr != nil && isTxAbortedError(err)) {
				return
			}
			if retErr == nil {
				retErr = fmt.Errorf("%w: restore actor scope: %w", ErrScopedGUCRestore, err)
			} else {
				retErr = errors.Join(retErr, fmt.Errorf("%w: restore actor scope: %w", ErrScopedGUCRestore, err))
			}
		}
	}()
	return fn(ctx)
}

func withTenantScope(
	ctx context.Context,
	pgxTx pgx.Tx,
	snap *scopedGUCSnapshot,
	tenantID uuid.UUID,
	fn func(context.Context, pgx.Tx) error,
) (retErr error) {
	prevVals := make([]*string, len(snap.allNames))
	scanArgs := make([]any, len(snap.allNames))
	for i := range prevVals {
		scanArgs[i] = &prevVals[i]
	}
	if err := pgxTx.QueryRow(ctx, snap.tenantScopeReadSQL).Scan(scanArgs...); err != nil {
		return fmt.Errorf("db: read tenant scope: %w", err)
	}
	if _, err := pgxTx.Exec(ctx, snap.scopeResetSQL, tenantID.String(), "", ""); err != nil {
		return fmt.Errorf("db: set tenant scope: %w", err)
	}
	defer func() {
		restoreArgs := make([]any, len(prevVals))
		for i, prev := range prevVals {
			if prev != nil {
				restoreArgs[i] = *prev
			} else {
				restoreArgs[i] = ""
			}
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultPoolRollbackTimeout)
		defer cancel()
		if _, err := pgxTx.Exec(restoreCtx, snap.tenantScopeRestoreSQL, restoreArgs...); err != nil {
			if errors.Is(err, pgx.ErrTxClosed) || (retErr != nil && isTxAbortedError(err)) {
				return
			}
			if retErr == nil {
				retErr = fmt.Errorf("db: restore tenant scope: %w", err)
			} else {
				retErr = errors.Join(retErr, fmt.Errorf("db: restore tenant scope: %w", err))
			}
		}
	}()
	return fn(ctx, pgxTx)
}

// WithinTenantTx executes fn inside a read-write transaction with transaction-local `app.tenant_id` set for FORCE RLS.
func (p *Pool) WithinTenantTx(
	ctx context.Context,
	tenantID uuid.UUID,
	opts *TxOptions,
	fn func(ctx context.Context, tx Tx) error,
) error {
	var preErr error
	if tenantID == uuid.Nil() {
		preErr = ErrInvalidTenantID
	}
	return p.withinScopedTx(ctx, scopedTxSpec{
		spanName:   "db.WithinTenantTx",
		spanAttrs:  []attribute.KeyValue{attribute.String(attrTenantID, tenantID.String())},
		preErr:     preErr,
		accessMode: pgx.ReadWrite,
		opts:       opts,
		tenantID:   tenantID.String(),
		setupLabel: "set tenant_id config",
	}, func(txCtx context.Context, pgxTx pgx.Tx, snap *scopedGUCSnapshot) error {
		return fn(txCtx, raw.NewTxWithScope(pgxTx, snap))
	})
}

func (p *Pool) withinTenantActorTx(
	ctx context.Context,
	tenantID, actorID uuid.UUID,
	opts *TxOptions,
	fn func(ctx context.Context, tx Tx) error,
) error {
	var preErr error
	switch {
	case tenantID == uuid.Nil():
		preErr = ErrInvalidTenantID
	case actorID == uuid.Nil():
		preErr = ErrInvalidActorID
	}
	return p.withinScopedTx(ctx, scopedTxSpec{
		spanName: "db.WithinTenantActorTx",
		spanAttrs: []attribute.KeyValue{
			attribute.String(attrTenantID, tenantID.String()),
			attribute.String(attrActorID, actorID.String()),
		},
		preErr:     preErr,
		accessMode: pgx.ReadWrite,
		opts:       opts,
		tenantID:   tenantID.String(),
		actorID:    actorID.String(),
		setupLabel: "set tenant_id and actor_id config",
	}, func(txCtx context.Context, pgxTx pgx.Tx, snap *scopedGUCSnapshot) error {
		return fn(txCtx, raw.NewTxWithScope(pgxTx, snap))
	})
}

// WithinTenantRead executes fn inside a READ ONLY transaction with transaction-local `app.tenant_id` set for FORCE RLS.
func (p *Pool) WithinTenantRead(
	ctx context.Context,
	tenantID uuid.UUID,
	fn func(ctx context.Context, r Reader) error,
) error {
	return p.withinScopedRead(ctx, tenantReadSpec(tenantID, nil), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewTenantReader(dbtx))
	})
}

func (p *Pool) withinTenantReadOpts(
	ctx context.Context,
	tenantID uuid.UUID,
	opts *TxOptions,
	fn func(ctx context.Context, r Reader) error,
) error {
	return p.withinScopedRead(ctx, tenantReadSpec(tenantID, opts), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewTenantReader(dbtx))
	})
}

func (p *Pool) singleTenantRead(
	ctx context.Context,
	tenantID uuid.UUID,
	fn func(ctx context.Context, r Reader) error,
) error {
	return p.withinScopedSingleRead(ctx, tenantReadSpec(tenantID, nil), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewTenantReader(dbtx))
	})
}

func (p *Pool) withinTenantActorRead(
	ctx context.Context,
	tenantID, actorID uuid.UUID,
	fn func(ctx context.Context, r Reader) error,
) error {
	return p.withinScopedRead(ctx, tenantActorReadSpec(tenantID, actorID, nil), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewTenantReader(dbtx))
	})
}

func (p *Pool) singleTenantActorRead(
	ctx context.Context,
	tenantID, actorID uuid.UUID,
	fn func(ctx context.Context, r Reader) error,
) error {
	return p.withinScopedSingleRead(ctx, tenantActorReadSpec(tenantID, actorID, nil), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewTenantReader(dbtx))
	})
}

func tenantReadSpec(tenantID uuid.UUID, opts *TxOptions) scopedTxSpec {
	var preErr error
	if tenantID == uuid.Nil() {
		preErr = ErrInvalidTenantID
	}
	return scopedTxSpec{
		spanName:   "db.WithinTenantRead",
		spanAttrs:  []attribute.KeyValue{attribute.String(attrTenantID, tenantID.String())},
		preErr:     preErr,
		accessMode: pgx.ReadOnly,
		opts:       opts,
		tenantID:   tenantID.String(),
		setupLabel: "set tenant_id config",
	}
}

func tenantActorReadSpec(tenantID, actorID uuid.UUID, opts *TxOptions) scopedTxSpec {
	var preErr error
	switch {
	case tenantID == uuid.Nil():
		preErr = ErrInvalidTenantID
	case actorID == uuid.Nil():
		preErr = ErrInvalidActorID
	}
	return scopedTxSpec{
		spanName: "db.WithinTenantActorRead",
		spanAttrs: []attribute.KeyValue{
			attribute.String(attrTenantID, tenantID.String()),
			attribute.String(attrActorID, actorID.String()),
		},
		preErr:     preErr,
		accessMode: pgx.ReadOnly,
		opts:       opts,
		tenantID:   tenantID.String(),
		actorID:    actorID.String(),
		setupLabel: "set tenant_id and actor_id config",
	}
}

// WithinGlobalTx executes fn inside a read-write transaction for non-RLS global tables.
func (p *Pool) WithinGlobalTx(
	ctx context.Context,
	opts *TxOptions,
	fn func(ctx context.Context, tx GlobalTx) error,
) error {
	return p.withinScopedTx(ctx, scopedTxSpec{
		spanName:   "db.WithinGlobalTx",
		accessMode: pgx.ReadWrite,
		opts:       opts,
		globalTx:   gucGlobalTxOn,
		setupLabel: "set global_tx config",
	}, func(txCtx context.Context, pgxTx pgx.Tx, snap *scopedGUCSnapshot) error {
		return fn(txCtx, raw.NewGlobalTxWithScope(pgxTx, snap))
	})
}

// WithinGlobalRead executes fn inside a READ ONLY transaction with app.tenant_id cleared and app.global_tx='on'.
func (p *Pool) WithinGlobalRead(
	ctx context.Context,
	opts *TxOptions,
	fn func(ctx context.Context, r GlobalReader) error,
) error {
	return p.withinScopedRead(ctx, globalReadSpec(opts), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewGlobalReaderTx(dbtx))
	})
}

func (p *Pool) singleGlobalRead(
	ctx context.Context,
	opts *TxOptions,
	fn func(ctx context.Context, r GlobalReader) error,
) error {
	return p.withinScopedSingleRead(ctx, globalReadSpec(opts), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewGlobalReaderTx(dbtx))
	})
}

func globalReadSpec(opts *TxOptions) scopedTxSpec {
	return scopedTxSpec{
		spanName:   "db.WithinGlobalRead",
		accessMode: pgx.ReadOnly,
		opts:       opts,
		globalTx:   gucGlobalTxOn,
		setupLabel: "set global_read config",
	}
}

// WithinActorRead executes fn inside a READ ONLY transaction with app.actor_id set to actorID for actor-scoped FORCE RLS.
func (p *Pool) WithinActorRead(
	ctx context.Context,
	actorID uuid.UUID,
	fn func(ctx context.Context, r GlobalReader) error,
) error {
	return p.withinScopedRead(ctx, actorReadSpec(actorID), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewGlobalReaderTx(dbtx))
	})
}

func (p *Pool) singleActorRead(
	ctx context.Context,
	actorID uuid.UUID,
	fn func(ctx context.Context, r GlobalReader) error,
) error {
	return p.withinScopedSingleRead(ctx, actorReadSpec(actorID), func(txCtx context.Context, dbtx raw.BatchDBTX) error {
		return fn(txCtx, raw.NewGlobalReaderTx(dbtx))
	})
}

func actorReadSpec(actorID uuid.UUID) scopedTxSpec {
	var preErr error
	if actorID == uuid.Nil() {
		preErr = ErrInvalidActorID
	}
	return scopedTxSpec{
		spanName:   "db.WithinActorRead",
		spanAttrs:  []attribute.KeyValue{attribute.String(attrActorID, actorID.String())},
		preErr:     preErr,
		accessMode: pgx.ReadOnly,
		actorID:    actorID.String(),
		setupLabel: "set actor_id config",
	}
}

// WithinSystemRead executes fn inside a READ ONLY transaction after resetting scope GUCs
// and switching to role_system_ro via SET LOCAL ROLE (automatically reset at tx end).
func (p *Pool) WithinSystemRead(
	ctx context.Context,
	fn func(ctx context.Context, r GlobalReader) error,
) error {
	return p.withinScopedTx(ctx, scopedTxSpec{
		spanName:   "db.WithinSystemRead",
		accessMode: pgx.ReadOnly,
		setupLabel: "reset system read scope",
		roleSQL:    setLocalRoleSystemROSQL,
		roleLabel:  "set local role_system_ro",
	}, func(txCtx context.Context, pgxTx pgx.Tx, _ *scopedGUCSnapshot) error {
		return fn(txCtx, raw.NewSystemReader(pgxTx))
	})
}

func (p *Pool) withinScopedTx(
	ctx context.Context,
	spec scopedTxSpec,
	run func(txCtx context.Context, pgxTx pgx.Tx, snap *scopedGUCSnapshot) error,
) error {
	var startOpts []trace.SpanStartOption
	if len(spec.spanAttrs) > 0 {
		startOpts = []trace.SpanStartOption{trace.WithAttributes(spec.spanAttrs...)}
	}
	ctx, span := p.getTracer().Start(ctx, spec.spanName, startOpts...)
	defer span.End()

	if spec.preErr != nil {
		span.RecordError(spec.preErr)
		span.SetStatus(codes.Error, spec.preErr.Error())
		return spec.preErr
	}
	if isInTx(ctx) {
		span.RecordError(ErrNestedTx)
		span.SetStatus(codes.Error, ErrNestedTx.Error())
		return ErrNestedTx
	}

	pgxOpts := toPgxTxOptions(spec.opts, spec.accessMode)
	maxRetries := resolveMaxRetries(spec.opts)
	snap := p.effectiveGUCSnapshot()
	trackedCtx := withRLSRecordTracker(ctx)
	txCtx := markInTx(trackedCtx)

	err := p.withRetry(trackedCtx, maxRetries, func() error {
		return p.runScopedTxAttempt(trackedCtx, txCtx, pgxOpts, snap, spec, func(pgxTx pgx.Tx) error {
			return run(txCtx, pgxTx, snap)
		})
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

func clampStatementTimeoutMillis(d time.Duration) int64 {
	return min(max(int64(d/time.Millisecond), 1), math.MaxInt32)
}

func isInTx(ctx context.Context) bool {
	v, _ := ctx.Value(inTxCtxKey{}).(bool)
	return v
}

func markInTx(ctx context.Context) context.Context {
	return context.WithValue(ctx, inTxCtxKey{}, true)
}

func isTxAbortedError(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == pgerrcode.InFailedSQLTransaction
}

func (p *Pool) runScopedTxAttempt(
	ctx context.Context,
	txCtx context.Context,
	pgxOpts pgx.TxOptions,
	snap *scopedGUCSnapshot,
	spec scopedTxSpec,
	body func(pgxTx pgx.Tx) error,
) (retErr error) {
	batch, hasStmtTimeout, hasRoleSQL := buildScopedSetupBatch(pgxOpts, snap, spec)
	br := p.pool.SendBatch(txCtx, &batch)
	pgxTx := br.Tx()
	committed := false
	defer func() {
		if !committed && pgxTx != nil {
			retErr = p.rollbackAttemptTx(ctx, pgxTx, retErr)
		}
	}()

	setupErr := drainScopedSetupBatch(br, spec, hasStmtTimeout, hasRoleSQL)
	closeErr := br.Close()
	if setupErr != nil {
		return setupErr
	}
	if closeErr != nil {
		return fmt.Errorf("db: %s: %w", spec.setupLabel, closeErr)
	}
	if pgxTx == nil {
		return fmt.Errorf("db: %s: missing pipelined transaction handle", spec.setupLabel)
	}
	if err := body(pgxTx); err != nil {
		return err
	}
	if err := pgxTx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}

func buildScopedSetupBatch(
	pgxOpts pgx.TxOptions,
	snap *scopedGUCSnapshot,
	spec scopedTxSpec,
) (pgx.Batch, bool, bool) {
	var batch pgx.Batch
	batch.BeginTx(pgxOpts)
	hasStmtTimeout, hasRoleSQL := appendScopedSetupQueries(&batch, snap, spec)
	return batch, hasStmtTimeout, hasRoleSQL
}

func appendScopedSetupQueries(batch *pgx.Batch, snap *scopedGUCSnapshot, spec scopedTxSpec) (bool, bool) {
	batch.Queue(snap.scopeResetSQL, spec.tenantID, spec.globalTx, spec.actorID)

	hasStmtTimeout := spec.opts != nil && spec.opts.StatementTimeout > 0
	if hasStmtTimeout {
		timeoutMS := clampStatementTimeoutMillis(spec.opts.StatementTimeout)
		batch.Queue(setStatementTimeoutSQL, strconv.FormatInt(timeoutMS, 10))
	}
	hasRoleSQL := spec.roleSQL != ""
	if hasRoleSQL {
		batch.Queue(spec.roleSQL)
	}
	return hasStmtTimeout, hasRoleSQL
}

func (p *Pool) rollbackAttemptTx(ctx context.Context, pgxTx pgx.Tx, retErr error) error {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.rollbackTimeout)
	defer cancel()
	rbErr := pgxTx.Rollback(rbCtx)
	if rbErr == nil || errors.Is(rbErr, pgx.ErrTxClosed) {
		return retErr
	}
	wrapped := fmt.Errorf("db: rollback failed: %w", rbErr)
	if retErr == nil {
		return wrapped
	}
	return errors.Join(retErr, wrapped)
}

func drainScopedSetupBatch(br pgx.BatchResults, spec scopedTxSpec, hasStmtTimeout, hasRoleSQL bool) error {
	if _, err := br.Exec(); err != nil {
		return err
	}
	if _, err := br.Exec(); err != nil {
		return fmt.Errorf("db: %s: %w", spec.setupLabel, err)
	}
	if hasStmtTimeout {
		if _, err := br.Exec(); err != nil {
			return fmt.Errorf("db: set statement_timeout: %w", err)
		}
	}
	if hasRoleSQL {
		if _, err := br.Exec(); err != nil {
			return fmt.Errorf("db: %s: %w", spec.roleLabel, err)
		}
	}
	return nil
}

func (p *Pool) withRetry(ctx context.Context, maxRetries int, attempt func() error) error {
	var err error
	for i := 0; i <= maxRetries; i++ {
		err = attempt()
		if err == nil {
			return nil
		}
		p.checkRLSViolation(ctx, err)
		sqlState, retryable := retryableSQLState(err)
		if !retryable || ctx.Err() != nil {
			return err
		}
		if i == maxRetries {
			p.recordTxRetry(ctx, sqlState, outcomeExhausted)
			if p.logger != nil {
				p.logger.WarnContext(ctx, "db_tx_retry_exhausted",
					slog.String("pool", p.effectivePoolName()),
					slog.String("sql_state", sqlState),
					slog.Int("max_retries", maxRetries),
					slog.String("error", err.Error()),
				)
			}
			return err
		}
		p.recordTxRetry(ctx, sqlState, outcomeRetried)
		timer := time.NewTimer(retryBackoff(i))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return err
}

func retryableSQLState(err error) (string, bool) {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return "", false
	}
	if pgErr.Code == pgerrcode.SerializationFailure || pgErr.Code == pgerrcode.DeadlockDetected {
		return pgErr.Code, true
	}
	return "", false
}

func retryBackoff(attempt int) time.Duration {
	shift := min(attempt, maxRetryBackoffShft)
	d := min(baseRetryBackoff<<shift, maxRetryBackoff)
	half := d / 2
	return half + rand.N(half) //nolint:gosec // G404: non-cryptographic jitter for retry backoff
}

func toPgxTxOptions(opts *TxOptions, access pgx.TxAccessMode) pgx.TxOptions {
	res := pgx.TxOptions{AccessMode: access}
	if opts == nil {
		return res
	}
	switch opts.IsoLevel {
	case IsoDefault:
	case IsoReadCommitted:
		res.IsoLevel = pgx.ReadCommitted
	case IsoRepeatableRead:
		res.IsoLevel = pgx.RepeatableRead
	case IsoSerializable:
		res.IsoLevel = pgx.Serializable
	}
	return res
}

func resolveMaxRetries(opts *TxOptions) int {
	if opts == nil {
		return DefaultMaxRetries
	}
	if opts.DisableRetry {
		return 0
	}
	if opts.MaxRetries > 0 {
		return opts.MaxRetries
	}
	return DefaultMaxRetries
}
