package harness

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestDetectRedundantBTreeIndexesUnit(t *testing.T) {
	t.Parallel()

	const (
		optAscNullsLast   int16 = 0x0000
		optDescNullsFirst int16 = 0x0003
		optDescNullsLast  int16 = 0x0001
	)

	base := []CatalogBTreeIndex{
		{
			SchemaName:        "public",
			TableName:         "items",
			IndexName:         "items_pkey",
			IsUnique:          true,
			IsPrimary:         true,
			IsConstraint:      true,
			KeyDefs:           []string{"id"},
			AllDefs:           []string{"id"},
			KeyOptions:        []int16{optAscNullsLast},
			KeyOpclasses:      []string{"2994"},
			KeyCollations:     []string{"0"},
			LeadingAttnum:     1,
			LeadingColNotNull: true,
			IsSinglePlainCol:  true,
		},
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_id_created",
			KeyDefs:       []string{"id", "created_at"},
			AllDefs:       []string{"id", "created_at"},
			KeyOptions:    []int16{optAscNullsLast, optDescNullsFirst},
			KeyOpclasses:  []string{"2994", "3128"},
			KeyCollations: []string{"0", "0"},
			LeadingAttnum: 1,
		},
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_tenant",
			KeyDefs:       []string{"tenant_id"},
			AllDefs:       []string{"tenant_id"},
			KeyOptions:    []int16{optAscNullsLast},
			KeyOpclasses:  []string{"2994"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 2,
		},
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_tenant_created",
			KeyDefs:       []string{"tenant_id", "created_at"},
			AllDefs:       []string{"tenant_id", "created_at"},
			KeyOptions:    []int16{optAscNullsLast, optDescNullsFirst},
			KeyOpclasses:  []string{"2994", "3128"},
			KeyCollations: []string{"0", "0"},
			LeadingAttnum: 2,
		},
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_created_desc",
			KeyDefs:       []string{"created_at"},
			AllDefs:       []string{"created_at"},
			KeyOptions:    []int16{optDescNullsFirst},
			KeyOpclasses:  []string{"3128"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 3,
		},
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_created_asc_id_asc",
			KeyDefs:       []string{"created_at", "id"},
			AllDefs:       []string{"created_at", "id"},
			KeyOptions:    []int16{optAscNullsLast, optAscNullsLast},
			KeyOpclasses:  []string{"3128", "2994"},
			KeyCollations: []string{"0", "0"},
			LeadingAttnum: 3,
		},
		// Non-redundant: explicit NULLS LAST differs from default DESC NULLS FIRST / backward ASC NULLS LAST.
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_created_desc_nulls_last",
			KeyDefs:       []string{"created_at"},
			AllDefs:       []string{"created_at"},
			KeyOptions:    []int16{optDescNullsLast},
			KeyOpclasses:  []string{"3128"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 3,
		},
		// Non-redundant: distinct partial predicate.
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_tenant_pending",
			PredExpr:      "(status = 'PENDING'::text)",
			KeyDefs:       []string{"tenant_id"},
			AllDefs:       []string{"tenant_id"},
			KeyOptions:    []int16{optAscNullsLast},
			KeyOpclasses:  []string{"2994"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 2,
		},
		// Non-redundant: narrower covering index carries an extra INCLUDE column.
		{
			SchemaName:    "public",
			TableName:     "items",
			IndexName:     "idx_items_tenant_include_status",
			KeyDefs:       []string{"tenant_id"},
			IncludeDefs:   []string{"status"},
			AllDefs:       []string{"tenant_id", "status"},
			KeyOptions:    []int16{optAscNullsLast},
			KeyOpclasses:  []string{"2994"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 2,
		},
		// Redundant: alphabetically earlier narrower index strictly dominated by wider INCLUDE index.
		{
			SchemaName:    "public",
			TableName:     "orders",
			IndexName:     "idx_a_orders_tenant",
			KeyDefs:       []string{"tenant_id"},
			AllDefs:       []string{"tenant_id"},
			KeyOptions:    []int16{optAscNullsLast},
			KeyOpclasses:  []string{"2994"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 2,
		},
		{
			SchemaName:    "public",
			TableName:     "orders",
			IndexName:     "idx_z_orders_tenant_covering",
			KeyDefs:       []string{"tenant_id"},
			IncludeDefs:   []string{"status"},
			AllDefs:       []string{"tenant_id", "status"},
			KeyOptions:    []int16{optAscNullsLast},
			KeyOpclasses:  []string{"2994"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 2,
		},
		// Redundant: alphabetically earlier unique index strictly dominated by unique INCLUDE index.
		{
			SchemaName:    "public",
			TableName:     "orders",
			IndexName:     "uq_a_orders_code",
			IsUnique:      true,
			KeyDefs:       []string{"code"},
			AllDefs:       []string{"code"},
			KeyOptions:    []int16{optAscNullsLast},
			KeyOpclasses:  []string{"3126"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 4,
		},
		{
			SchemaName:    "public",
			TableName:     "orders",
			IndexName:     "uq_z_orders_code_covering",
			IsUnique:      true,
			KeyDefs:       []string{"code"},
			IncludeDefs:   []string{"status"},
			AllDefs:       []string{"code", "status"},
			KeyOptions:    []int16{optAscNullsLast},
			KeyOpclasses:  []string{"3126"},
			KeyCollations: []string{"0"},
			LeadingAttnum: 4,
		},
		// Nullable UNIQUE NULLS NOT DISTINCT (col ASC NULLS LAST):
		// subsumes (col ASC NULLS LAST, created_at) but NOT (col DESC NULLS LAST, created_at).
		{
			SchemaName:       "public",
			TableName:        "profiles",
			IndexName:        "uq_profiles_handle",
			IsUnique:         true,
			IsConstraint:     true,
			NullsNotDistinct: true,
			KeyDefs:          []string{"handle"},
			AllDefs:          []string{"handle"},
			KeyOptions:       []int16{optAscNullsLast},
			KeyOpclasses:     []string{"3126"},
			KeyCollations:    []string{"0"},
			LeadingAttnum:    2,
			IsSinglePlainCol: true,
		},
		{
			SchemaName:    "public",
			TableName:     "profiles",
			IndexName:     "idx_profiles_handle_asc_created",
			KeyDefs:       []string{"handle", "created_at"},
			AllDefs:       []string{"handle", "created_at"},
			KeyOptions:    []int16{optAscNullsLast, optDescNullsFirst},
			KeyOpclasses:  []string{"3126", "3128"},
			KeyCollations: []string{"0", "0"},
			LeadingAttnum: 2,
		},
		{
			SchemaName:    "public",
			TableName:     "profiles",
			IndexName:     "idx_profiles_handle_desc_nulls_last_created",
			KeyDefs:       []string{"handle", "created_at"},
			AllDefs:       []string{"handle", "created_at"},
			KeyOptions:    []int16{optDescNullsLast, optDescNullsFirst},
			KeyOpclasses:  []string{"3126", "3128"},
			KeyCollations: []string{"0", "0"},
			LeadingAttnum: 2,
		},
	}

	findings := DetectRedundantBTreeIndexes(base)
	got := make(map[string]string, len(findings))
	for _, f := range findings {
		got[f.IndexName] = f.SubsumedBy
	}
	want := map[string]string{
		"idx_items_id_created":            "items_pkey",
		"idx_items_tenant":                "idx_items_tenant_created",
		"idx_items_created_desc":          "idx_items_created_asc_id_asc",
		"idx_a_orders_tenant":             "idx_z_orders_tenant_covering",
		"uq_a_orders_code":                "uq_z_orders_code_covering",
		"idx_profiles_handle_asc_created": "uq_profiles_handle",
	}
	if len(got) != len(want) {
		t.Fatalf("unexpected redundant findings: got=%v want=%v (all=%v)", got, want, findings)
	}
	for name, sub := range want {
		if got[name] != sub {
			t.Fatalf("index %q subsumed by %q, want %q", name, got[name], sub)
		}
	}
}

func TestFindRedundantBTreeIndexesPostgres18Catalog(t *testing.T) {
	ctx := t.Context()
	stack := StartEmpty(t)
	dsn := stack.Migrator.DSN.ExposeSecret()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	const setupDDL = `
CREATE SCHEMA idx_hygiene_test;
CREATE TABLE idx_hygiene_test.samples (
	id UUID PRIMARY KEY,
	tenant_id UUID NOT NULL,
	nullable_code TEXT UNIQUE,
	nonnull_code TEXT NOT NULL UNIQUE,
	status TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL
);

-- Redundant: leading prefix of idx_samples_tenant_created.
CREATE INDEX idx_samples_tenant ON idx_hygiene_test.samples (tenant_id);
CREATE INDEX idx_samples_tenant_created ON idx_hygiene_test.samples (tenant_id, created_at DESC, id DESC);

-- Redundant: single-column NOT NULL UNIQUE already identifies at most 1 row.
CREATE INDEX idx_samples_nonnull_code_created ON idx_hygiene_test.samples (nonnull_code, created_at DESC);

-- Non-redundant: nullable UNIQUE allows many NULL rows, so (nullable_code, created_at DESC) is useful.
CREATE INDEX idx_samples_nullable_code_created ON idx_hygiene_test.samples (nullable_code, created_at DESC);

-- Non-redundant: different opclass (text_pattern_ops vs default text_ops).
CREATE INDEX idx_samples_nonnull_code_pattern ON idx_hygiene_test.samples (nonnull_code text_pattern_ops);

-- Non-redundant: partial predicate differs from non-partial wider index.
CREATE INDEX idx_samples_tenant_failed ON idx_hygiene_test.samples (tenant_id) WHERE status = 'FAILED';

-- Non-redundant: mixed direction cannot be served by forward/backward scan of (created_at DESC, id DESC).
CREATE INDEX idx_samples_created_desc_id_desc ON idx_hygiene_test.samples (created_at DESC, id DESC);
CREATE INDEX idx_samples_created_desc_id_asc ON idx_hygiene_test.samples (created_at DESC, id ASC);
`
	if _, execErr := conn.Exec(ctx, setupDDL); execErr != nil {
		t.Fatalf("create test schema: %v", execErr)
	}

	findings, err := FindRedundantBTreeIndexes(ctx, dsn, "idx_hygiene_test")
	if err != nil {
		t.Fatalf("FindRedundantBTreeIndexes: %v", err)
	}
	got := make(map[string]bool, len(findings))
	for _, f := range findings {
		got[f.IndexName] = true
	}
	want := map[string]bool{
		"idx_samples_tenant":               true,
		"idx_samples_nonnull_code_created": true,
	}
	if len(got) != len(want) {
		t.Fatalf("unexpected Postgres 18 catalog findings: got=%v want=%v (details=%v)", got, want, findings)
	}
	for name := range want {
		if !got[name] {
			t.Fatalf("expected redundant index %q to be detected; got=%v", name, findings)
		}
	}
}
