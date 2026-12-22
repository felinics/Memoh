package db

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

var _ GlobalReadPool = (*Pool)(nil)

type fakeScopedRow struct {
	vals []*string
}

type fakeScopeTx struct {
	pgx.Tx
	readSQLs    []string
	execSQLs    []string
	execArgs    [][]any
	execErrAt   map[int]error
	initialVals []*string
}

type malformedEntryFS struct {
	names []string
}

type malformedDirEntry struct {
	name string
}

type fakeRoleCheckRow struct {
	roleName     string
	rolSuper     bool
	rolBypassRLS bool
	scanErr      error
}

type contextCheckingScopeTx struct {
	fakeScopeTx
	execCtxHasDeadline []bool
	execCtxCanceled    []bool
}

func TestPoolConfigValidateAndPgxWiring(t *testing.T) {
	t.Parallel()

	cfg := DefaultPoolConfig()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected Validate to fail when DSN is empty")
	}

	cfg.DSN = config.NewSecret("postgres://app_user:secret@127.0.0.1:5432/app_db?sslmode=disable")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultPoolConfig with DSN failed Validate: %v", err)
	}

	pCfg, err := buildPgxPoolConfig(cfg)
	if err != nil {
		t.Fatalf("buildPgxPoolConfig failed: %v", err)
	}
	if pCfg.MaxConns != cfg.MaxConns ||
		pCfg.MinConns != cfg.MinConns ||
		pCfg.MaxConnLifetime != cfg.MaxConnLifetime ||
		pCfg.MaxConnLifetimeJitter != cfg.MaxConnLifetimeJitter ||
		pCfg.MaxConnIdleTime != cfg.MaxConnIdleTime ||
		pCfg.HealthCheckPeriod != cfg.HealthCheckPeriod ||
		pCfg.ConnConfig.ConnectTimeout != cfg.ConnectTimeout {
		t.Fatalf("pgxpool.Config fields did not match PoolConfig: %+v", pCfg)
	}
	if pCfg.ConnConfig.Tracer == nil {
		t.Fatal("expected otelpgx Tracer to be wired onto pCfg.ConnConfig.Tracer")
	}
	if got := pCfg.ConnConfig.RuntimeParams["statement_timeout"]; got != "15000" {
		t.Fatalf("statement_timeout = %q, want 15000", got)
	}
	if got := pCfg.ConnConfig.RuntimeParams["lock_timeout"]; got != "3000" {
		t.Fatalf("lock_timeout = %q, want 3000", got)
	}
	if got := pCfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"]; got != "30000" {
		t.Fatalf("idle_in_transaction_session_timeout = %q, want 30000", got)
	}

	badMin := cfg
	badMin.MinConns = badMin.MaxConns + 1
	if err := badMin.Validate(); err == nil {
		t.Fatal("expected Validate failure when min_conns > max_conns")
	}

	badJitter := cfg
	badJitter.MaxConnLifetimeJitter = badJitter.MaxConnLifetime
	if err := badJitter.Validate(); err == nil {
		t.Fatal("expected Validate failure when max_conn_lifetime_jitter >= max_conn_lifetime")
	}

	badGUC := cfg
	badGUC.ExtraResetGUCs = []string{"not_app_prefix"}
	if err := badGUC.Validate(); !errors.Is(err, ErrInvalidScopedGUC) {
		t.Fatalf("expected ErrInvalidScopedGUC for invalid ExtraResetGUCs, got %v", err)
	}
	goodGUC := cfg
	goodGUC.ExtraResetGUCs = []string{"app.custom_scope_key"}
	if err := goodGUC.Validate(); err != nil {
		t.Fatalf("expected valid ExtraResetGUCs to pass Validate, got %v", err)
	}
}

func TestOtelPgxTracerTrimsSpanNameAndOmitsRawSQL(t *testing.T) {
	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
	})

	cfg := DefaultPoolConfig()
	cfg.DSN = config.NewSecret("postgres://app_user:secret@127.0.0.1:5432/app_db?sslmode=disable")
	pCfg, err := buildPgxPoolConfig(cfg)
	if err != nil {
		t.Fatalf("buildPgxPoolConfig failed: %v", err)
	}

	parentCtx, parentSpan := tp.Tracer("test").Start(t.Context(), "request")
	qCtx := pCfg.ConnConfig.Tracer.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{
		SQL:  "SELECT id FROM iam_users WHERE email = 'alice@example.com'",
		Args: []any{"super-secret-param"},
	})
	pCfg.ConnConfig.Tracer.TraceQueryEnd(qCtx, nil, pgx.TraceQueryEndData{})
	parentSpan.End()

	spans := memExp.GetSpans()
	var querySpan *tracetest.SpanStub
	for i := range spans {
		if spans[i].Name == "SELECT" {
			querySpan = &spans[i]
			break
		}
	}
	if querySpan == nil {
		t.Fatalf("expected trimmed span name \"SELECT\", got spans: %+v", spans)
	}
	for _, kv := range querySpan.Attributes {
		val := kv.Value.String()
		if kv.Key == "db.query.text" || kv.Key == "db.statement" || kv.Key == "pgx.query.parameters" {
			t.Fatalf("expected SQL statement/params attribute %q to be disabled, got %q", kv.Key, val)
		}
		if strings.Contains(val, "alice@example.com") || strings.Contains(val, "super-secret-param") {
			t.Fatalf("PII leaked in span attribute %s=%q", kv.Key, val)
		}
	}
}

func TestWithinTenantSpansRecordTenantIDAndErrors(t *testing.T) {
	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
	})

	var p Pool
	tenantID := uuid.NewV7()
	nestedCtx := markInTx(t.Context())

	if err := p.WithinTenantTx(nestedCtx, tenantID, nil, func(context.Context, Tx) error { return nil }); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("WithinTenantTx err = %v, want ErrNestedTx", err)
	}
	if err := p.WithinTenantRead(nestedCtx, tenantID, func(context.Context, Reader) error { return nil }); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("WithinTenantRead err = %v, want ErrNestedTx", err)
	}

	spans := memExp.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("recorded spans = %d, want 2", len(spans))
	}

	wantNames := []string{"db.WithinTenantTx", "db.WithinTenantRead"}
	for i, wantName := range wantNames {
		sp := spans[i]
		if sp.Name != wantName {
			t.Fatalf("span[%d].Name = %q, want %q", i, sp.Name, wantName)
		}
		if sp.Status.Code != codes.Error {
			t.Fatalf("span[%d].Status.Code = %v, want codes.Error", i, sp.Status.Code)
		}
		attrs := make(map[attribute.Key]string, len(sp.Attributes))
		for _, kv := range sp.Attributes {
			attrs[kv.Key] = kv.Value.AsString()
		}
		if attrs["tenant.id"] != tenantID.String() {
			t.Fatalf("span[%d] tenant.id = %q, want %s", i, attrs["tenant.id"], tenantID)
		}
	}
}

func TestMigrateConfigValidateAndConnWiring(t *testing.T) {
	t.Parallel()

	cfg := DefaultMigrateConfig()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected MigrateConfig.Validate to fail when DSN is empty")
	}

	cfg.DSN = config.NewSecret("postgres://migrator:secret@127.0.0.1:5432/app_db?sslmode=disable")
	cfg.ConnectTimeout = 7 * time.Second
	cfg.LockTimeout = 12 * time.Second
	cfg.StatementTimeout = 2 * time.Minute

	connCfg, err := buildMigrateConnConfig(cfg)
	if err != nil {
		t.Fatalf("buildMigrateConnConfig failed: %v", err)
	}
	if connCfg.ConnectTimeout != 7*time.Second {
		t.Fatalf("ConnectTimeout = %v, want 7s", connCfg.ConnectTimeout)
	}
	if got := connCfg.RuntimeParams["lock_timeout"]; got != "12000" {
		t.Fatalf("lock_timeout = %q, want 12000", got)
	}
	if got := connCfg.RuntimeParams["statement_timeout"]; got != "120000" {
		t.Fatalf("statement_timeout = %q, want 120000", got)
	}
}

func TestMergeMigrationFS(t *testing.T) {
	t.Parallel()

	srcA := fstest.MapFS{
		"20261201000001_sys_core.sql": &fstest.MapFile{Data: []byte("-- +goose Up\nSELECT 1;\n")},
		"20261201000003_extra.sql":    &fstest.MapFile{Data: []byte("-- +goose Up\nSELECT 3;\n")},
		"migrations.go":               &fstest.MapFile{Data: []byte("package migrations\n")},
	}
	srcB := fstest.MapFS{
		"20261201000002_ext_core.sql": &fstest.MapFile{Data: []byte("-- +goose Up\nSELECT 2;\n")},
		"README.md":                   &fstest.MapFile{Data: []byte("# ignore\n")},
	}

	merged, err := MergeMigrationFS(srcA, srcB)
	if err != nil {
		t.Fatalf("MergeMigrationFS failed: %v", err)
	}
	if testErr := fstest.TestFS(merged, "20261201000001_sys_core.sql", "20261201000002_ext_core.sql", "20261201000003_extra.sql"); testErr != nil {
		t.Fatalf("fstest.TestFS failed: %v", testErr)
	}

	globbed, globErr := fs.Glob(merged, "*.sql")
	if globErr != nil {
		t.Fatalf("fs.Glob failed: %v", globErr)
	}
	want := []string{"20261201000001_sys_core.sql", "20261201000002_ext_core.sql", "20261201000003_extra.sql"}
	if !slices.Equal(globbed, want) {
		t.Fatalf("fs.Glob(*.sql) = %v, want %v", globbed, want)
	}
	if _, statErr := fs.Stat(merged, "migrations.go"); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected non-SQL file filtered out, got err=%v", statErr)
	}

	// Verify concurrent read safety across Open, ReadDir, and Stat.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, readErr := fs.ReadFile(merged, "20261201000002_ext_core.sql"); readErr != nil {
				t.Errorf("concurrent ReadFile failed: %v", readErr)
			}
			if _, dirErr := fs.ReadDir(merged, "."); dirErr != nil {
				t.Errorf("concurrent ReadDir failed: %v", dirErr)
			}
			if _, stErr := fs.Stat(merged, "20261201000001_sys_core.sql"); stErr != nil {
				t.Errorf("concurrent Stat failed: %v", stErr)
			}
		})
	}
	wg.Wait()
}

func TestMergeMigrationFSRejectsInvalidAndConflictingSources(t *testing.T) {
	t.Parallel()

	validSQL := &fstest.MapFile{Data: []byte("-- +goose Up\nSELECT 1;\n")}
	cases := []struct {
		name    string
		sources []fs.FS
	}{
		{name: "no_sources", sources: nil},
		{name: "nil_source", sources: []fs.FS{fstest.MapFS{"20261201000001_a.sql": validSQL}, nil}},
		{name: "empty_source", sources: []fs.FS{fstest.MapFS{"README.md": &fstest.MapFile{Data: []byte("# none")}}}},
		{name: "unexpected_subdirectory", sources: []fs.FS{fstest.MapFS{
			"20261201000001_a.sql":        validSQL,
			"nested/20261201000002_b.sql": validSQL,
		}}},
		{name: "uppercase_sql_extension", sources: []fs.FS{fstest.MapFS{"20261201000001_a.SQL": validSQL}}},
		{name: "non_numeric_version", sources: []fs.FS{fstest.MapFS{"not_a_version.sql": validSQL}}},
		{name: "missing_underscore", sources: []fs.FS{fstest.MapFS{"20261201000001.sql": validSQL}}},
		{name: "empty_slug", sources: []fs.FS{fstest.MapFS{"20261201000001_.sql": validSQL}}},
		{name: "zero_version", sources: []fs.FS{fstest.MapFS{"0_init.sql": validSQL}}},
		{name: "duplicate_version_within_single_source", sources: []fs.FS{fstest.MapFS{
			"20261201000001_a.sql": validSQL,
			"20261201000001_b.sql": validSQL,
		}}},
		{name: "duplicate_filename_across_sources", sources: []fs.FS{
			fstest.MapFS{"20261201000001_a.sql": validSQL},
			fstest.MapFS{"20261201000001_a.sql": validSQL},
		}},
		{name: "duplicate_numeric_version_across_sources", sources: []fs.FS{
			fstest.MapFS{"20261201000001_sys_core.sql": validSQL},
			fstest.MapFS{"20261201000001_other_core.sql": validSQL},
		}},
		{name: "zero_padded_numeric_collision", sources: []fs.FS{
			fstest.MapFS{"001_a.sql": validSQL},
			fstest.MapFS{"1_b.sql": validSQL},
		}},
		{name: "path_traversal_in_entry_name", sources: []fs.FS{
			malformedEntryFS{names: []string{"20261201000001_a/../b.sql"}},
		}},
		{name: "slash_separator_in_entry_name", sources: []fs.FS{
			malformedEntryFS{names: []string{"20261201000001_sub/file.sql"}},
		}},
		{name: "backslash_separator_in_entry_name", sources: []fs.FS{
			malformedEntryFS{names: []string{`20261201000001_sub\file.sql`}},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := MergeMigrationFS(tc.sources...); err == nil {
				t.Fatalf("MergeMigrationFS(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestMigrateUpRejectsNilFS(t *testing.T) {
	t.Parallel()

	cfg := DefaultMigrateConfig()
	cfg.DSN = config.NewSecret("postgres://migrator:secret@127.0.0.1:5432/app_db?sslmode=disable")
	if err := MigrateUp(t.Context(), cfg, nil); err == nil {
		t.Fatal("expected MigrateUp with nil fs.FS to fail")
	}
}

func (f malformedEntryFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (f malformedEntryFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries := make([]fs.DirEntry, 0, len(f.names))
	for _, n := range f.names {
		entries = append(entries, malformedDirEntry{name: n})
	}
	return entries, nil
}

func (e malformedDirEntry) Name() string               { return e.name }
func (e malformedDirEntry) IsDir() bool                { return false }
func (e malformedDirEntry) Type() fs.FileMode          { return 0 }
func (e malformedDirEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func (r fakeScopedRow) Scan(dest ...any) error {
	if len(dest) != len(r.vals) {
		return errors.New("column count mismatch")
	}
	for i, d := range dest {
		ptr, ok := d.(**string)
		if !ok {
			return errors.New("unexpected scan target")
		}
		*ptr = r.vals[i]
	}
	return nil
}

func (f *fakeScopeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	f.readSQLs = append(f.readSQLs, sql)
	return fakeScopedRow{vals: f.initialVals}
}

func (f *fakeScopeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	idx := len(f.execSQLs)
	f.execSQLs = append(f.execSQLs, sql)
	f.execArgs = append(f.execArgs, slices.Clone(args))
	if f.execErrAt != nil {
		if err := f.execErrAt[idx]; err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func TestPerPoolScopedGUCIsolationAndWithTenantScopeSaveRestore(t *testing.T) {
	t.Parallel()

	// Default snapshot resets only built-in kernel GUCs (zero domain-specific GUCs).
	for _, guc := range []string{"app.tenant_id", "app.global_tx", "app.actor_id"} {
		if !strings.Contains(defaultScopedGUCSnapshot.scopeResetSQL, "'"+guc+"'") {
			t.Fatalf("default scopeResetSQL missing %s: %s", guc, defaultScopedGUCSnapshot.scopeResetSQL)
		}
	}
	if len(defaultScopedGUCSnapshot.customNames) != 0 {
		t.Fatalf("expected 0 default custom GUCs, got %v", defaultScopedGUCSnapshot.customNames)
	}

	// Invalid ExtraResetGUCs names are rejected.
	for _, bad := range []string{"", "tenant_id", "app.", "app.1bad", "app.Upper", "app.foo-bar", "app.foo'; DROP TABLE x;--"} {
		if _, err := buildPoolGUCSnapshot([]string{bad}); !errors.Is(err, ErrInvalidScopedGUC) {
			t.Fatalf("buildPoolGUCSnapshot(%q) = %v, want ErrInvalidScopedGUC", bad, err)
		}
	}

	// Built-in GUCs are deduplicated cleanly; two pools get independent immutable snapshots.
	snapA, err := buildPoolGUCSnapshot([]string{"app.tenant_id", "app.custom_token_hash", "app.custom_lookup_key", "app.custom_token_hash"})
	if err != nil {
		t.Fatalf("buildPoolGUCSnapshot(snapA) failed: %v", err)
	}
	snapB, err := buildPoolGUCSnapshot([]string{"app.other_pool_key"})
	if err != nil {
		t.Fatalf("buildPoolGUCSnapshot(snapB) failed: %v", err)
	}
	wantCustomA := []string{"app.custom_lookup_key", "app.custom_token_hash"}
	if !slices.Equal(snapA.customNames, wantCustomA) {
		t.Fatalf("snapA.customNames = %v, want %v", snapA.customNames, wantCustomA)
	}
	if strings.Contains(snapB.scopeResetSQL, "app.custom_token_hash") || strings.Contains(defaultScopedGUCSnapshot.scopeResetSQL, "app.custom_token_hash") {
		t.Fatalf("pool A GUCs leaked into pool B or default snapshot: snapB=%s default=%s", snapB.scopeResetSQL, defaultScopedGUCSnapshot.scopeResetSQL)
	}

	for _, guc := range []string{"app.tenant_id", "app.global_tx", "app.actor_id", "app.custom_lookup_key", "app.custom_token_hash"} {
		if !strings.Contains(snapA.scopeResetSQL, "'"+guc+"'") {
			t.Fatalf("scopeResetSQL missing %s: %s", guc, snapA.scopeResetSQL)
		}
		if !strings.Contains(snapA.tenantScopeReadSQL, "'"+guc+"'") {
			t.Fatalf("tenantScopeReadSQL missing %s: %s", guc, snapA.tenantScopeReadSQL)
		}
		if !strings.Contains(snapA.tenantScopeRestoreSQL, "'"+guc+"'") {
			t.Fatalf("tenantScopeRestoreSQL missing %s: %s", guc, snapA.tenantScopeRestoreSQL)
		}
	}

	// WithTenantScope carries the originating pool's snapshot, clears custom GUCs on entry, and restores them on exit.
	outerActor := "actor-123"
	outerGlobal := "on"
	outerCustomLookup := "lookup-abc"
	fakeTx := &fakeScopeTx{
		initialVals: []*string{nil, &outerGlobal, &outerActor, &outerCustomLookup, nil},
	}
	tenantID := uuid.NewV7()
	if err := WithTenantScope(t.Context(), raw.NewGlobalTxWithScope(fakeTx, snapA), tenantID, func(context.Context, Tx) error {
		return nil
	}); err != nil {
		t.Fatalf("WithTenantScope failed: %v", err)
	}
	if len(fakeTx.readSQLs) != 1 || len(fakeTx.execSQLs) != 2 {
		t.Fatalf("expected 1 read + 2 exec calls, got reads=%d execs=%d", len(fakeTx.readSQLs), len(fakeTx.execSQLs))
	}
	if !slices.Equal(fakeTx.execArgs[0], []any{tenantID.String(), "", ""}) {
		t.Fatalf("entry scope args = %v, want [%s, \"\", \"\"]", fakeTx.execArgs[0], tenantID)
	}
	wantRestore := []any{"", "on", "actor-123", "lookup-abc", ""}
	if !slices.Equal(fakeTx.execArgs[1], wantRestore) {
		t.Fatalf("restore scope args = %v, want %v", fakeTx.execArgs[1], wantRestore)
	}

	// Guard checks remain intact.
	if err := WithTenantScope(t.Context(), GlobalTx{}, uuid.Nil(), func(context.Context, Tx) error { return nil }); !errors.Is(err, ErrInvalidTenantID) {
		t.Fatalf("WithTenantScope(uuid.Nil()) err = %v, want ErrInvalidTenantID", err)
	}
	if !isTxAbortedError(&pgconn.PgError{Code: "25P02"}) {
		t.Fatal("expected SQLSTATE 25P02 to be classified as aborted transaction")
	}
	if isTxAbortedError(&pgconn.PgError{Code: "23505"}) {
		t.Fatal("unique violation 23505 misclassified as aborted transaction")
	}
}

func TestWithTenantReadScopeSaveRestoreForTxAndGlobalTx(t *testing.T) {
	t.Parallel()

	snap, err := buildPoolGUCSnapshot([]string{"app.custom_read_scope"})
	if err != nil {
		t.Fatalf("buildPoolGUCSnapshot failed: %v", err)
	}

	outerTenant := uuid.NewV7().String()
	outerActor := "actor-read-1"
	outerCustom := "custom-val"
	innerTenant := uuid.NewV7()

	// 1. From tenant-scoped Tx (switches app.tenant_id to innerTenant, clears app.actor_id & custom GUCs, restores outerTenant).
	tenantFakeTx := &fakeScopeTx{
		initialVals: []*string{&outerTenant, nil, &outerActor, &outerCustom},
	}
	var calledTenant bool
	if err := WithTenantReadScope(t.Context(), raw.NewTxWithScope(tenantFakeTx, snap), innerTenant, func(_ context.Context, r Reader) error {
		calledTenant = true
		var token any = r
		if _, ok := token.(Reader); !ok {
			t.Fatal("expected token inside WithTenantReadScope to satisfy Reader")
		}
		if _, ok := token.(GlobalReader); !ok {
			t.Fatal("expected token inside WithTenantReadScope to satisfy GlobalReader")
		}
		if _, ok := token.(GlobalExec); ok {
			t.Fatal("Reader inside WithTenantReadScope must not satisfy GlobalExec")
		}
		if _, ok := token.(WriteTx); ok {
			t.Fatal("Reader inside WithTenantReadScope must not satisfy WriteTx")
		}
		if _, ok := token.(ScopedReader); ok {
			t.Fatal("Reader inside WithTenantReadScope must not satisfy ScopedReader")
		}
		return nil
	}); err != nil {
		t.Fatalf("WithTenantReadScope(Tx) failed: %v", err)
	}
	if !calledTenant || len(tenantFakeTx.readSQLs) != 1 || len(tenantFakeTx.execSQLs) != 2 {
		t.Fatalf("unexpected Tx read scope calls: called=%v reads=%d execs=%d", calledTenant, len(tenantFakeTx.readSQLs), len(tenantFakeTx.execSQLs))
	}
	if !slices.Equal(tenantFakeTx.execArgs[0], []any{innerTenant.String(), "", ""}) {
		t.Fatalf("entry args = %v, want [%s, \"\", \"\"]", tenantFakeTx.execArgs[0], innerTenant)
	}
	if wantRestore := []any{outerTenant, "", outerActor, outerCustom}; !slices.Equal(tenantFakeTx.execArgs[1], wantRestore) {
		t.Fatalf("restore args = %v, want %v", tenantFakeTx.execArgs[1], wantRestore)
	}

	// 2. From GlobalTx (saves app.global_tx=on, clears it during inner scope, restores it on exit).
	outerGlobal := "on"
	globalFakeTx := &fakeScopeTx{
		initialVals: []*string{nil, &outerGlobal, &outerActor, nil},
	}
	if err := WithTenantReadScope(t.Context(), raw.NewGlobalTxWithScope(globalFakeTx, snap), innerTenant, func(context.Context, Reader) error {
		return nil
	}); err != nil {
		t.Fatalf("WithTenantReadScope(GlobalTx) failed: %v", err)
	}
	if wantRestore := []any{"", "on", outerActor, ""}; !slices.Equal(globalFakeTx.execArgs[1], wantRestore) {
		t.Fatalf("GlobalTx restore args = %v, want %v", globalFakeTx.execArgs[1], wantRestore)
	}

	// 3. Invalid tenant ID fails before unwrapping.
	if err := WithTenantReadScope(t.Context(), Tx{}, uuid.Nil(), func(context.Context, Reader) error {
		t.Fatal("callback must not run for nil tenant ID")
		return nil
	}); !errors.Is(err, ErrInvalidTenantID) {
		t.Fatalf("WithTenantReadScope(uuid.Nil()) err = %v, want ErrInvalidTenantID", err)
	}
}

func TestWithActorScopeSaveRestoreAndErrorPropagation(t *testing.T) {
	t.Parallel()

	actorID := uuid.NewV7()
	priorActor := uuid.NewV7().String()

	if err := WithActorScope(t.Context(), Tx{}, uuid.Nil(), func(context.Context) error {
		t.Fatal("callback must not run for nil actor ID")
		return nil
	}); !errors.Is(err, ErrInvalidActorID) {
		t.Fatalf("WithActorScope(uuid.Nil()) err = %v, want ErrInvalidActorID", err)
	}

	// 1. Preserves and restores prior app.actor_id on success and on callback error.
	ft := &fakeScopeTx{initialVals: []*string{&priorActor}}
	wantErr := errors.New("callback boom")
	err := WithActorScope(t.Context(), raw.NewTx(ft), actorID, func(context.Context) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("WithActorScope err = %v, want %v", err, wantErr)
	}
	if len(ft.readSQLs) != 1 || len(ft.execSQLs) != 2 {
		t.Fatalf("expected 1 read + 2 execs, got reads=%d execs=%d", len(ft.readSQLs), len(ft.execSQLs))
	}
	if !slices.Equal(ft.execArgs[0], []any{actorID.String()}) || !slices.Equal(ft.execArgs[1], []any{priorActor}) {
		t.Fatalf("execArgs = %v, want [[%s] [%s]]", ft.execArgs, actorID, priorActor)
	}

	// 3. Propagates non-aborted restore failure; suppresses 25P02 restore error when fn failed.
	restoreBoom := errors.New("restore failed")
	ftRestoreFail := &fakeScopeTx{
		initialVals: []*string{nil},
		execErrAt:   map[int]error{1: restoreBoom},
	}
	if err := WithActorScope(t.Context(), raw.NewGlobalTx(ftRestoreFail), actorID, func(context.Context) error { return nil }); !errors.Is(err, restoreBoom) {
		t.Fatalf("expected restore failure to propagate, got %v", err)
	}
	ftAborted := &fakeScopeTx{
		initialVals: []*string{nil},
		execErrAt:   map[int]error{1: &pgconn.PgError{Code: pgerrcode.InFailedSQLTransaction}},
	}
	if err := WithActorScope(t.Context(), raw.NewGlobalTx(ftAborted), actorID, func(context.Context) error { return wantErr }); !errors.Is(err, wantErr) || strings.Contains(err.Error(), "restore actor scope") {
		t.Fatalf("expected 25P02 restore error to be suppressed on failed tx, got %v", err)
	}
}

func TestPoolNameProvidersGlobalTxSpanAndRetryRLSMetrics(t *testing.T) {
	t.Parallel()

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
		_ = mp.Shutdown(context.WithoutCancel(t.Context()))
	})

	cfg := DefaultPoolConfig()
	cfg.DSN = config.NewSecret("postgres://app_user:secret@127.0.0.1:5432/app_db?sslmode=disable")
	cfg.PoolName = "worker"
	cfg.DisablePoolStats = true
	cfg.TracerProvider = tp
	cfg.MeterProvider = mp

	pCfg, err := buildPgxPoolConfig(cfg)
	if err != nil {
		t.Fatalf("buildPgxPoolConfig failed: %v", err)
	}

	parentCtx, parentSpan := tp.Tracer("test").Start(t.Context(), "job")
	qCtx := pCfg.ConnConfig.Tracer.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{
		SQL: "SELECT 1",
	})
	pCfg.ConnConfig.Tracer.TraceQueryEnd(qCtx, nil, pgx.TraceQueryEndData{})
	parentSpan.End()

	spans := memExp.GetSpans()
	var sawPoolAttrOnQuery bool
	for _, sp := range spans {
		if sp.Name == "SELECT" {
			for _, kv := range sp.Attributes {
				if kv.Key == "db.client.connection.pool.name" && kv.Value.AsString() == "worker" {
					sawPoolAttrOnQuery = true
				}
			}
		}
	}
	if !sawPoolAttrOnQuery {
		t.Fatalf("expected otelpgx SELECT span to carry db.client.connection.pool.name=worker, got spans: %+v", spans)
	}

	txRetries, rlsViolations, err := newDBMetrics(mp)
	if err != nil {
		t.Fatalf("newDBMetrics failed: %v", err)
	}
	p := &Pool{
		poolName:      "worker",
		tracer:        tp.Tracer(dbScopeName),
		txRetries:     txRetries,
		rlsViolations: rlsViolations,
	}

	// WithinGlobalTx nested error emits db.WithinGlobalTx span with codes.Error.
	memExp.Reset()
	if err := p.WithinGlobalTx(markInTx(t.Context()), nil, func(context.Context, GlobalTx) error { return nil }); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("WithinGlobalTx nested err = %v, want ErrNestedTx", err)
	}
	globalSpans := memExp.GetSpans()
	if len(globalSpans) != 1 || globalSpans[0].Name != "db.WithinGlobalTx" || globalSpans[0].Status.Code != codes.Error {
		t.Fatalf("expected db.WithinGlobalTx error span, got %+v", globalSpans)
	}

	// Retry 40001 -> retried once then succeeds.
	attempts := 0
	if err := p.withRetry(t.Context(), 2, func() error {
		attempts++
		if attempts == 1 {
			return &pgconn.PgError{Code: "40001"}
		}
		return nil
	}); err != nil {
		t.Fatalf("withRetry(40001) unexpected error: %v", err)
	}

	// Exhausted 40P01.
	if err := p.withRetry(t.Context(), 1, func() error {
		return &pgconn.PgError{Code: "40P01"}
	}); err == nil {
		t.Fatal("expected withRetry(40P01) to exhaust and return error")
	}

	// RLS violation 42501.
	if err := p.withRetry(t.Context(), 2, func() error {
		return &pgconn.PgError{Code: "42501"}
	}); err == nil {
		t.Fatal("expected withRetry(42501) to return error without retrying")
	}

	var rm metricdata.ResourceMetrics
	if err := metricReader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}
	var sawRetried, sawExhausted, sawRLS, sawOpDurationPool bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "db.client.operation.duration":
				h, ok := m.Data.(metricdata.Histogram[float64])
				if ok {
					for _, dp := range h.DataPoints {
						if v, exists := dp.Attributes.Value("db.client.connection.pool.name"); exists && v.AsString() == "worker" {
							sawOpDurationPool = true
						}
					}
				}
			case "db.tx.retries":
				sum, ok := m.Data.(metricdata.Sum[int64])
				if ok {
					for _, dp := range sum.DataPoints {
						st, _ := dp.Attributes.Value("sql_state")
						out, _ := dp.Attributes.Value("outcome")
						poolAttr, _ := dp.Attributes.Value("db.client.connection.pool.name")
						if poolAttr.AsString() == "worker" && st.AsString() == "40001" && out.AsString() == "retried" && dp.Value == 1 {
							sawRetried = true
						}
						if poolAttr.AsString() == "worker" && st.AsString() == "40P01" && out.AsString() == "retried" {
							// attempt 0 retried, attempt 1 exhausted
							_ = dp
						}
						if poolAttr.AsString() == "worker" && st.AsString() == "40P01" && out.AsString() == "exhausted" && dp.Value == 1 {
							sawExhausted = true
						}
					}
				}
			case "db.rls.violations":
				sum, ok := m.Data.(metricdata.Sum[int64])
				if ok {
					for _, dp := range sum.DataPoints {
						poolAttr, _ := dp.Attributes.Value("db.client.connection.pool.name")
						if poolAttr.AsString() == "worker" && dp.Value == 1 {
							sawRLS = true
						}
					}
				}
			}
		}
	}
	if !sawOpDurationPool || !sawRetried || !sawExhausted || !sawRLS {
		t.Fatalf("missing expected db metrics: opDurationPool=%v retried=%v exhausted=%v rls=%v", sawOpDurationPool, sawRetried, sawExhausted, sawRLS)
	}
}

func TestWithinSystemReadContractAndNestedTxGuard(t *testing.T) {
	t.Parallel()

	var _ Transactor = (*Pool)(nil)
	var _ GlobalReadRunner = (*Pool)(nil)
	var _ ActorReadRunner = (*Pool)(nil)
	var _ SystemReadRunner = (*Pool)(nil)
	var _ GlobalReader = Reader(nil)
	var _ GlobalReader = GlobalExec(nil)
	var _ GlobalReader = WriteTx(nil)
	var _ GlobalExec = WriteTx(nil)
	var _ GlobalReader = ScopedReader(nil)
	var _ WriteTx = Tx{}
	var _ WriteTx = GlobalTx{}
	var _ ScopedReader = Tx{}
	var _ ScopedReader = GlobalTx{}

	if _, ok := any((*Pool)(nil)).(WriteTx); ok {
		t.Fatal("*Pool must not satisfy WriteTx")
	}
	if _, ok := any(raw.NewGlobalHandle(&fakeScopeTx{})).(WriteTx); ok {
		t.Fatal("GlobalHandle must not satisfy WriteTx")
	}

	var token any = raw.NewSystemReader(&fakeScopeTx{})
	if _, ok := token.(GlobalReader); !ok {
		t.Fatal("expected system reader token to satisfy GlobalReader")
	}
	if _, ok := token.(GlobalExec); ok {
		t.Fatal("system reader token must not satisfy GlobalExec")
	}
	if _, ok := token.(WriteTx); ok {
		t.Fatal("system reader token must not satisfy WriteTx")
	}
	if _, ok := token.(Reader); ok {
		t.Fatal("system reader token must not satisfy tenant-scoped Reader")
	}
	if _, ok := token.(ScopedReader); ok {
		t.Fatal("system reader token must not satisfy ScopedReader")
	}
	if setLocalRoleSystemROSQL != "SET LOCAL ROLE role_system_ro" {
		t.Fatalf("setLocalRoleSystemROSQL = %q", setLocalRoleSystemROSQL)
	}
	if SystemCrossTenantReader(nil) != nil || DirectCrossTenantReader(nil) != nil {
		t.Fatal("expected nil CrossTenantReader constructors for nil inputs")
	}

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	t.Cleanup(func() { _ = tp.Shutdown(context.WithoutCancel(t.Context())) })

	p := &Pool{
		poolName: "worker",
		tracer:   tp.Tracer(dbScopeName),
	}

	if err := p.WithinSystemRead(markInTx(t.Context()), func(context.Context, GlobalReader) error {
		t.Fatal("callback must not execute on nested transaction")
		return nil
	}); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("WithinSystemRead nested err = %v, want ErrNestedTx", err)
	}
	if err := p.WithinGlobalRead(markInTx(t.Context()), nil, func(context.Context, GlobalReader) error {
		t.Fatal("callback must not execute on nested transaction")
		return nil
	}); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("WithinGlobalRead nested err = %v, want ErrNestedTx", err)
	}
	actorID := uuid.NewV7()
	if err := p.WithinActorRead(t.Context(), uuid.Nil(), func(context.Context, GlobalReader) error {
		t.Fatal("callback must not execute on nil actor")
		return nil
	}); !errors.Is(err, ErrInvalidActorID) {
		t.Fatalf("WithinActorRead(nil) err = %v, want ErrInvalidActorID", err)
	}
	if err := p.WithinActorRead(markInTx(t.Context()), actorID, func(context.Context, GlobalReader) error {
		t.Fatal("callback must not execute on nested transaction")
		return nil
	}); !errors.Is(err, ErrNestedTx) {
		t.Fatalf("WithinActorRead nested err = %v, want ErrNestedTx", err)
	}

	spans := memExp.GetSpans()
	wantSpanNames := []string{"db.WithinSystemRead", "db.WithinGlobalRead", "db.WithinActorRead", "db.WithinActorRead"}
	if len(spans) != len(wantSpanNames) {
		t.Fatalf("recorded spans = %d, want %d: %+v", len(spans), len(wantSpanNames), spans)
	}
	for i, wantName := range wantSpanNames {
		if spans[i].Name != wantName || spans[i].Status.Code != codes.Error {
			t.Fatalf("span[%d] = (%q, %v), want (%q, codes.Error)", i, spans[i].Name, spans[i].Status.Code, wantName)
		}
	}
}

func TestPgxPoolAndMigrateApplyInternalPQCTLSIncludingFallbacks(t *testing.T) {
	t.Parallel()

	wantCurves := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{}).CurvePreferences

	// 1. sslmode=disable keeps TLSConfig nil.
	disableCfg := DefaultPoolConfig()
	disableCfg.DSN = config.NewSecret("postgres://app_user:secret@127.0.0.1:5432/app_db?sslmode=disable")
	disablePgx, err := buildPgxPoolConfig(disableCfg)
	if err != nil {
		t.Fatalf("buildPgxPoolConfig(disable): %v", err)
	}
	if disablePgx.ConnConfig.TLSConfig != nil {
		t.Fatalf("expected nil TLSConfig for sslmode=disable, got %+v", disablePgx.ConnConfig.TLSConfig)
	}

	// 2. sslmode=verify-full configures TLS 1.3 + PQC curves while preserving ServerName.
	poolCfg := DefaultPoolConfig()
	poolCfg.DSN = config.NewSecret("postgres://app_user:secret@db.internal:5432/app_db?sslmode=verify-full")
	pgxCfg, err := buildPgxPoolConfig(poolCfg)
	if err != nil {
		t.Fatalf("buildPgxPoolConfig(verify-full): %v", err)
	}
	if pgxCfg.ConnConfig.TLSConfig == nil {
		t.Fatal("expected non-nil TLSConfig for sslmode=verify-full")
	}
	if pgxCfg.ConnConfig.TLSConfig.MinVersion != tls.VersionTLS13 ||
		pgxCfg.ConnConfig.TLSConfig.ServerName != "db.internal" ||
		!slices.Equal(pgxCfg.ConnConfig.TLSConfig.CurvePreferences, wantCurves) {
		t.Fatalf("unexpected pool TLSConfig: %+v", pgxCfg.ConnConfig.TLSConfig)
	}

	// 3. sslmode=prefer populates both TLSConfig and fallback configs; migrator applies PQC policy to every non-nil TLSConfig.
	migCfg := DefaultMigrateConfig()
	migCfg.DSN = config.NewSecret("postgres://migrator:secret@db1.internal:5432,db2.internal:5432/app_db?sslmode=require")
	migConn, err := buildMigrateConnConfig(migCfg)
	if err != nil {
		t.Fatalf("buildMigrateConnConfig(multi-host require): %v", err)
	}
	if migConn.TLSConfig == nil || migConn.TLSConfig.MinVersion != tls.VersionTLS13 || !slices.Equal(migConn.TLSConfig.CurvePreferences, wantCurves) {
		t.Fatalf("unexpected migrator primary TLSConfig: %+v", migConn.TLSConfig)
	}
	if len(migConn.Fallbacks) == 0 {
		t.Fatal("expected multi-host DSN to produce pgx Fallbacks")
	}
	var checkedFallbackTLS int
	for _, fb := range migConn.Fallbacks {
		if fb.TLSConfig != nil {
			checkedFallbackTLS++
			if fb.TLSConfig.MinVersion != tls.VersionTLS13 || !slices.Equal(fb.TLSConfig.CurvePreferences, wantCurves) {
				t.Fatalf("fallback TLSConfig missing PQC policy: %+v", fb.TLSConfig)
			}
		}
	}
	if checkedFallbackTLS == 0 {
		t.Fatal("expected at least one fallback with non-nil TLSConfig")
	}

	// 4. Preserve RootCAs, ServerName, InsecureSkipVerify, Certificates, and respect AllowTLS12.
	roots := x509.NewCertPool()
	cert := tls.Certificate{Certificate: [][]byte{{1, 2, 3}}}
	synthetic := &pgx.ConnConfig{}
	synthetic.TLSConfig = &tls.Config{
		RootCAs:            roots,
		ServerName:         "primary.internal",
		InsecureSkipVerify: true, //nolint:gosec // Synthetic unit test fixture verifying field preservation.
		Certificates:       []tls.Certificate{cert},
	}
	synthetic.Fallbacks = []*pgconn.FallbackConfig{
		{
			TLSConfig: &tls.Config{
				RootCAs:    roots,
				ServerName: "standby.internal",
			},
		},
		{TLSConfig: nil},
	}
	applyInternalTLSToConnConfig(synthetic, true)
	if synthetic.TLSConfig.MinVersion != tls.VersionTLS12 ||
		synthetic.TLSConfig.RootCAs != roots ||
		synthetic.TLSConfig.ServerName != "primary.internal" ||
		!synthetic.TLSConfig.InsecureSkipVerify ||
		len(synthetic.TLSConfig.Certificates) != 1 ||
		!slices.Equal(synthetic.TLSConfig.CurvePreferences, wantCurves) {
		t.Fatalf("applyInternalTLSToConnConfig did not preserve primary TLS fields: %+v", synthetic.TLSConfig)
	}
	fb0 := synthetic.Fallbacks[0].TLSConfig
	if fb0.MinVersion != tls.VersionTLS12 || fb0.RootCAs != roots || fb0.ServerName != "standby.internal" || !slices.Equal(fb0.CurvePreferences, wantCurves) {
		t.Fatalf("applyInternalTLSToConnConfig did not harden fallback TLSConfig: %+v", fb0)
	}
	if synthetic.Fallbacks[1].TLSConfig != nil {
		t.Fatal("expected nil fallback TLSConfig to remain nil")
	}
}

func TestPoolLogsWarnOnRLSViolationAndRetryExhaustion(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := &Pool{
		poolName: "tenant_pool",
		logger:   logger,
	}

	rlsErr := &pgconn.PgError{
		Code:      pgerrcode.InsufficientPrivilege,
		TableName: "sample_items",
		Message:   "new row violates row-level security policy",
	}
	if err := p.withRetry(t.Context(), 1, func() error { return rlsErr }); !errors.Is(err, rlsErr) {
		t.Fatalf("withRetry(RLS) err = %v, want %v", err, rlsErr)
	}
	if !strings.Contains(logBuf.String(), "db_rls_violation") || !strings.Contains(logBuf.String(), pgerrcode.InsufficientPrivilege) {
		t.Fatalf("expected WARN log for db_rls_violation, got: %s", logBuf.String())
	}

	logBuf.Reset()
	serErr := &pgconn.PgError{
		Code:    pgerrcode.SerializationFailure,
		Message: "could not serialize access",
	}
	if err := p.withRetry(t.Context(), 1, func() error { return serErr }); !errors.Is(err, serErr) {
		t.Fatalf("withRetry(40001) err = %v, want %v", err, serErr)
	}
	if !strings.Contains(logBuf.String(), "db_tx_retry_exhausted") || !strings.Contains(logBuf.String(), pgerrcode.SerializationFailure) {
		t.Fatalf("expected WARN log for db_tx_retry_exhausted, got: %s", logBuf.String())
	}
}

func TestSQLCSpanNameAndDirectRLSViolationTracer(t *testing.T) {
	t.Parallel()

	memExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(memExp))
	metricReader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
		_ = mp.Shutdown(context.WithoutCancel(t.Context()))
	})

	var logBuf bytes.Buffer
	cfg := DefaultPoolConfig()
	cfg.DSN = config.NewSecret("postgres://app_user:secret@127.0.0.1:5432/app_db?sslmode=disable")
	cfg.PoolName = "app"
	cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cfg.TracerProvider = tp
	cfg.MeterProvider = mp

	pCfg, inst, err := buildPgxPoolConfigWithMetrics(cfg)
	if err != nil {
		t.Fatalf("buildPgxPoolConfigWithMetrics failed: %v", err)
	}

	// 1. Valid sqlc query header appends query identifier to span name without leaking PII.
	parentCtx, parentSpan := tp.Tracer("test").Start(t.Context(), "req")
	qCtx := pCfg.ConnConfig.Tracer.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{
		SQL:  "-- name: ListTenantItems :many\nSELECT id FROM items WHERE email = 'alice@example.com'",
		Args: []any{"secret-value"},
	})
	pCfg.ConnConfig.Tracer.TraceQueryEnd(qCtx, nil, pgx.TraceQueryEndData{})

	// 2. Invalid or untrusted comment text falls back to bare SQL verb.
	badCtx := pCfg.ConnConfig.Tracer.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{
		SQL: "-- name: bad;drop_table\nUPDATE items SET name = 'x'",
	})
	pCfg.ConnConfig.Tracer.TraceQueryEnd(badCtx, nil, pgx.TraceQueryEndData{})

	// 3. Direct non-tx 42501 error is recorded by the pgx tracer.
	rlsErr := &pgconn.PgError{
		Code:      pgerrcode.InsufficientPrivilege,
		TableName: "items",
		Message:   "permission denied for table items",
	}
	directCtx := pCfg.ConnConfig.Tracer.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	pCfg.ConnConfig.Tracer.TraceQueryEnd(directCtx, nil, pgx.TraceQueryEndData{Err: rlsErr})

	// 4. Inside a tracked tx context, tracer + withRetry deduplicate so 42501 is recorded once.
	p := &Pool{
		poolName:      inst.poolName,
		logger:        cfg.Logger,
		rlsViolations: inst.rlsViolations,
	}
	trackedCtx := withRLSRecordTracker(parentCtx)
	if retryErr := p.withRetry(trackedCtx, 1, func() error {
		txQCtx := pCfg.ConnConfig.Tracer.TraceQueryStart(trackedCtx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		pCfg.ConnConfig.Tracer.TraceQueryEnd(txQCtx, nil, pgx.TraceQueryEndData{Err: rlsErr})
		return rlsErr
	}); !errors.Is(retryErr, rlsErr) {
		t.Fatalf("withRetry err = %v, want %v", retryErr, rlsErr)
	}
	parentSpan.End()

	var sawSQLCSpan, sawFallbackSpan bool
	for _, sp := range memExp.GetSpans() {
		switch sp.Name {
		case "SELECT ListTenantItems":
			sawSQLCSpan = true
		case "UPDATE":
			sawFallbackSpan = true
		}
		for _, kv := range sp.Attributes {
			if strings.Contains(kv.Value.String(), "alice@example.com") || strings.Contains(kv.Value.String(), "secret-value") {
				t.Fatalf("PII leaked in span %q attr %s=%q", sp.Name, kv.Key, kv.Value.String())
			}
		}
	}
	if !sawSQLCSpan || !sawFallbackSpan {
		t.Fatalf("expected sqlc span (%v) and fallback UPDATE span (%v)", sawSQLCSpan, sawFallbackSpan)
	}

	var rm metricdata.ResourceMetrics
	if err := metricReader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}
	var rlsCount int64
	var sawSelectMetricOp bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "db.rls.violations":
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						rlsCount += dp.Value
					}
				}
			case "db.client.operation.duration":
				if hist, ok := m.Data.(metricdata.Histogram[float64]); ok {
					for _, dp := range hist.DataPoints {
						if op, ok := dp.Attributes.Value("db.operation.name"); ok && op.AsString() == "SELECT" {
							sawSelectMetricOp = true
						}
					}
				}
			}
		}
	}
	if rlsCount != 2 {
		t.Fatalf("db.rls.violations = %d, want 2 (1 direct + 1 deduplicated tx)", rlsCount)
	}
	if !sawSelectMetricOp {
		t.Fatal("expected db.client.operation.duration metric db.operation.name to remain low-cardinality SELECT")
	}
	if gotLogs := strings.Count(logBuf.String(), "db_rls_violation"); gotLogs != 2 {
		t.Fatalf("db_rls_violation WARN log count = %d, want 2: %s", gotLogs, logBuf.String())
	}
}

func TestClampStatementTimeoutMillis(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   time.Duration
		want int64
	}{
		{name: "sub_millisecond_nanosecond", in: time.Nanosecond, want: 1},
		{name: "sub_millisecond_half_ms", in: 500 * time.Microsecond, want: 1},
		{name: "exact_one_millisecond", in: time.Millisecond, want: 1},
		{name: "standard_three_seconds", in: 3 * time.Second, want: 3000},
		{name: "pg_int32_max_boundary", in: time.Duration(math.MaxInt32) * time.Millisecond, want: math.MaxInt32},
		{name: "pg_int32_max_plus_one_ms", in: time.Duration(math.MaxInt32+1) * time.Millisecond, want: math.MaxInt32},
		{name: "max_duration_clamped", in: time.Duration(math.MaxInt64), want: math.MaxInt32},
	}

	for _, tc := range cases {
		if got := clampStatementTimeoutMillis(tc.in); got != tc.want {
			t.Errorf("%s: clampStatementTimeoutMillis(%v) = %d, want %d", tc.name, tc.in, got, tc.want)
		}
	}
}

func (r fakeRoleCheckRow) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	if len(dest) != 3 {
		return errors.New("column count mismatch")
	}
	namePtr, ok := dest[0].(*string)
	if !ok {
		return errors.New("unexpected role name scan target")
	}
	superPtr, ok := dest[1].(*bool)
	if !ok {
		return errors.New("unexpected rolsuper scan target")
	}
	bypassPtr, ok := dest[2].(*bool)
	if !ok {
		return errors.New("unexpected rolbypassrls scan target")
	}
	*namePtr = r.roleName
	*superPtr = r.rolSuper
	*bypassPtr = r.rolBypassRLS
	return nil
}

func (f *contextCheckingScopeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	_, hasDeadline := ctx.Deadline()
	f.execCtxHasDeadline = append(f.execCtxHasDeadline, hasDeadline)
	f.execCtxCanceled = append(f.execCtxCanceled, ctx.Err() != nil)
	return f.fakeScopeTx.Exec(ctx, sql, args...)
}

func TestWithScopedGUCAndResetScopedGUCUnitContracts(t *testing.T) {
	t.Parallel()

	// 1. Rejects invalid names, kernel-reserved scope GUCs, and nil callback.
	for _, bad := range []string{"", "foo", "app.", "app.Upper", "app.bad-name", gucTenantID, gucGlobalTx, gucActorID} {
		if err := WithScopedGUC(t.Context(), raw.NewGlobalTx(&fakeScopeTx{}), bad, "v", func(context.Context) error {
			t.Fatalf("callback must not execute for invalid GUC %q", bad)
			return nil
		}); !errors.Is(err, ErrInvalidScopedGUC) {
			t.Fatalf("WithScopedGUC(%q) err = %v, want ErrInvalidScopedGUC", bad, err)
		}
		if err := ResetScopedGUC(t.Context(), raw.NewGlobalTx(&fakeScopeTx{}), bad, nil); !errors.Is(err, ErrInvalidScopedGUC) {
			t.Fatalf("ResetScopedGUC(%q) err = %v, want ErrInvalidScopedGUC", bad, err)
		}
	}
	if err := WithScopedGUC(t.Context(), raw.NewGlobalTx(&fakeScopeTx{}), "app.custom_token", "v", nil); err == nil {
		t.Fatal("expected nil callback error from WithScopedGUC")
	}

	// 2. Saves and restores prior non-empty value even when caller ctx is canceled before exit.
	prior := "outer-secret-hash"
	ft := &contextCheckingScopeTx{}
	ft.initialVals = []*string{&prior}
	cancelCtx, cancel := context.WithCancel(t.Context())
	if err := WithScopedGUC(cancelCtx, raw.NewGlobalTx(ft), "app.custom_token", "inner-hash", func(context.Context) error {
		cancel()
		return nil
	}); err != nil {
		t.Fatalf("WithScopedGUC canceled restore failed: %v", err)
	}
	if len(ft.readSQLs) != 1 || len(ft.execSQLs) != 2 {
		t.Fatalf("reads=%d execs=%d, want 1 read + 2 execs", len(ft.readSQLs), len(ft.execSQLs))
	}
	if !slices.Equal(ft.execArgs[0], []any{"app.custom_token", "inner-hash"}) ||
		!slices.Equal(ft.execArgs[1], []any{"app.custom_token", prior}) {
		t.Fatalf("execArgs = %v, want set inner-hash then restore %q", ft.execArgs, prior)
	}
	if !ft.execCtxHasDeadline[1] || ft.execCtxCanceled[1] {
		t.Fatalf("restore must use bounded non-canceled context: hasDeadline=%v canceled=%v", ft.execCtxHasDeadline[1], ft.execCtxCanceled[1])
	}

	// 3. Restores nil prior value to empty string and propagates fn error directly when restore succeeds.
	fnBoom := errors.New("query failed")
	ftNilPrior := &fakeScopeTx{initialVals: []*string{nil}}
	if err := WithScopedGUC(t.Context(), raw.NewTx(ftNilPrior), "app.custom_token", "abc", func(context.Context) error {
		return fnBoom
	}); !errors.Is(err, fnBoom) || errors.Is(err, ErrScopedGUCRestore) {
		t.Fatalf("WithScopedGUC fn error = %v, want bare %v", err, fnBoom)
	}
	if !slices.Equal(ftNilPrior.execArgs[1], []any{"app.custom_token", ""}) {
		t.Fatalf("restore args for nil prior = %v, want [app.custom_token \"\"]", ftNilPrior.execArgs[1])
	}

	// 4. Fails closed on non-aborted restore failure (both when fn returns nil and when fn returns an error).
	restoreBoom := errors.New("connection dropped")
	ftRestoreFail := &fakeScopeTx{
		initialVals: []*string{nil},
		execErrAt:   map[int]error{1: restoreBoom},
	}
	err := WithScopedGUC(t.Context(), raw.NewGlobalTx(ftRestoreFail), "app.custom_token", "abc", func(context.Context) error { return nil })
	if !errors.Is(err, ErrScopedGUCRestore) || !errors.Is(err, restoreBoom) {
		t.Fatalf("expected ErrScopedGUCRestore wrapping restoreBoom, got %v", err)
	}

	ftJoined := &fakeScopeTx{
		initialVals: []*string{nil},
		execErrAt:   map[int]error{1: restoreBoom},
	}
	err = WithScopedGUC(t.Context(), raw.NewGlobalTx(ftJoined), "app.custom_token", "abc", func(context.Context) error { return fnBoom })
	if !errors.Is(err, fnBoom) || !errors.Is(err, ErrScopedGUCRestore) || !errors.Is(err, restoreBoom) {
		t.Fatalf("expected joined fnBoom + ErrScopedGUCRestore + restoreBoom, got %v", err)
	}

	// 5. Suppresses 25P02 ONLY when fn failed; surfaces 25P02 when fn returned nil; suppresses ErrTxClosed.
	abortedErr := &pgconn.PgError{Code: pgerrcode.InFailedSQLTransaction}
	ftAbortedFnErr := &fakeScopeTx{initialVals: []*string{nil}, execErrAt: map[int]error{1: abortedErr}}
	if err := WithScopedGUC(t.Context(), raw.NewGlobalTx(ftAbortedFnErr), "app.custom_token", "abc", func(context.Context) error {
		return fnBoom
	}); !errors.Is(err, fnBoom) || errors.Is(err, ErrScopedGUCRestore) {
		t.Fatalf("expected 25P02 suppressed when fn failed, got %v", err)
	}

	ftAbortedNilFn := &fakeScopeTx{initialVals: []*string{nil}, execErrAt: map[int]error{1: abortedErr}}
	if err := WithScopedGUC(t.Context(), raw.NewGlobalTx(ftAbortedNilFn), "app.custom_token", "abc", func(context.Context) error {
		return nil
	}); !errors.Is(err, ErrScopedGUCRestore) {
		t.Fatalf("expected 25P02 to fail closed when fn returned nil, got %v", err)
	}

	ftClosed := &fakeScopeTx{initialVals: []*string{nil}, execErrAt: map[int]error{1: pgx.ErrTxClosed}}
	if err := ResetScopedGUC(t.Context(), raw.NewGlobalTx(ftClosed), "app.custom_token", fnBoom); !errors.Is(err, fnBoom) || errors.Is(err, ErrScopedGUCRestore) {
		t.Fatalf("expected ErrTxClosed suppressed on ResetScopedGUC, got %v", err)
	}
}

func TestPoolRegisterExtraResetGUCsAndRoleEnforcementUnits(t *testing.T) {
	t.Parallel()

	// 1. RegisterExtraResetGUCs merges atomically, deduplicates, and rejects invalid names without mutating snapshot.
	var p Pool
	if got := p.ExtraResetGUCs(); len(got) != 0 {
		t.Fatalf("zero Pool ExtraResetGUCs = %v, want empty", got)
	}
	if err := p.RegisterExtraResetGUCs("app.z_scope", "app.a_scope", "app.z_scope", gucTenantID); err != nil {
		t.Fatalf("RegisterExtraResetGUCs valid: %v", err)
	}
	if got, want := p.ExtraResetGUCs(), []string{"app.a_scope", "app.z_scope"}; !slices.Equal(got, want) {
		t.Fatalf("ExtraResetGUCs = %v, want %v", got, want)
	}
	if err := p.RegisterExtraResetGUCs("bad_name"); !errors.Is(err, ErrInvalidScopedGUC) {
		t.Fatalf("RegisterExtraResetGUCs invalid = %v, want ErrInvalidScopedGUC", err)
	}
	if got, want := p.ExtraResetGUCs(), []string{"app.a_scope", "app.z_scope"}; !slices.Equal(got, want) {
		t.Fatalf("invalid registration mutated ExtraResetGUCs: %v", got)
	}

	var wg sync.WaitGroup
	for _, guc := range []string{"app.b_scope", "app.c_scope", "app.d_scope", "app.e_scope"} {
		wg.Go(func() {
			if err := p.RegisterExtraResetGUCs(guc); err != nil {
				t.Errorf("concurrent RegisterExtraResetGUCs(%q): %v", guc, err)
			}
		})
	}
	wg.Wait()
	if got, want := p.ExtraResetGUCs(), []string{"app.a_scope", "app.b_scope", "app.c_scope", "app.d_scope", "app.e_scope", "app.z_scope"}; !slices.Equal(got, want) {
		t.Fatalf("concurrent ExtraResetGUCs = %v, want %v", got, want)
	}

	// 2. VerifyTenantPoolEnforcesRLS fails closed on nil pool and rejects SUPERUSER / BYPASSRLS roles.
	if err := (*Pool)(nil).VerifyTenantPoolEnforcesRLS(t.Context()); err == nil {
		t.Fatal("expected nil *Pool VerifyTenantPoolEnforcesRLS to fail closed")
	}
	if err := p.VerifyTenantPoolEnforcesRLS(t.Context()); err == nil {
		t.Fatal("expected zero *Pool VerifyTenantPoolEnforcesRLS to fail closed")
	}

	if err := verifyRoleEnforcesRLS(fakeRoleCheckRow{roleName: "role_app_tenant", rolSuper: false, rolBypassRLS: false}); err != nil {
		t.Fatalf("expected non-superuser non-bypassrls role to pass, got %v", err)
	}
	for _, tc := range []struct {
		name string
		row  fakeRoleCheckRow
		want error
	}{
		{name: "superuser", row: fakeRoleCheckRow{roleName: "postgres", rolSuper: true, rolBypassRLS: false}, want: ErrRLSBypassRole},
		{name: "bypassrls", row: fakeRoleCheckRow{roleName: "role_bad", rolSuper: false, rolBypassRLS: true}, want: ErrRLSBypassRole},
		{name: "both", row: fakeRoleCheckRow{roleName: "memoh", rolSuper: true, rolBypassRLS: true}, want: ErrRLSBypassRole},
	} {
		if err := verifyRoleEnforcesRLS(tc.row); !errors.Is(err, tc.want) {
			t.Fatalf("%s: verifyRoleEnforcesRLS = %v, want %v", tc.name, err, tc.want)
		}
	}
	queryErr := errors.New("pg_roles unavailable")
	if err := verifyRoleEnforcesRLS(fakeRoleCheckRow{scanErr: queryErr}); !errors.Is(err, queryErr) {
		t.Fatalf("query error: verifyRoleEnforcesRLS = %v, want %v", err, queryErr)
	}
}
