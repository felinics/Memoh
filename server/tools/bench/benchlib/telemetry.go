package benchlib

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	topStatementsLimit       = 10
	riverDrainPollInterval   = 200 * time.Millisecond
	pgStatSettleDelay        = 40 * time.Millisecond
	pgStatClearSnapshotSQL   = "SELECT pg_stat_clear_snapshot()"
	pgStatForceNextFlushSQL  = "SELECT pg_stat_force_next_flush()"
	pgStatUserTablesQuerySQL = `
SELECT schemaname, relname, n_tup_ins, n_tup_upd, n_tup_del, n_dead_tup, n_tup_hot_upd, seq_scan
FROM pg_stat_user_tables
ORDER BY schemaname, relname`
	pgStatDatabaseQuerySQL = `
SELECT xact_commit, xact_rollback, blks_hit, blks_read, deadlocks, temp_files, temp_bytes
FROM pg_stat_database
WHERE datname = current_database()`
	pgStatStatementsQuerySQL = `
SELECT
  queryid,
  MIN(left(regexp_replace(query, '\s+', ' ', 'g'), 160)),
  SUM(calls)::bigint,
  SUM(total_exec_time),
  SUM(shared_blks_hit)::bigint,
  SUM(shared_blks_read)::bigint,
  SUM(rows)::bigint
FROM pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND toplevel = true
  AND query NOT ILIKE '%pg_stat_statements%'
  AND query NOT ILIKE '%pg_stat_user_tables%'
  AND query NOT ILIKE '%pg_stat_activity%'
GROUP BY queryid`
	pgIdleInTxQuerySQL = `
SELECT count(*)
FROM pg_stat_activity
WHERE datname = current_database()
  AND pid <> pg_backend_pid()
  AND state IN ('idle in transaction', 'idle in transaction (aborted)')`
	riverJobStatesQuerySQL = `
SELECT state::text, count(*)
FROM public.river_job
GROUP BY state`
	riverQueueLagQuerySQL = `
SELECT EXTRACT(EPOCH FROM (finalized_at - created_at)) * 1000000000.0
FROM public.river_job
WHERE state = 'completed'
  AND finalized_at IS NOT NULL
  AND created_at >= $1
  AND (cardinality($2::text[]) = 0 OR kind = ANY($2::text[]))`
	eventDeliveryLagQuerySQL = `
SELECT EXTRACT(EPOCH FROM (COALESCE(d.finalized_at, o.finalized_at) - o.created_at)) * 1000000000.0
FROM public.river_job o
LEFT JOIN public.river_job d
  ON d.kind = $3
 AND d.created_at >= $1
 AND d.args->>'event_id' = o.args->>'event_id'
WHERE o.kind = $2
  AND o.state = 'completed'
  AND o.finalized_at IS NOT NULL
  AND o.created_at >= $1
  AND (d.id IS NULL OR (d.state = 'completed' AND d.finalized_at IS NOT NULL))`
)

// ConfigFingerprint captures immutable environment, Go runtime, PostgreSQL 18 durability,
// and benchmark load parameters for reproducibility across runs.
type ConfigFingerprint struct {
	// GoVersion is runtime.Version().
	GoVersion string `json:"go_version"`
	// GOOS is runtime.GOOS.
	GOOS string `json:"goos"`
	// GOARCH is runtime.GOARCH.
	GOARCH string `json:"goarch"`
	// NumCPU is runtime.NumCPU().
	NumCPU int `json:"num_cpu"`
	// RaceEnabled reports whether the binary was compiled with -race.
	RaceEnabled bool `json:"race_enabled"`
	// Embedded reports whether the benchmark launched an in-process embedded stack.
	Embedded bool `json:"embedded"`
	// PGServerVersion is the PostgreSQL server_version setting.
	PGServerVersion string `json:"pg_server_version,omitzero"`
	// PGFsync is the PostgreSQL fsync GUC ("on" or "off").
	PGFsync string `json:"pg_fsync,omitzero"`
	// PGSynchronousCommit is the PostgreSQL synchronous_commit GUC.
	PGSynchronousCommit string `json:"pg_synchronous_commit,omitzero"`
	// PGSharedBuffers is the PostgreSQL shared_buffers GUC.
	PGSharedBuffers string `json:"pg_shared_buffers,omitzero"`
	// Tenants is the configured tenant count for the scenario or suite.
	Tenants int `json:"tenants"`
	// Rate is the target open-loop arrival rate in req/s.
	Rate float64 `json:"rate"`
	// Workers is the worker goroutine pool size.
	Workers int `json:"workers"`
	// Warmup is the formatted warmup duration.
	Warmup string `json:"warmup"`
	// Duration is the formatted steady-state duration.
	Duration string `json:"duration"`
	// Cooldown is the formatted cooldown duration.
	Cooldown string `json:"cooldown"`
	// ZipfS is the configured Zipfian exponent alpha.
	ZipfS float64 `json:"zipf_s"`
}

// StatementDelta summarizes one Top-10 pg_stat_statements entry across a benchmark window.
type StatementDelta struct {
	// QueryID is the PostgreSQL queryid hash.
	QueryID int64 `json:"query_id"`
	// Query is the normalized SQL excerpt (up to 160 characters).
	Query string `json:"query"`
	// Calls is the execution count delta.
	Calls int64 `json:"calls"`
	// TotalExecMS is the total execution time delta in milliseconds.
	TotalExecMS float64 `json:"total_exec_ms"`
	// MeanExecMS is the average execution time per call in milliseconds.
	MeanExecMS float64 `json:"mean_exec_ms"`
	// SharedBlksHit is the shared buffer hit delta.
	SharedBlksHit int64 `json:"shared_blks_hit"`
	// SharedBlksRead is the shared disk block read delta.
	SharedBlksRead int64 `json:"shared_blks_read"`
	// Rows is the total rows processed delta.
	Rows int64 `json:"rows"`
}

// DatabaseStatsDelta reports database-wide PG18 transaction, buffer, and deadlock deltas.
type DatabaseStatsDelta struct {
	// XactCommit is the committed transaction delta.
	XactCommit int64 `json:"xact_commit"`
	// XactRollback is the rolled-back transaction delta.
	XactRollback int64 `json:"xact_rollback"`
	// BlksHit is the buffer cache hit delta.
	BlksHit int64 `json:"blks_hit"`
	// BlksRead is the disk block read delta.
	BlksRead int64 `json:"blks_read"`
	// CacheHitRatio is blks_hit / (blks_hit + blks_read) across the window.
	CacheHitRatio float64 `json:"cache_hit_ratio"`
	// Deadlocks is the PostgreSQL server deadlock delta.
	Deadlocks int64 `json:"deadlocks"`
	// TempFiles is the temporary spill file count delta.
	TempFiles int64 `json:"temp_files"`
	// TempBytes is the temporary spill bytes delta.
	TempBytes int64 `json:"temp_bytes"`
}

// TableDelta summarizes per-table write amplification, dead tuples, HOT updates, and seq scans.
type TableDelta struct {
	// Schema is the PostgreSQL schema name.
	Schema string `json:"schema"`
	// Table is the PostgreSQL relation name.
	Table string `json:"table"`
	// Ins is the n_tup_ins delta.
	Ins int64 `json:"n_tup_ins"`
	// Upd is the n_tup_upd delta.
	Upd int64 `json:"n_tup_upd"`
	// Del is the n_tup_del delta.
	Del int64 `json:"n_tup_del"`
	// DeadTupEnd is the ending n_dead_tup estimate.
	DeadTupEnd int64 `json:"n_dead_tup"`
	// DeadTupDelta is the change in n_dead_tup across the window.
	DeadTupDelta int64 `json:"n_dead_tup_delta"`
	// HotUpd is the n_tup_hot_upd delta.
	HotUpd int64 `json:"n_tup_hot_upd"`
	// HotUpdateRatio is n_tup_hot_upd / n_tup_upd when updates occurred.
	HotUpdateRatio float64 `json:"hot_update_ratio"`
	// SeqScan is the seq_scan delta.
	SeqScan int64 `json:"seq_scan"`
}

// RiverJobSnapshot summarizes public.river_job counts grouped by River lifecycle state.
type RiverJobSnapshot struct {
	// Available is the count of jobs in state='available'.
	Available int64 `json:"available"`
	// Scheduled is the count of jobs in state='scheduled'.
	Scheduled int64 `json:"scheduled"`
	// Retryable is the count of jobs in state='retryable'.
	Retryable int64 `json:"retryable"`
	// Running is the count of jobs in state='running'.
	Running int64 `json:"running"`
	// Completed is the count of jobs in state='completed'.
	Completed int64 `json:"completed"`
	// Discarded is the count of dead-letter jobs in state='discarded'.
	Discarded int64 `json:"discarded"`
	// Cancelled is the count of jobs in state='cancelled'.
	Cancelled int64 `json:"cancelled"`
	// Pending is Available + Scheduled + Retryable.
	Pending int64 `json:"pending"`
}

// GoRuntimeDelta captures Go heap allocation, GC pause, and goroutine deltas for embedded runs.
type GoRuntimeDelta struct {
	// Enabled reports whether in-process Go runtime metrics were collected.
	Enabled bool `json:"enabled"`
	// GoroutinesBefore is runtime.NumGoroutine() before the scenario.
	GoroutinesBefore int `json:"goroutines_before"`
	// GoroutinesAfter is runtime.NumGoroutine() after cooldown.
	GoroutinesAfter int `json:"goroutines_after"`
	// GoroutineDelta is GoroutinesAfter - GoroutinesBefore.
	GoroutineDelta int `json:"goroutine_delta"`
	// HeapAllocBeforeBytes is HeapAlloc bytes before the scenario.
	HeapAllocBeforeBytes uint64 `json:"heap_alloc_before_bytes"`
	// HeapAllocAfterBytes is HeapAlloc bytes after cooldown.
	HeapAllocAfterBytes uint64 `json:"heap_alloc_after_bytes"`
	// TotalAllocDeltaBytes is cumulative allocated bytes during the scenario.
	TotalAllocDeltaBytes uint64 `json:"total_alloc_delta_bytes"`
	// NumGCDelta is the GC cycle count delta.
	NumGCDelta uint32 `json:"num_gc_delta"`
	// PauseTotalDeltaMS is total GC STW pause time delta in milliseconds.
	PauseTotalDeltaMS float64 `json:"pause_total_delta_ms"`
}

// TelemetryDelta aggregates PostgreSQL 18, River queue, and Go runtime deltas across one scenario.
type TelemetryDelta struct {
	// Database holds pg_stat_database deltas.
	Database DatabaseStatsDelta `json:"database"`
	// Tables holds non-zero pg_stat_user_tables deltas sorted by total writes descending.
	Tables []TableDelta `json:"tables,omitzero"`
	// TotalPGWrites is sum(n_tup_ins + n_tup_upd + n_tup_del) across all user tables.
	TotalPGWrites int64 `json:"total_pg_writes"`
	// TotalPGBlks is blks_hit + blks_read across the scenario window.
	TotalPGBlks int64 `json:"total_pg_blks"`
	// TopStatements holds Top-10 pg_stat_statements deltas by total execution time.
	TopStatements []StatementDelta `json:"top_statements,omitzero"`
	// PGStatStatementsNote explains when pg_stat_statements is unavailable.
	PGStatStatementsNote string `json:"pg_stat_statements_note,omitzero"`
	// IdleInTransaction is the count of lingering idle-in-transaction connections after cooldown.
	IdleInTransaction int64 `json:"idle_in_transaction"`
	// RiverJobs is the final public.river_job state snapshot after drain/cooldown.
	RiverJobs RiverJobSnapshot `json:"river_jobs"`
	// RiverCompletedDelta is the increase in completed River jobs during the scenario.
	RiverCompletedDelta int64 `json:"river_completed_delta"`
	// GoRuntime holds in-process Go runtime deltas when running embedded.
	GoRuntime GoRuntimeDelta `json:"go_runtime"`
}

// TelemetrySnapshot holds a point-in-time capture used to compute a TelemetryDelta.
type TelemetrySnapshot struct {
	capturedAt   time.Time
	db           dbStatsRaw
	tables       map[string]tableStatsRaw
	statements   map[int64]stmtStatsRaw
	hasStatStmts bool
	stmtNote     string
	river        RiverJobSnapshot
	goroutines   int
	mem          runtime.MemStats
	captureGo    bool
}

// TelemetryCollector queries PostgreSQL 18 system views, River job tables, and Go runtime stats.
type TelemetryCollector struct {
	pool      *pgxpool.Pool
	flushFn   func(context.Context) error
	captureGo bool
}

type dbStatsRaw struct {
	xactCommit   int64
	xactRollback int64
	blksHit      int64
	blksRead     int64
	deadlocks    int64
	tempFiles    int64
	tempBytes    int64
}

type tableStatsRaw struct {
	schema  string
	table   string
	ins     int64
	upd     int64
	del     int64
	dead    int64
	hotUpd  int64
	seqScan int64
}

type stmtStatsRaw struct {
	queryID        int64
	query          string
	calls          int64
	totalExecMS    float64
	sharedBlksHit  int64
	sharedBlksRead int64
	rows           int64
}

// NewTelemetryCollector opens a superuser/admin PostgreSQL connection pool for benchmark telemetry.
// Passing flushPools lets embedded runs flush backend pg_stat buffers before snapshots.
func NewTelemetryCollector(ctx context.Context, dsn string, captureGo bool, flushPools ...*db.Pool) (*TelemetryCollector, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("benchlib: telemetry collector requires a non-empty PostgreSQL DSN")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("benchlib: parse telemetry DSN: %w", err)
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("benchlib: open telemetry pool: %w", err)
	}
	if pingErr := pool.Ping(ctx); pingErr != nil {
		pool.Close()
		return nil, fmt.Errorf("benchlib: ping telemetry database: %w", pingErr)
	}
	tc := &TelemetryCollector{pool: pool, captureGo: captureGo}
	if len(flushPools) > 0 {
		poolsCopy := slices.Clone(flushPools)
		tc.flushFn = func(fCtx context.Context) error {
			return flushDBPoolStats(fCtx, poolsCopy)
		}
	}
	return tc, nil
}

// Close releases the underlying PostgreSQL pool owned by tc.
func (tc *TelemetryCollector) Close() {
	if tc != nil && tc.pool != nil {
		tc.pool.Close()
	}
}

// Pool exposes the underlying admin/superuser *pgxpool.Pool for domain-specific assertions.
func (tc *TelemetryCollector) Pool() *pgxpool.Pool {
	if tc == nil {
		return nil
	}
	return tc.pool
}

// SetFlushPools configures optional embedded runtime pools whose PG stats are flushed before snapshots.
func (tc *TelemetryCollector) SetFlushPools(pools ...*db.Pool) {
	if tc == nil {
		return
	}
	copied := slices.Clone(pools)
	tc.flushFn = func(ctx context.Context) error {
		return flushDBPoolStats(ctx, copied)
	}
}

// Fingerprint queries PG18 durability GUCs and merges them with Go runtime and CLI parameters.
func (tc *TelemetryCollector) Fingerprint(ctx context.Context, opts CLIOptions, tenants int) (ConfigFingerprint, error) {
	fp := ConfigFingerprint{
		GoVersion:   runtime.Version(),
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
		NumCPU:      runtime.NumCPU(),
		RaceEnabled: raceDetectorEnabled,
		Embedded:    opts.Embedded,
		Tenants:     tenants,
		Rate:        opts.Rate,
		Workers:     opts.Workers,
		Warmup:      opts.Warmup.String(),
		Duration:    opts.Duration.String(),
		Cooldown:    opts.Cooldown.String(),
		ZipfS:       opts.ZipfS,
	}
	if tc == nil || tc.pool == nil {
		return fp, nil
	}
	queries := []struct {
		sql  string
		dest *string
	}{
		{"SHOW server_version", &fp.PGServerVersion},
		{"SHOW fsync", &fp.PGFsync},
		{"SHOW synchronous_commit", &fp.PGSynchronousCommit},
		{"SHOW shared_buffers", &fp.PGSharedBuffers},
	}
	for _, q := range queries {
		if err := tc.pool.QueryRow(ctx, q.sql).Scan(q.dest); err != nil {
			return fp, fmt.Errorf("benchlib: %s: %w", q.sql, err)
		}
	}
	return fp, nil
}

// Capture captures a point-in-time PG18 + River + Go runtime telemetry snapshot.
func (tc *TelemetryCollector) Capture(ctx context.Context) (TelemetrySnapshot, error) {
	if tc == nil || tc.pool == nil {
		return TelemetrySnapshot{}, errors.New("benchlib: telemetry collector is not initialized")
	}
	if tc.flushFn != nil {
		_ = tc.flushFn(ctx)
	}
	conn, err := tc.pool.Acquire(ctx)
	if err != nil {
		return TelemetrySnapshot{}, fmt.Errorf("benchlib: acquire telemetry conn: %w", err)
	}
	defer conn.Release()

	if _, clearErr := conn.Exec(ctx, pgStatClearSnapshotSQL); clearErr != nil {
		return TelemetrySnapshot{}, fmt.Errorf("benchlib: clear pg_stat snapshot: %w", clearErr)
	}
	snap := TelemetrySnapshot{capturedAt: time.Now().UTC(), captureGo: tc.captureGo}
	if snap.db, err = queryDBStats(ctx, conn.Conn()); err != nil {
		return TelemetrySnapshot{}, err
	}
	if snap.tables, err = queryTableStats(ctx, conn.Conn()); err != nil {
		return TelemetrySnapshot{}, err
	}
	snap.statements, snap.hasStatStmts, snap.stmtNote = queryStatementStats(ctx, conn.Conn())
	if snap.river, err = queryRiverSnapshot(ctx, conn.Conn()); err != nil {
		return TelemetrySnapshot{}, err
	}
	if tc.captureGo {
		snap.goroutines = runtime.NumGoroutine()
		runtime.ReadMemStats(&snap.mem)
	}
	return snap, nil
}

// Diff computes a TelemetryDelta between before and after and checks lingering idle-in-transaction backends.
func (tc *TelemetryCollector) Diff(ctx context.Context, before, after TelemetrySnapshot) (TelemetryDelta, error) {
	idleInTx, err := tc.CountIdleInTransaction(ctx)
	if err != nil {
		return TelemetryDelta{}, err
	}
	dbDelta := diffDBStats(before.db, after.db)
	tables, totalWrites := diffTableStats(before.tables, after.tables)
	topStmts, stmtNote := diffStatementStats(before, after)

	return TelemetryDelta{
		Database:             dbDelta,
		Tables:               tables,
		TotalPGWrites:        totalWrites,
		TotalPGBlks:          dbDelta.BlksHit + dbDelta.BlksRead,
		TopStatements:        topStmts,
		PGStatStatementsNote: stmtNote,
		IdleInTransaction:    idleInTx,
		RiverJobs:            after.river,
		RiverCompletedDelta:  after.river.Completed - before.river.Completed,
		GoRuntime:            diffGoRuntime(before, after),
	}, nil
}

// CountIdleInTransaction returns the current number of PostgreSQL sessions stuck idle in transaction.
func (tc *TelemetryCollector) CountIdleInTransaction(ctx context.Context) (int64, error) {
	var count int64
	if err := tc.pool.QueryRow(ctx, pgIdleInTxQuerySQL).Scan(&count); err != nil {
		return 0, fmt.Errorf("benchlib: count idle in transaction: %w", err)
	}
	return count, nil
}

// RiverSnapshot queries the current public.river_job state distribution.
func (tc *TelemetryCollector) RiverSnapshot(ctx context.Context) (RiverJobSnapshot, error) {
	conn, err := tc.pool.Acquire(ctx)
	if err != nil {
		return RiverJobSnapshot{}, fmt.Errorf("benchlib: acquire conn for river snapshot: %w", err)
	}
	defer conn.Release()
	return queryRiverSnapshot(ctx, conn.Conn())
}

// WaitRiverDrain polls public.river_job until pending and running jobs reach 0 or maxWait expires.
func (tc *TelemetryCollector) WaitRiverDrain(ctx context.Context, maxWait time.Duration) (RiverJobSnapshot, error) {
	deadline := time.Now().Add(maxWait)
	for {
		snap, err := tc.RiverSnapshot(ctx)
		if err != nil {
			return RiverJobSnapshot{}, err
		}
		if snap.Pending == 0 && snap.Running == 0 {
			return snap, nil
		}
		if time.Now().After(deadline) {
			return snap, nil
		}
		if err := SleepContext(ctx, riverDrainPollInterval); err != nil {
			return snap, err
		}
	}
}

// QueryRiverQueueLag computes an HdrHistogram summary of finalized_at - created_at for completed River jobs
// created at or after since matching kinds (or all kinds when kinds is empty).
func (tc *TelemetryCollector) QueryRiverQueueLag(ctx context.Context, since time.Time, kinds ...string) (LatencySummary, error) {
	if kinds == nil {
		kinds = []string{}
	}
	rows, err := tc.pool.Query(ctx, riverQueueLagQuerySQL, since.UTC(), kinds)
	if err != nil {
		return LatencySummary{}, fmt.Errorf("benchlib: query river queue lag: %w", err)
	}
	defer rows.Close()

	return scanLagHistogram(rows, "river queue lag")
}

// QueryEventDeliveryLag computes an HdrHistogram summary of end-to-end event delivery lag from outbox
// creation to completion for events published at or after since, covering both 1-hop inline execution on
// outboxKind and 2-hop fan-out completion on deliverKind.
func (tc *TelemetryCollector) QueryEventDeliveryLag(
	ctx context.Context,
	since time.Time,
	outboxKind string,
	deliverKind string,
) (LatencySummary, error) {
	rows, err := tc.pool.Query(ctx, eventDeliveryLagQuerySQL, since.UTC(), outboxKind, deliverKind)
	if err != nil {
		return LatencySummary{}, fmt.Errorf("benchlib: query event delivery lag: %w", err)
	}
	defer rows.Close()

	return scanLagHistogram(rows, "event delivery lag")
}

func scanLagHistogram(rows pgx.Rows, label string) (LatencySummary, error) {
	hist := NewHdrHistogram()
	for rows.Next() {
		var lagNS float64
		if scanErr := rows.Scan(&lagNS); scanErr != nil {
			return LatencySummary{}, fmt.Errorf("benchlib: scan %s: %w", label, scanErr)
		}
		hist.RecordValue(max(int64(lagNS), 0))
	}
	if err := rows.Err(); err != nil {
		return LatencySummary{}, fmt.Errorf("benchlib: iterate %s: %w", label, err)
	}
	return hist.Summary(), nil
}

func flushDBPoolStats(ctx context.Context, pools []*db.Pool) error {
	for _, pool := range pools {
		if pool == nil || pool.RawPool() == nil {
			continue
		}
		conns := pool.RawPool().AcquireAllIdle(ctx)
		for _, conn := range conns {
			_, _ = conn.Exec(ctx, pgStatForceNextFlushSQL)
			conn.Release()
		}
	}
	return SleepContext(ctx, pgStatSettleDelay)
}

func queryDBStats(ctx context.Context, conn *pgx.Conn) (dbStatsRaw, error) {
	var out dbStatsRaw
	err := conn.QueryRow(ctx, pgStatDatabaseQuerySQL).Scan(
		&out.xactCommit,
		&out.xactRollback,
		&out.blksHit,
		&out.blksRead,
		&out.deadlocks,
		&out.tempFiles,
		&out.tempBytes,
	)
	if err != nil {
		return dbStatsRaw{}, fmt.Errorf("benchlib: query pg_stat_database: %w", err)
	}
	return out, nil
}

func queryTableStats(ctx context.Context, conn *pgx.Conn) (map[string]tableStatsRaw, error) {
	rows, err := conn.Query(ctx, pgStatUserTablesQuerySQL)
	if err != nil {
		return nil, fmt.Errorf("benchlib: query pg_stat_user_tables: %w", err)
	}
	defer rows.Close()

	out := make(map[string]tableStatsRaw)
	for rows.Next() {
		var r tableStatsRaw
		if scanErr := rows.Scan(&r.schema, &r.table, &r.ins, &r.upd, &r.del, &r.dead, &r.hotUpd, &r.seqScan); scanErr != nil {
			return nil, fmt.Errorf("benchlib: scan pg_stat_user_tables: %w", scanErr)
		}
		out[r.schema+"."+r.table] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("benchlib: iterate pg_stat_user_tables: %w", err)
	}
	return out, nil
}

func queryStatementStats(ctx context.Context, conn *pgx.Conn) (map[int64]stmtStatsRaw, bool, string) {
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_statements')`).Scan(&exists); err != nil || !exists {
		return nil, false, "pg_stat_statements extension not installed"
	}
	rows, err := conn.Query(ctx, pgStatStatementsQuerySQL)
	if err != nil {
		return nil, false, "pg_stat_statements unavailable: " + err.Error()
	}
	defer rows.Close()

	out := make(map[int64]stmtStatsRaw)
	for rows.Next() {
		var r stmtStatsRaw
		if scanErr := rows.Scan(&r.queryID, &r.query, &r.calls, &r.totalExecMS, &r.sharedBlksHit, &r.sharedBlksRead, &r.rows); scanErr != nil {
			return nil, false, "pg_stat_statements scan failed: " + scanErr.Error()
		}
		prev := out[r.queryID]
		if prev.query == "" {
			prev.queryID = r.queryID
			prev.query = r.query
		}
		prev.calls += r.calls
		prev.totalExecMS += r.totalExecMS
		prev.sharedBlksHit += r.sharedBlksHit
		prev.sharedBlksRead += r.sharedBlksRead
		prev.rows += r.rows
		out[r.queryID] = prev
	}
	if err := rows.Err(); err != nil {
		return nil, false, "pg_stat_statements iterate failed: " + err.Error()
	}
	return out, true, ""
}

func queryRiverSnapshot(ctx context.Context, conn *pgx.Conn) (RiverJobSnapshot, error) {
	rows, err := conn.Query(ctx, riverJobStatesQuerySQL)
	if err != nil {
		return RiverJobSnapshot{}, fmt.Errorf("benchlib: query public.river_job: %w", err)
	}
	defer rows.Close()

	var snap RiverJobSnapshot
	for rows.Next() {
		var (
			state string
			cnt   int64
		)
		if scanErr := rows.Scan(&state, &cnt); scanErr != nil {
			return RiverJobSnapshot{}, fmt.Errorf("benchlib: scan river_job state: %w", scanErr)
		}
		assignRiverStateCount(&snap, state, cnt)
	}
	if err := rows.Err(); err != nil {
		return RiverJobSnapshot{}, fmt.Errorf("benchlib: iterate river_job states: %w", err)
	}
	snap.Pending = snap.Available + snap.Scheduled + snap.Retryable
	return snap, nil
}

func assignRiverStateCount(snap *RiverJobSnapshot, state string, cnt int64) {
	switch state {
	case "available":
		snap.Available = cnt
	case "scheduled":
		snap.Scheduled = cnt
	case "retryable":
		snap.Retryable = cnt
	case "running":
		snap.Running = cnt
	case "completed":
		snap.Completed = cnt
	case "discarded":
		snap.Discarded = cnt
	case "cancelled":
		snap.Cancelled = cnt
	}
}

func diffDBStats(before, after dbStatsRaw) DatabaseStatsDelta {
	hit := max(after.blksHit-before.blksHit, 0)
	read := max(after.blksRead-before.blksRead, 0)
	ratio := 0.0
	if total := hit + read; total > 0 {
		ratio = round3(float64(hit) / float64(total))
	}
	return DatabaseStatsDelta{
		XactCommit:    after.xactCommit - before.xactCommit,
		XactRollback:  after.xactRollback - before.xactRollback,
		BlksHit:       hit,
		BlksRead:      read,
		CacheHitRatio: ratio,
		Deadlocks:     after.deadlocks - before.deadlocks,
		TempFiles:     after.tempFiles - before.tempFiles,
		TempBytes:     after.tempBytes - before.tempBytes,
	}
}

func diffTableStats(before, after map[string]tableStatsRaw) ([]TableDelta, int64) {
	var (
		deltas      []TableDelta
		totalWrites int64
	)
	for key, a := range after {
		b := before[key]
		d := TableDelta{
			Schema:       a.schema,
			Table:        a.table,
			Ins:          a.ins - b.ins,
			Upd:          a.upd - b.upd,
			Del:          a.del - b.del,
			DeadTupEnd:   a.dead,
			DeadTupDelta: a.dead - b.dead,
			HotUpd:       a.hotUpd - b.hotUpd,
			SeqScan:      a.seqScan - b.seqScan,
		}
		if d.Upd > 0 {
			d.HotUpdateRatio = round3(float64(d.HotUpd) / float64(d.Upd))
		}
		writes := d.Ins + d.Upd + d.Del
		totalWrites += writes
		if writes != 0 || d.SeqScan != 0 || d.DeadTupDelta != 0 {
			deltas = append(deltas, d)
		}
	}
	slices.SortFunc(deltas, func(a, b TableDelta) int {
		wa := a.Ins + a.Upd + a.Del
		wb := b.Ins + b.Upd + b.Del
		if wa != wb {
			if wb > wa {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Schema+"."+a.Table, b.Schema+"."+b.Table)
	})
	return deltas, totalWrites
}

func diffStatementStats(before, after TelemetrySnapshot) ([]StatementDelta, string) {
	if !after.hasStatStmts {
		return nil, after.stmtNote
	}
	var deltas []StatementDelta
	for qid, a := range after.statements {
		b := before.statements[qid]
		calls := a.calls - b.calls
		if calls <= 0 {
			continue
		}
		totalMS := max(a.totalExecMS-b.totalExecMS, 0)
		deltas = append(deltas, StatementDelta{
			QueryID:        qid,
			Query:          a.query,
			Calls:          calls,
			TotalExecMS:    round3(totalMS),
			MeanExecMS:     round3(totalMS / float64(calls)),
			SharedBlksHit:  a.sharedBlksHit - b.sharedBlksHit,
			SharedBlksRead: a.sharedBlksRead - b.sharedBlksRead,
			Rows:           a.rows - b.rows,
		})
	}
	slices.SortFunc(deltas, func(a, b StatementDelta) int {
		if a.TotalExecMS != b.TotalExecMS {
			if b.TotalExecMS > a.TotalExecMS {
				return 1
			}
			return -1
		}
		return int(b.Calls - a.Calls)
	})
	if len(deltas) > topStatementsLimit {
		deltas = deltas[:topStatementsLimit]
	}
	return deltas, ""
}

func diffGoRuntime(before, after TelemetrySnapshot) GoRuntimeDelta {
	if !after.captureGo {
		return GoRuntimeDelta{}
	}
	var totalAllocDelta uint64
	if after.mem.TotalAlloc >= before.mem.TotalAlloc {
		totalAllocDelta = after.mem.TotalAlloc - before.mem.TotalAlloc
	}
	var pauseDeltaNS uint64
	if after.mem.PauseTotalNs >= before.mem.PauseTotalNs {
		pauseDeltaNS = after.mem.PauseTotalNs - before.mem.PauseTotalNs
	}
	return GoRuntimeDelta{
		Enabled:              true,
		GoroutinesBefore:     before.goroutines,
		GoroutinesAfter:      after.goroutines,
		GoroutineDelta:       after.goroutines - before.goroutines,
		HeapAllocBeforeBytes: before.mem.HeapAlloc,
		HeapAllocAfterBytes:  after.mem.HeapAlloc,
		TotalAllocDeltaBytes: totalAllocDelta,
		NumGCDelta:           after.mem.NumGC - before.mem.NumGC,
		PauseTotalDeltaMS:    round3(float64(pauseDeltaNS) / float64(time.Millisecond)),
	}
}
