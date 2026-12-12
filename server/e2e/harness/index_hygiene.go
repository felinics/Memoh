package harness

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

const (
	// PostgreSQL pg_index.indoption bit flags (pg_index.h):
	// bit 0 = INDOPTION_DESC, bit 1 = INDOPTION_NULLS_FIRST.
	// Scanning a B-tree backward flips both bits simultaneously.
	indOptionReverseMask int16 = 0x0003

	pgCatalogBTreeIndexesQuery = `
SELECT
	n.nspname                                        AS schema_name,
	t.relname                                        AS table_name,
	c.relname                                        AS index_name,
	i.indisunique                                    AS is_unique,
	i.indisprimary                                   AS is_primary,
	EXISTS (
		SELECT 1
		FROM pg_catalog.pg_constraint con
		WHERE con.conindid = i.indexrelid
	)                                                AS is_constraint,
	i.indnullsnotdistinct                            AS nulls_not_distinct,
	COALESCE(pg_get_expr(i.indpred, i.indrelid), '') AS pred_expr,
	ARRAY(
		SELECT pg_get_indexdef(i.indexrelid, gs, false)
		FROM generate_series(1, i.indnkeyatts) AS gs
	)                                                AS key_defs,
	ARRAY(
		SELECT pg_get_indexdef(i.indexrelid, gs, false)
		FROM generate_series(i.indnkeyatts + 1, i.indnatts) AS gs
	)                                                AS include_defs,
	ARRAY(
		SELECT pg_get_indexdef(i.indexrelid, gs, false)
		FROM generate_series(1, i.indnatts) AS gs
	)                                                AS all_defs,
	ARRAY(
		SELECT elem
		FROM unnest(i.indoption::int2[]) WITH ORDINALITY AS u(elem, ord)
		WHERE ord <= i.indnkeyatts
		ORDER BY ord
	)                                                AS key_options,
	ARRAY(
		SELECT elem::text
		FROM unnest(i.indclass::oid[]) WITH ORDINALITY AS u(elem, ord)
		WHERE ord <= i.indnkeyatts
		ORDER BY ord
	)                                                AS key_opclasses,
	ARRAY(
		SELECT elem::text
		FROM unnest(i.indcollation::oid[]) WITH ORDINALITY AS u(elem, ord)
		WHERE ord <= i.indnkeyatts
		ORDER BY ord
	)                                                AS key_collations,
	COALESCE(
		(SELECT elem FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS u(elem, ord) WHERE ord = 1),
		0
	)::int2                                          AS leading_attnum,
	COALESCE(
		(
			SELECT a.attnotnull
			FROM pg_catalog.pg_attribute a
			WHERE a.attrelid = i.indrelid
			  AND a.attnum = (
				  SELECT elem FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS u(elem, ord) WHERE ord = 1
			  )
			  AND a.attnum > 0
		),
		false
	)                                                AS leading_col_not_null,
	(
		i.indnkeyatts = 1
		AND COALESCE(
			(SELECT elem FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS u(elem, ord) WHERE ord = 1),
			0
		) > 0
	)                                                AS is_single_plain_col,
	pg_get_indexdef(i.indexrelid)                    AS full_def
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class c     ON c.oid = i.indexrelid
JOIN pg_catalog.pg_class t     ON t.oid = i.indrelid
JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
JOIN pg_catalog.pg_am am       ON am.oid = c.relam
WHERE n.nspname = ANY($1::text[])
  AND am.amname = 'btree'
  AND i.indisvalid
  AND i.indisready
  AND t.relname NOT LIKE 'goose_%'
  AND t.relname NOT LIKE 'river_%'
ORDER BY n.nspname, t.relname, c.relname
`
)

// CatalogBTreeIndex describes an active PostgreSQL B-tree index loaded from pg_catalog.pg_index.
type CatalogBTreeIndex struct {
	SchemaName        string
	TableName         string
	IndexName         string
	IsUnique          bool
	IsPrimary         bool
	IsConstraint      bool
	NullsNotDistinct  bool
	PredExpr          string
	KeyDefs           []string
	IncludeDefs       []string
	AllDefs           []string
	KeyOptions        []int16
	KeyOpclasses      []string
	KeyCollations     []string
	LeadingAttnum     int16
	LeadingColNotNull bool
	IsSinglePlainCol  bool
	FullDef           string
}

// RedundantIndexFinding reports a B-tree index subsumed by another index on the same table.
type RedundantIndexFinding struct {
	SchemaName string
	TableName  string
	IndexName  string
	SubsumedBy string
	Reason     string
	FullDef    string
}

func (f RedundantIndexFinding) String() string {
	return fmt.Sprintf(
		"%s.%s: index %q is redundant (%s: subsumed by %q) [%s]",
		f.SchemaName, f.TableName, f.IndexName, f.Reason, f.SubsumedBy, f.FullDef,
	)
}

// AssertZeroRedundantBTreeIndexes inspects PostgreSQL's live pg_catalog.pg_index across schemas
// and fails the test if any B-tree index is subsumed by a wider or unique index on the same table.
func AssertZeroRedundantBTreeIndexes(tb testing.TB, dsn string, schemas ...string) {
	tb.Helper()
	findings, err := FindRedundantBTreeIndexes(tb.Context(), dsn, schemas...)
	if err != nil {
		tb.Fatalf("FindRedundantBTreeIndexes(%v): %v", schemas, err)
	}
	if len(findings) == 0 {
		return
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "found %d redundant B-tree index(es) in schemas %v:\n", len(findings), schemas)
	for _, f := range findings {
		fmt.Fprintf(&sb, "  - %s\n", f.String())
	}
	tb.Fatal(sb.String())
}

// FindRedundantBTreeIndexes loads all valid B-tree indexes from pg_catalog.pg_index for schemas
// and returns every redundant index detected via catalog metadata.
func FindRedundantBTreeIndexes(ctx context.Context, dsn string, schemas ...string) ([]RedundantIndexFinding, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	indexes, err := loadCatalogBTreeIndexes(ctx, conn, schemas)
	if err != nil {
		return nil, err
	}
	return DetectRedundantBTreeIndexes(indexes), nil
}

// DetectRedundantBTreeIndexes evaluates a sorted slice of catalog B-tree index descriptors
// and returns every index subsumed by another index on the same table.
func DetectRedundantBTreeIndexes(indexes []CatalogBTreeIndex) []RedundantIndexFinding {
	byTable := make(map[string][]CatalogBTreeIndex)
	var tableOrder []string
	for _, idx := range indexes {
		key := idx.SchemaName + "." + idx.TableName
		if _, exists := byTable[key]; !exists {
			tableOrder = append(tableOrder, key)
		}
		byTable[key] = append(byTable[key], idx)
	}
	slices.Sort(tableOrder)

	findings := make([]RedundantIndexFinding, 0, len(tableOrder))
	for _, tableKey := range tableOrder {
		findings = append(findings, detectTableRedundantBTreeIndexes(byTable[tableKey])...)
	}
	return findings
}

func loadCatalogBTreeIndexes(ctx context.Context, conn *pgx.Conn, schemas []string) ([]CatalogBTreeIndex, error) {
	rows, err := conn.Query(ctx, pgCatalogBTreeIndexesQuery, schemas)
	if err != nil {
		return nil, fmt.Errorf("query pg_catalog B-tree indexes: %w", err)
	}
	defer rows.Close()

	var out []CatalogBTreeIndex
	for rows.Next() {
		var idx CatalogBTreeIndex
		if scanErr := rows.Scan(
			&idx.SchemaName,
			&idx.TableName,
			&idx.IndexName,
			&idx.IsUnique,
			&idx.IsPrimary,
			&idx.IsConstraint,
			&idx.NullsNotDistinct,
			&idx.PredExpr,
			&idx.KeyDefs,
			&idx.IncludeDefs,
			&idx.AllDefs,
			&idx.KeyOptions,
			&idx.KeyOpclasses,
			&idx.KeyCollations,
			&idx.LeadingAttnum,
			&idx.LeadingColNotNull,
			&idx.IsSinglePlainCol,
			&idx.FullDef,
		); scanErr != nil {
			return nil, fmt.Errorf("scan pg_catalog B-tree index: %w", scanErr)
		}
		out = append(out, idx)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pg_catalog B-tree indexes: %w", err)
	}
	return out, nil
}

func detectTableRedundantBTreeIndexes(tableIndexes []CatalogBTreeIndex) []RedundantIndexFinding {
	var findings []RedundantIndexFinding
	for i, cand := range tableIndexes {
		if cand.IsPrimary || cand.IsConstraint {
			continue
		}
		if f, ok := findCatalogSubsumingIndex(i, cand, tableIndexes); ok {
			findings = append(findings, f)
		}
	}
	return findings
}

func findCatalogSubsumingIndex(candIdx int, cand CatalogBTreeIndex, tableIndexes []CatalogBTreeIndex) (RedundantIndexFinding, bool) {
	for j, other := range tableIndexes {
		if j == candIdx {
			continue
		}
		if reason, ok := checkCatalogPrefixSubsumed(cand, other); ok {
			return RedundantIndexFinding{
				SchemaName: cand.SchemaName,
				TableName:  cand.TableName,
				IndexName:  cand.IndexName,
				SubsumedBy: other.IndexName,
				Reason:     reason,
				FullDef:    cand.FullDef,
			}, true
		}
		if reason, ok := checkCatalogSingleColUniqueSubsumed(cand, other); ok {
			return RedundantIndexFinding{
				SchemaName: cand.SchemaName,
				TableName:  cand.TableName,
				IndexName:  cand.IndexName,
				SubsumedBy: other.IndexName,
				Reason:     reason,
				FullDef:    cand.FullDef,
			}, true
		}
	}
	return RedundantIndexFinding{}, false
}

func checkCatalogPrefixSubsumed(cand, other CatalogBTreeIndex) (string, bool) {
	if cand.PredExpr != other.PredExpr || len(cand.KeyDefs) == 0 || len(cand.KeyDefs) > len(other.KeyDefs) {
		return "", false
	}
	if !catalogKeysPrefixMatch(cand, other) || !catalogIncludesCovered(cand.IncludeDefs, other.AllDefs) {
		return "", false
	}
	if cand.IsUnique {
		return checkCatalogDuplicateUnique(cand, other)
	}
	if len(cand.KeyDefs) == len(other.KeyDefs) && !other.IsUnique {
		if catalogIncludesCovered(other.IncludeDefs, cand.AllDefs) && cand.IndexName < other.IndexName {
			return "", false
		}
	}
	return "leading B-tree keys are a prefix of wider index", true
}

func checkCatalogDuplicateUnique(cand, other CatalogBTreeIndex) (string, bool) {
	if !other.IsUnique || len(cand.KeyDefs) != len(other.KeyDefs) || cand.NullsNotDistinct != other.NullsNotDistinct {
		return "", false
	}
	if !other.IsPrimary && !other.IsConstraint &&
		catalogIncludesCovered(other.IncludeDefs, cand.AllDefs) &&
		cand.IndexName < other.IndexName {
		return "", false
	}
	return "duplicate unique index", true
}

func checkCatalogSingleColUniqueSubsumed(cand, other CatalogBTreeIndex) (string, bool) {
	if !isNonPartialSingleColUnique(other) || cand.IsUnique || cand.PredExpr != "" {
		return "", false
	}
	if !leadingKeyMatchesCatalogUnique(cand, other) || !catalogIncludesCovered(cand.IncludeDefs, other.AllDefs) {
		return "", false
	}
	if other.IsPrimary || other.LeadingColNotNull {
		return "leading NOT NULL unique column already uniquely identifies each row", true
	}
	return "leading NULLS NOT DISTINCT unique column already uniquely identifies each row", true
}

func isNonPartialSingleColUnique(idx CatalogBTreeIndex) bool {
	if !idx.IsUnique || idx.PredExpr != "" || !idx.IsSinglePlainCol {
		return false
	}
	return idx.IsPrimary || idx.NullsNotDistinct || idx.LeadingColNotNull
}

func leadingKeyMatchesCatalogUnique(cand, other CatalogBTreeIndex) bool {
	if cand.LeadingAttnum <= 0 || cand.LeadingAttnum != other.LeadingAttnum {
		return false
	}
	if len(cand.KeyOpclasses) == 0 || len(other.KeyOpclasses) == 0 ||
		len(cand.KeyOptions) == 0 || len(other.KeyOptions) == 0 {
		return false
	}
	if cand.KeyOpclasses[0] != other.KeyOpclasses[0] || cand.KeyCollations[0] != other.KeyCollations[0] {
		return false
	}
	if !other.IsPrimary && !other.LeadingColNotNull {
		return cand.KeyOptions[0] == other.KeyOptions[0] ||
			cand.KeyOptions[0] == (other.KeyOptions[0]^indOptionReverseMask)
	}
	return true
}

func catalogKeysPrefixMatch(cand, other CatalogBTreeIndex) bool {
	if !hasComparableKeyMetadata(cand, other) {
		return false
	}
	forwardOK := true
	backwardOK := true
	for i := range cand.KeyDefs {
		if !catalogKeySlotEqual(cand, other, i) {
			return false
		}
		if cand.KeyOptions[i] != other.KeyOptions[i] {
			forwardOK = false
		}
		if cand.KeyOptions[i] != (other.KeyOptions[i] ^ indOptionReverseMask) {
			backwardOK = false
		}
		if !forwardOK && !backwardOK {
			return false
		}
	}
	return forwardOK || backwardOK
}

func hasComparableKeyMetadata(cand, other CatalogBTreeIndex) bool {
	n := len(cand.KeyDefs)
	return n <= len(other.KeyDefs) &&
		len(cand.KeyOptions) == n && len(cand.KeyOpclasses) == n && len(cand.KeyCollations) == n &&
		len(other.KeyOptions) >= n && len(other.KeyOpclasses) >= n && len(other.KeyCollations) >= n
}

func catalogKeySlotEqual(cand, other CatalogBTreeIndex, i int) bool {
	return cand.KeyDefs[i] == other.KeyDefs[i] &&
		cand.KeyOpclasses[i] == other.KeyOpclasses[i] &&
		cand.KeyCollations[i] == other.KeyCollations[i]
}

func catalogIncludesCovered(candIncludes, otherAll []string) bool {
	for _, col := range candIncludes {
		if !slices.Contains(otherAll, col) {
			return false
		}
	}
	return true
}
