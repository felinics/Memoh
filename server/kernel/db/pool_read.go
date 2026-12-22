package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	beginReadOnlySQL               = "BEGIN READ ONLY"
	beginReadCommittedReadOnlySQL  = "BEGIN ISOLATION LEVEL READ COMMITTED, READ ONLY"
	beginRepeatableReadReadOnlySQL = "BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY"
	beginSerializableReadOnlySQL   = "BEGIN ISOLATION LEVEL SERIALIZABLE, READ ONLY"
	commitReadOnlySQL              = "COMMIT"
	rollbackReadOnlySQL            = "ROLLBACK"
)

type (
	singleReadDBTX struct {
		pool      *Pool
		pgxOpts   pgx.TxOptions
		snap      *scopedGUCSnapshot
		spec      scopedTxSpec
		used      bool
		openRows  *singleReadRows
		finishErr error
	}

	singleReadRow struct {
		d    *singleReadDBTX
		qCtx context.Context
		sql  string
		args []any
		done bool
	}

	singleReadRows struct {
		pgx.Rows
		br              pgx.BatchResults
		conn            *pgxpool.Conn
		baseCtx         context.Context
		rollbackTimeout time.Duration
		closed          bool
		finishErr       error
	}

	deferredReadDBTX struct {
		pool     *Pool
		pgxOpts  pgx.TxOptions
		snap     *scopedGUCSnapshot
		spec     scopedTxSpec
		pgxTx    pgx.Tx
		openRows *deferredReadRows
		openBR   *trackedBatchResults
	}

	deferredReadRow struct {
		d    *deferredReadDBTX
		qCtx context.Context
		sql  string
		args []any
	}

	deferredReadRows struct {
		pgx.Rows
		br       pgx.BatchResults
		closed   bool
		closeErr error
	}

	trackedBatchResults struct {
		pgx.BatchResults
		parent   *deferredReadDBTX
		closed   bool
		closeErr error
	}

	errRow struct {
		err error
	}

	errBatchResults struct {
		err error
	}
)

func readOnlyBeginSQL(iso pgx.TxIsoLevel) string {
	switch iso {
	case pgx.ReadCommitted:
		return beginReadCommittedReadOnlySQL
	case pgx.RepeatableRead:
		return beginRepeatableReadReadOnlySQL
	case pgx.Serializable:
		return beginSerializableReadOnlySQL
	default:
		return beginReadOnlySQL
	}
}

func (p *Pool) withinScopedRead(
	ctx context.Context,
	spec scopedTxSpec,
	run func(txCtx context.Context, dbtx raw.BatchDBTX) error,
) error {
	return p.runScopedReadSpan(ctx, spec, func(trackedCtx, txCtx context.Context, pgxOpts pgx.TxOptions, snap *scopedGUCSnapshot) error {
		return p.runDeferredReadAttempt(trackedCtx, txCtx, pgxOpts, snap, spec, func(dbtx raw.BatchDBTX) error {
			return run(txCtx, dbtx)
		})
	})
}

func (p *Pool) withinScopedSingleRead(
	ctx context.Context,
	spec scopedTxSpec,
	run func(txCtx context.Context, dbtx raw.BatchDBTX) error,
) error {
	return p.runScopedReadSpan(ctx, spec, func(_, txCtx context.Context, pgxOpts pgx.TxOptions, snap *scopedGUCSnapshot) error {
		return p.runSingleReadAttempt(pgxOpts, snap, spec, func(dbtx raw.BatchDBTX) error {
			return run(txCtx, dbtx)
		})
	})
}

func (p *Pool) runScopedReadSpan(
	ctx context.Context,
	spec scopedTxSpec,
	attempt func(trackedCtx, txCtx context.Context, pgxOpts pgx.TxOptions, snap *scopedGUCSnapshot) error,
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
		return attempt(trackedCtx, txCtx, pgxOpts, snap)
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

// runSingleReadAttempt runs a strictly single-statement READ ONLY scoped query in a single DB round trip:
// BEGIN READ ONLY + set_config (+ optional timeout/role) + <query> + COMMIT.
func (p *Pool) runSingleReadAttempt(
	pgxOpts pgx.TxOptions,
	snap *scopedGUCSnapshot,
	spec scopedTxSpec,
	body func(dbtx raw.BatchDBTX) error,
) error {
	d := &singleReadDBTX{
		pool:    p,
		pgxOpts: pgxOpts,
		snap:    snap,
		spec:    spec,
	}
	defer d.cleanup()

	if err := body(d); err != nil {
		return err
	}
	d.cleanup()
	return d.finishErr
}

func (d *singleReadDBTX) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if d.used {
		return pgconn.CommandTag{}, ErrSingleQueryReadExceeded
	}
	d.used = true

	conn, err := d.pool.pool.Acquire(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer releaseSingleReadConn(ctx, conn, d.pool.rollbackTimeout)

	batch, hasStmtTimeout, hasRoleSQL := d.buildBatch(sql, args)
	br := conn.SendBatch(ctx, &batch)
	defer func() { _ = br.Close() }()

	if setupErr := drainScopedSetupBatch(br, d.spec, hasStmtTimeout, hasRoleSQL); setupErr != nil {
		return pgconn.CommandTag{}, setupErr
	}
	ct, execErr := br.Exec()
	if execErr != nil {
		return ct, execErr
	}
	return ct, drainSingleReadCommit(br)
}

func (d *singleReadDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if d.used {
		return errRow{err: ErrSingleQueryReadExceeded}
	}
	d.used = true
	return &singleReadRow{d: d, qCtx: ctx, sql: sql, args: args}
}

func (d *singleReadDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if d.used {
		return nil, ErrSingleQueryReadExceeded
	}
	d.used = true

	conn, err := d.pool.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	batch, hasStmtTimeout, hasRoleSQL := d.buildBatch(sql, args)
	br := conn.SendBatch(ctx, &batch)
	if setupErr := drainScopedSetupBatch(br, d.spec, hasStmtTimeout, hasRoleSQL); setupErr != nil {
		_ = br.Close()
		releaseSingleReadConn(ctx, conn, d.pool.rollbackTimeout)
		return nil, setupErr
	}
	rows, qErr := br.Query()
	if qErr != nil {
		_ = br.Close()
		releaseSingleReadConn(ctx, conn, d.pool.rollbackTimeout)
		return nil, qErr
	}
	wrapped := &singleReadRows{
		Rows:            rows,
		br:              br,
		conn:            conn,
		baseCtx:         ctx,
		rollbackTimeout: d.pool.rollbackTimeout,
	}
	d.openRows = wrapped
	return wrapped, nil
}

// SendBatch rejects pipelined batches on single-statement read handles; callers needing multi-statement batches must use Within*Read.
func (d *singleReadDBTX) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	return errBatchResults{err: ErrSingleQueryReadExceeded}
}

func (d *singleReadDBTX) cleanup() {
	if d.openRows == nil {
		return
	}
	d.openRows.Close()
	if d.finishErr == nil {
		d.finishErr = d.openRows.Err()
	}
	d.openRows = nil
}

func (d *singleReadDBTX) buildBatch(sql string, args []any) (pgx.Batch, bool, bool) {
	var batch pgx.Batch
	batch.Queue(readOnlyBeginSQL(d.pgxOpts.IsoLevel))
	hasStmtTimeout, hasRoleSQL := appendScopedSetupQueries(&batch, d.snap, d.spec)
	batch.Queue(sql, args...)
	batch.Queue(commitReadOnlySQL)
	return batch, hasStmtTimeout, hasRoleSQL
}

func (r *singleReadRow) Scan(dest ...any) error {
	if r.done {
		return ErrSingleQueryReadExceeded
	}
	r.done = true

	conn, err := r.d.pool.pool.Acquire(r.qCtx)
	if err != nil {
		return err
	}
	defer releaseSingleReadConn(r.qCtx, conn, r.d.pool.rollbackTimeout)

	batch, hasStmtTimeout, hasRoleSQL := r.d.buildBatch(r.sql, r.args)
	br := conn.SendBatch(r.qCtx, &batch)
	defer func() { _ = br.Close() }()

	if setupErr := drainScopedSetupBatch(br, r.d.spec, hasStmtTimeout, hasRoleSQL); setupErr != nil {
		return setupErr
	}
	scanErr := br.QueryRow().Scan(dest...)
	if scanErr == nil || errors.Is(scanErr, pgx.ErrNoRows) {
		if commitErr := drainSingleReadCommit(br); commitErr != nil {
			return commitErr
		}
		return scanErr
	}
	return scanErr
}

func (r *singleReadRows) Next() bool {
	if r.closed {
		return false
	}
	if r.Rows.Next() {
		return true
	}
	r.finish()
	return false
}

func (r *singleReadRows) Close() {
	r.finish()
}

func (r *singleReadRows) Err() error {
	if err := r.Rows.Err(); err != nil {
		return err
	}
	return r.finishErr
}

func (r *singleReadRows) finish() {
	if r.closed {
		return
	}
	r.closed = true
	r.Rows.Close()
	r.finishBatch(r.Rows.Err())
	releaseSingleReadConn(r.baseCtx, r.conn, r.rollbackTimeout)
	r.conn = nil
}

func (r *singleReadRows) finishBatch(rowsErr error) {
	if r.br == nil {
		return
	}
	br := r.br
	r.br = nil
	if rowsErr != nil {
		_ = br.Close()
		return
	}
	r.finishErr = drainSingleReadCommit(br)
}

func drainSingleReadCommit(br pgx.BatchResults) error {
	ct, commitErr := br.Exec()
	closeErr := br.Close()
	if commitErr != nil {
		return commitErr
	}
	if ct.String() == rollbackReadOnlySQL {
		return pgx.ErrTxCommitRollback
	}
	return closeErr
}

func releaseSingleReadConn(ctx context.Context, conn *pgxpool.Conn, rollbackTimeout time.Duration) {
	if conn == nil {
		return
	}
	pgConn := conn.Conn()
	if pgConn != nil && !pgConn.IsClosed() && pgConn.PgConn().TxStatus() != 'I' {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		_, _ = conn.Exec(rbCtx, rollbackReadOnlySQL)
		cancel()
	}
	conn.Release()
}

// runDeferredReadAttempt pipelines BEGIN READ ONLY + set_config (+ optional timeout/role)
// together with the callback's first SQL statement (or batch) in a single round trip,
// keeping the transaction open for any subsequent queries before committing.
func (p *Pool) runDeferredReadAttempt(
	baseCtx context.Context,
	txCtx context.Context,
	pgxOpts pgx.TxOptions,
	snap *scopedGUCSnapshot,
	spec scopedTxSpec,
	body func(dbtx raw.BatchDBTX) error,
) (retErr error) {
	d := &deferredReadDBTX{
		pool:    p,
		pgxOpts: pgxOpts,
		snap:    snap,
		spec:    spec,
	}
	committed := false
	defer func() {
		if closeErr := d.closePending(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
		if !committed && d.pgxTx != nil {
			retErr = p.rollbackAttemptTx(baseCtx, d.pgxTx, retErr)
		}
	}()

	if err := body(d); err != nil {
		return err
	}
	if closeErr := d.closePending(); closeErr != nil {
		return closeErr
	}
	if d.pgxTx == nil {
		return nil
	}
	if err := d.pgxTx.Commit(txCtx); err != nil {
		return err
	}
	committed = true
	return nil
}

func (d *deferredReadDBTX) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if d.pgxTx != nil {
		return d.pgxTx.Exec(ctx, sql, args...)
	}
	br, err := d.startWithBatch(ctx, []*pgx.QueuedQuery{{SQL: sql, Arguments: args}})
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	ct, execErr := br.Exec()
	closeErr := br.Close()
	if execErr != nil {
		return ct, execErr
	}
	return ct, closeErr
}

func (d *deferredReadDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if d.pgxTx != nil {
		return d.pgxTx.QueryRow(ctx, sql, args...)
	}
	return &deferredReadRow{d: d, qCtx: ctx, sql: sql, args: args}
}

func (d *deferredReadDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if d.pgxTx != nil {
		return d.pgxTx.Query(ctx, sql, args...)
	}
	br, err := d.startWithBatch(ctx, []*pgx.QueuedQuery{{SQL: sql, Arguments: args}})
	if err != nil {
		return nil, err
	}
	rows, qErr := br.Query()
	if qErr != nil {
		_ = br.Close()
		return nil, qErr
	}
	wrapped := &deferredReadRows{Rows: rows, br: br}
	d.openRows = wrapped
	return wrapped, nil
}

// SendBatch pipelines userBatch together with BEGIN READ ONLY and scope setup when called as the
// first operation on this deferred read transaction, or forwards directly to the open pgx.Tx otherwise.
func (d *deferredReadDBTX) SendBatch(ctx context.Context, userBatch *pgx.Batch) pgx.BatchResults {
	if d.pgxTx != nil {
		return d.pgxTx.SendBatch(ctx, userBatch)
	}
	var extra []*pgx.QueuedQuery
	if userBatch != nil {
		extra = userBatch.QueuedQueries
	}
	br, err := d.startWithBatch(ctx, extra)
	if err != nil {
		return errBatchResults{err: err}
	}
	tracked := &trackedBatchResults{BatchResults: br, parent: d}
	d.openBR = tracked
	return tracked
}

func (d *deferredReadDBTX) closePending() error {
	var outErr error
	if d.openRows != nil {
		d.openRows.Close()
		if err := d.openRows.Err(); err != nil {
			outErr = err
		}
		d.openRows = nil
	}
	if d.openBR != nil {
		if err := d.openBR.Close(); err != nil && outErr == nil {
			outErr = err
		}
		d.openBR = nil
	}
	return outErr
}

func (d *deferredReadDBTX) startWithBatch(ctx context.Context, extra []*pgx.QueuedQuery) (pgx.BatchResults, error) {
	batch, hasStmtTimeout, hasRoleSQL := buildScopedSetupBatch(d.pgxOpts, d.snap, d.spec)
	batch.QueuedQueries = append(batch.QueuedQueries, extra...)
	br := d.pool.pool.SendBatch(ctx, &batch)
	d.pgxTx = br.Tx()
	if setupErr := drainScopedSetupBatch(br, d.spec, hasStmtTimeout, hasRoleSQL); setupErr != nil {
		_ = br.Close()
		return nil, setupErr
	}
	if d.pgxTx == nil {
		closeErr := br.Close()
		if closeErr != nil {
			return nil, fmt.Errorf("db: %s: %w", d.spec.setupLabel, closeErr)
		}
		return nil, fmt.Errorf("db: %s: missing pipelined transaction handle", d.spec.setupLabel)
	}
	return br, nil
}

func (r *deferredReadRow) Scan(dest ...any) error {
	if r.d.pgxTx != nil {
		return r.d.pgxTx.QueryRow(r.qCtx, r.sql, r.args...).Scan(dest...)
	}
	br, err := r.d.startWithBatch(r.qCtx, []*pgx.QueuedQuery{{SQL: r.sql, Arguments: r.args}})
	if err != nil {
		return err
	}
	scanErr := br.QueryRow().Scan(dest...)
	closeErr := br.Close()
	if scanErr != nil {
		return scanErr
	}
	return closeErr
}

func (r *deferredReadRows) Next() bool {
	if r.closed {
		return false
	}
	if r.Rows.Next() {
		return true
	}
	r.finish()
	return false
}

func (r *deferredReadRows) Close() {
	r.finish()
}

func (r *deferredReadRows) Err() error {
	if err := r.Rows.Err(); err != nil {
		return err
	}
	return r.closeErr
}

func (r *deferredReadRows) finish() {
	if r.closed {
		return
	}
	r.closed = true
	r.Rows.Close()
	if r.br != nil {
		if err := r.br.Close(); err != nil && r.Rows.Err() == nil {
			r.closeErr = err
		}
		r.br = nil
	}
}

func (t *trackedBatchResults) Close() error {
	if t.closed {
		return t.closeErr
	}
	t.closed = true
	if t.parent != nil && t.parent.openBR == t {
		t.parent.openBR = nil
	}
	t.closeErr = t.BatchResults.Close()
	return t.closeErr
}

func (r errRow) Scan(...any) error { return r.err }

func (e errBatchResults) Exec() (pgconn.CommandTag, error) { return pgconn.CommandTag{}, e.err }
func (e errBatchResults) Query() (pgx.Rows, error)         { return nil, e.err }
func (e errBatchResults) QueryRow() pgx.Row                { return errRow(e) }
func (e errBatchResults) Close() error                     { return e.err }
func (e errBatchResults) Tx() pgx.Tx                       { return nil }
