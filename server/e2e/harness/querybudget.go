package harness

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

// Canonical OpenTelemetry span names emitted by kernel/db transaction runners.
const (
	// SpanWithinTenantTx is the span name recorded by db.Pool.WithinTenantTx.
	SpanWithinTenantTx = "db.WithinTenantTx"
	// SpanWithinTenantRead is the span name recorded by db.Pool.WithinTenantRead.
	SpanWithinTenantRead = "db.WithinTenantRead"
	// SpanWithinGlobalTx is the span name recorded by db.Pool.WithinGlobalTx.
	SpanWithinGlobalTx = "db.WithinGlobalTx"
	// SpanWithinGlobalRead is the span name recorded by db.Pool.WithinGlobalRead.
	SpanWithinGlobalRead = "db.WithinGlobalRead"
	// SpanWithinActorRead is the span name recorded by db.Pool.WithinActorRead.
	SpanWithinActorRead = "db.WithinActorRead"
	// SpanWithinSystemRead is the span name recorded by db.Pool.WithinSystemRead.
	SpanWithinSystemRead = "db.WithinSystemRead"
)

const (
	otelPGXScopeName         = "github.com/exaring/otelpgx"
	kernelDBScopeName        = "github.com/felinics/memoh/v2/server/kernel/db"
	spanAttrTenantID         = attribute.Key("tenant.id")
	pgStatClearSnapshotSQL   = "SELECT pg_stat_clear_snapshot()"
	pgStatForceNextFlushSQL  = "SELECT pg_stat_force_next_flush()"
	pgStatUserTablesQuerySQL = `
SELECT schemaname, relname, n_tup_ins, n_tup_upd, n_tup_del, n_tup_hot_upd, seq_scan
FROM pg_stat_user_tables
ORDER BY schemaname, relname`
	pgStatSettleWait = 25 * time.Millisecond
)

// TableStats holds cumulative tuple write and sequential scan counters from pg_stat_user_tables.
type TableStats struct {
	// SchemaName is the PostgreSQL schema containing the table.
	SchemaName string
	// RelName is the PostgreSQL table name.
	RelName string
	// Ins is the cumulative n_tup_ins counter.
	Ins int64
	// Upd is the cumulative n_tup_upd counter.
	Upd int64
	// Del is the cumulative n_tup_del counter.
	Del int64
	// HotUpd is the cumulative n_tup_hot_upd counter.
	HotUpd int64
	// SeqScan is the cumulative seq_scan counter.
	SeqScan int64
}

// TableWriteDelta records the change in pg_stat_user_tables counters for one table across a measured action.
type TableWriteDelta struct {
	// SchemaName is the PostgreSQL schema containing the table.
	SchemaName string
	// RelName is the PostgreSQL table name.
	RelName string
	// Ins is the delta of n_tup_ins.
	Ins int64
	// Upd is the delta of n_tup_upd.
	Upd int64
	// Del is the delta of n_tup_del.
	Del int64
	// HotUpd is the delta of n_tup_hot_upd.
	HotUpd int64
	// SeqScan is the delta of seq_scan.
	SeqScan int64
}

// BudgetSnapshot bundles captured OpenTelemetry spans and pg_stat_user_tables write deltas for one measured action.
type BudgetSnapshot struct {
	// Spans contains all spans exported during the measured action.
	Spans tracetest.SpanStubs
	// Before holds table statistics captured immediately before the measured action.
	Before map[string]TableStats
	// After holds table statistics captured immediately after the measured action.
	After map[string]TableStats
	// Deltas holds all tables with non-zero write or sequential-scan deltas between Before and After.
	Deltas []TableWriteDelta
}

// OpenInstrumentedPool opens a verified PostgreSQL 18 NOSUPERUSER NOBYPASSRLS pool for role wired directly
// to providers via db.PoolConfig.TracerProvider and db.PoolConfig.MeterProvider.
func OpenInstrumentedPool(
	tb testing.TB,
	testDB *dbtest.TestDatabase,
	role string,
	maxConns int32,
	providers *telemetrytest.Providers,
) *db.Pool {
	tb.Helper()
	if testDB == nil {
		tb.Fatal("harness: TestDatabase must not be nil")
	}
	cfg := testDB.PoolConfig(role, maxConns)
	if providers != nil {
		cfg.TracerProvider = providers.TracerProvider
		cfg.MeterProvider = providers.MeterProvider
	}
	pool, err := db.Open(tb.Context(), cfg)
	if err != nil {
		tb.Fatalf("harness: open instrumented %s pool: %v", role, err)
	}
	tb.Cleanup(pool.Close)
	if err := verifyNonBypassExplainRole(tb.Context(), pool.RawPool()); err != nil {
		tb.Fatalf("harness: verify instrumented %s role: %v", role, err)
	}
	return pool
}

// CaptureTableStats clears the session's pg_stat snapshot and reads current pg_stat_user_tables counters.
func CaptureTableStats(ctx context.Context, conn *pgx.Conn) (map[string]TableStats, error) {
	if conn == nil {
		return nil, errors.New("harness: stats connection must not be nil")
	}
	if _, err := conn.Exec(ctx, pgStatClearSnapshotSQL); err != nil {
		return nil, fmt.Errorf("harness: clear pg_stat snapshot: %w", err)
	}
	rows, err := conn.Query(ctx, pgStatUserTablesQuerySQL)
	if err != nil {
		return nil, fmt.Errorf("harness: query pg_stat_user_tables: %w", err)
	}
	defer rows.Close()

	out := make(map[string]TableStats)
	for rows.Next() {
		var st TableStats
		if scanErr := rows.Scan(
			&st.SchemaName,
			&st.RelName,
			&st.Ins,
			&st.Upd,
			&st.Del,
			&st.HotUpd,
			&st.SeqScan,
		); scanErr != nil {
			return nil, fmt.Errorf("harness: scan pg_stat_user_tables row: %w", scanErr)
		}
		out[st.QualifiedName()] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("harness: iterate pg_stat_user_tables: %w", err)
	}
	return out, nil
}

// FlushPoolStats forces pending PostgreSQL backend cumulative stats on every idle connection in pools
// to flush into shared memory before CaptureTableStats reads pg_stat_user_tables.
func FlushPoolStats(ctx context.Context, pools ...*db.Pool) error {
	for _, pool := range pools {
		if pool == nil || pool.RawPool() == nil {
			continue
		}
		if err := flushSinglePoolStats(ctx, pool); err != nil {
			return err
		}
	}
	return waitStatSettle(ctx)
}

// DiffTableStats computes sorted per-table counter deltas between before and after pg_stat_user_tables snapshots.
func DiffTableStats(before, after map[string]TableStats) []TableWriteDelta {
	keys := collectTableStatKeys(before, after)
	var deltas []TableWriteDelta
	for _, key := range keys {
		b := before[key]
		a := after[key]
		schemaName := a.SchemaName
		relName := a.RelName
		if schemaName == "" {
			schemaName = b.SchemaName
		}
		if relName == "" {
			relName = b.RelName
		}
		d := TableWriteDelta{
			SchemaName: schemaName,
			RelName:    relName,
			Ins:        a.Ins - b.Ins,
			Upd:        a.Upd - b.Upd,
			Del:        a.Del - b.Del,
			HotUpd:     a.HotUpd - b.HotUpd,
			SeqScan:    a.SeqScan - b.SeqScan,
		}
		if d.Ins != 0 || d.Upd != 0 || d.Del != 0 || d.HotUpd != 0 || d.SeqScan != 0 {
			deltas = append(deltas, d)
		}
	}
	return deltas
}

// MeasureBudget resets exported spans, captures pg_stat_user_tables before and after fn, flushes pool stats,
// and returns a BudgetSnapshot for deterministic transaction, SQL, and write-tuple assertions.
func MeasureBudget(
	tb testing.TB,
	providers *telemetrytest.Providers,
	statsConn *pgx.Conn,
	pools []*db.Pool,
	fn func(ctx context.Context),
) BudgetSnapshot {
	tb.Helper()
	ctx := tb.Context()
	if err := FlushPoolStats(ctx, pools...); err != nil {
		tb.Fatalf("harness: flush pool stats before measurement: %v", err)
	}
	before, err := CaptureTableStats(ctx, statsConn)
	if err != nil {
		tb.Fatalf("harness: capture before table stats: %v", err)
	}
	if providers != nil {
		providers.ResetSpans()
	}

	fn(ctx)

	var spans tracetest.SpanStubs
	if providers != nil {
		spans = providers.Spans()
	}
	if flushErr := FlushPoolStats(ctx, pools...); flushErr != nil {
		tb.Fatalf("harness: flush pool stats after measurement: %v", flushErr)
	}
	after, err := CaptureTableStats(ctx, statsConn)
	if err != nil {
		tb.Fatalf("harness: capture after table stats: %v", err)
	}
	return BudgetSnapshot{
		Spans:  spans,
		Before: before,
		After:  after,
		Deltas: DiffTableStats(before, after),
	}
}

// AssertMaxWrites fails tb when total inserted, updated, and deleted tuples across delta exceed maxTotalWrites.
func AssertMaxWrites(tb testing.TB, delta []TableWriteDelta, maxTotalWrites int64) {
	tb.Helper()
	total := totalWriteDelta(delta)
	if total > maxTotalWrites {
		tb.Fatalf(
			"harness: total tuple writes %d exceed budget %d; deltas=%s",
			total, maxTotalWrites, formatWriteDeltas(delta),
		)
	}
}

// AssertZeroIdleWrites fails tb when any table outside allowedTables records non-zero tuple writes.
// Each entry in allowedTables may be either an unqualified relname or a schema-qualified name.
func AssertZeroIdleWrites(tb testing.TB, delta []TableWriteDelta, allowedTables ...string) {
	tb.Helper()
	for _, d := range delta {
		if d.TotalWrites() == 0 {
			continue
		}
		if tableNameAllowed(d, allowedTables) {
			continue
		}
		tb.Fatalf(
			"harness: unexpected write to %s (ins=%d upd=%d del=%d); allowed=%v all=%s",
			d.QualifiedName(), d.Ins, d.Upd, d.Del, allowedTables, formatWriteDeltas(delta),
		)
	}
}

// CountTxSpans counts ended spans in spans whose Name equals spanName.
func CountTxSpans(spans tracetest.SpanStubs, spanName string) int {
	count := 0
	for i := range spans {
		if spans[i].Name == spanName {
			count++
		}
	}
	return count
}

// CountSQLSpans counts SQL statement spans emitted by otelpgx, excluding transaction boundary spans
// (begin, commit, rollback, connect, prepare).
func CountSQLSpans(spans tracetest.SpanStubs) int {
	count := 0
	for i := range spans {
		if isSQLQuerySpan(spans[i]) {
			count++
		}
	}
	return count
}

// QualifiedName returns "schema.table" for s.
func (s TableStats) QualifiedName() string {
	return s.SchemaName + "." + s.RelName
}

// TotalWrites returns Ins + Upd + Del for d.
func (d TableWriteDelta) TotalWrites() int64 {
	return d.Ins + d.Upd + d.Del
}

// QualifiedName returns "schema.table" for d.
func (d TableWriteDelta) QualifiedName() string {
	return d.SchemaName + "." + d.RelName
}

// TotalWrites returns the total tuple writes across all tables in s.Deltas.
func (s BudgetSnapshot) TotalWrites() int64 {
	return totalWriteDelta(s.Deltas)
}

// TxCount returns the count of spans matching spanName in s.Spans.
func (s BudgetSnapshot) TxCount(spanName string) int {
	return CountTxSpans(s.Spans, spanName)
}

// TotalTxCount returns the sum of all kernel/db Within* transaction spans in s.Spans.
func (s BudgetSnapshot) TotalTxCount() int {
	count := 0
	for i := range s.Spans {
		if s.Spans[i].InstrumentationScope.Name == kernelDBScopeName &&
			strings.HasPrefix(s.Spans[i].Name, "db.Within") {
			count++
		}
	}
	return count
}

// SQLQueryCount returns the count of SQL statement spans emitted by otelpgx in s.Spans.
func (s BudgetSnapshot) SQLQueryCount() int {
	return CountSQLSpans(s.Spans)
}

// TenantIDsInTxSpans returns the sorted unique tenant.id attribute values recorded on spans named spanName.
func (s BudgetSnapshot) TenantIDsInTxSpans(spanName string) []string {
	seen := make(map[string]struct{})
	var ids []string
	for i := range s.Spans {
		if s.Spans[i].Name != spanName {
			continue
		}
		for _, attr := range s.Spans[i].Attributes {
			if attr.Key != spanAttrTenantID {
				continue
			}
			val := attr.Value.AsString()
			if _, ok := seen[val]; !ok {
				seen[val] = struct{}{}
				ids = append(ids, val)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// AssertMaxWrites fails tb when total tuple writes in s exceed maxTotalWrites.
func (s BudgetSnapshot) AssertMaxWrites(tb testing.TB, maxTotalWrites int64) {
	tb.Helper()
	AssertMaxWrites(tb, s.Deltas, maxTotalWrites)
}

// AssertZeroIdleWrites fails tb when any table outside allowedTables records non-zero tuple writes in s.
func (s BudgetSnapshot) AssertZeroIdleWrites(tb testing.TB, allowedTables ...string) {
	tb.Helper()
	AssertZeroIdleWrites(tb, s.Deltas, allowedTables...)
}

// AssertMaxTx fails tb when s contains more than maxCount spans named spanName.
func (s BudgetSnapshot) AssertMaxTx(tb testing.TB, spanName string, maxCount int) {
	tb.Helper()
	got := s.TxCount(spanName)
	if got > maxCount {
		tb.Fatalf("harness: %s count = %d, exceeds budget %d; %s", spanName, got, maxCount, s.Summary())
	}
}

// AssertMaxTotalTx fails tb when s contains more than maxCount total kernel/db transaction spans.
func (s BudgetSnapshot) AssertMaxTotalTx(tb testing.TB, maxCount int) {
	tb.Helper()
	got := s.TotalTxCount()
	if got > maxCount {
		tb.Fatalf("harness: total db.Within* tx count = %d, exceeds budget %d; %s", got, maxCount, s.Summary())
	}
}

// AssertMaxSQLQueries fails tb when s contains more than maxQueries otelpgx SQL statement spans.
func (s BudgetSnapshot) AssertMaxSQLQueries(tb testing.TB, maxQueries int) {
	tb.Helper()
	got := s.SQLQueryCount()
	if got > maxQueries {
		tb.Fatalf("harness: SQL query span count = %d, exceeds budget %d; %s", got, maxQueries, s.Summary())
	}
}

// Summary formats a compact diagnostic line of transaction counts, SQL span count, and table write deltas.
func (s BudgetSnapshot) Summary() string {
	return fmt.Sprintf(
		"tx(tenant_tx=%d tenant_read=%d global_tx=%d global_read=%d actor_read=%d system_read=%d total=%d) sql=%d writes=%d deltas=%s",
		s.TxCount(SpanWithinTenantTx),
		s.TxCount(SpanWithinTenantRead),
		s.TxCount(SpanWithinGlobalTx),
		s.TxCount(SpanWithinGlobalRead),
		s.TxCount(SpanWithinActorRead),
		s.TxCount(SpanWithinSystemRead),
		s.TotalTxCount(),
		s.SQLQueryCount(),
		s.TotalWrites(),
		formatWriteDeltas(s.Deltas),
	)
}

func flushSinglePoolStats(ctx context.Context, pool *db.Pool) error {
	rawPool := pool.RawPool()
	conns := rawPool.AcquireAllIdle(ctx)
	defer func() {
		for _, c := range conns {
			c.Release()
		}
	}()
	for _, c := range conns {
		if _, err := c.Exec(ctx, pgStatForceNextFlushSQL); err != nil {
			return fmt.Errorf("harness: force pg_stat flush on idle conn: %w", err)
		}
	}
	return nil
}

func waitStatSettle(ctx context.Context) error {
	timer := time.NewTimer(pgStatSettleWait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func collectTableStatKeys(before, after map[string]TableStats) []string {
	seen := make(map[string]struct{}, len(before)+len(after))
	keys := make([]string, 0, len(before)+len(after))
	for k := range before {
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for k := range after {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func totalWriteDelta(deltas []TableWriteDelta) int64 {
	var total int64
	for _, d := range deltas {
		total += d.TotalWrites()
	}
	return total
}

func tableNameAllowed(d TableWriteDelta, allowed []string) bool {
	qualified := d.QualifiedName()
	for _, name := range allowed {
		if name == d.RelName || name == qualified {
			return true
		}
	}
	return false
}

func formatWriteDeltas(deltas []TableWriteDelta) string {
	if len(deltas) == 0 {
		return "[]"
	}
	parts := make([]string, 0, len(deltas))
	for _, d := range deltas {
		parts = append(parts, fmt.Sprintf(
			"%s(ins=%d,upd=%d,del=%d,hot=%d,seq=%d)",
			d.QualifiedName(), d.Ins, d.Upd, d.Del, d.HotUpd, d.SeqScan,
		))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func isSQLQuerySpan(span tracetest.SpanStub) bool {
	if span.InstrumentationScope.Name != otelPGXScopeName {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(span.Name))
	if name == "" || strings.HasPrefix(name, "prepare ") {
		return false
	}
	switch name {
	case "begin", "commit", "rollback", "connect", "prepare", "pool.acquire", "batch start":
		return false
	default:
		return true
	}
}
