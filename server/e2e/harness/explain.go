package harness

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

const (
	explainPrefix              = "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) "
	explainGenericPrefix       = "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "
	explainForceGenericPlanSQL = "SET LOCAL plan_cache_mode = force_generic_plan"
	explainNodeSeqScan         = "Seq Scan"
	explainNodeIndexScan       = "Index Scan"
	explainNodeIndexOnlyScan   = "Index Only Scan"
	explainNodeSort            = "Sort"
	explainNodeAppend          = "Append"
	explainNodeLimit           = "Limit"
	explainNodeBitmapOr        = "BitmapOr"
	explainParentInitPlan      = "InitPlan"
	explainParentSubPlan       = "SubPlan"
	explainRollbackTimeout     = 5 * time.Second
	explainSeedTimeout         = 2 * time.Minute
	explainSeedCloseTimeout    = 15 * time.Second
	explainTemplateDBName      = "seeded_template_db"
	explainResetGUCsSQL        = "SELECT set_config('app.tenant_id', $1, true), set_config('app.global_tx', $2, true), set_config('app.actor_id', $3, true)"
	explainSetExtraGUCSQL      = "SELECT set_config($1, $2, true)"
	explainSetSystemRoleSQL    = "SET LOCAL ROLE role_system_ro"
	explainVerifyRoleQuerySQL  = "SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user"
)

// ExplainQuerier matches pgx.Tx, *pgx.Conn, and *pgxpool.Pool for executing EXPLAIN queries.
type ExplainQuerier interface {
	// QueryRow executes a single-row PostgreSQL statement and returns the resulting row.
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// PlanNode represents a single operator node in a PostgreSQL 18 EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) tree.
type PlanNode struct {
	// NodeType is the PostgreSQL executor node kind (for example, "Index Scan", "Seq Scan", "Nested Loop").
	NodeType string `json:"Node Type"`
	// ParentRelationship classifies child roles such as "Outer", "Inner", "InitPlan", or "SubPlan".
	ParentRelationship string `json:"Parent Relationship,omitzero"`
	// SubplanName carries PostgreSQL subplan identifiers such as "InitPlan 1" or "SubPlan 1".
	SubplanName string `json:"Subplan Name,omitzero"`
	// RelationName names the target table when this node accesses a relation.
	RelationName string `json:"Relation Name,omitzero"`
	// Alias names the table alias in the query plan.
	Alias string `json:"Alias,omitzero"`
	// IndexName names the index accessed by an index scan or bitmap index scan node.
	IndexName string `json:"Index Name,omitzero"`
	// Filter holds the residual filter expression evaluated after scanning rows.
	Filter string `json:"Filter,omitzero"`
	// IndexCond holds the index search condition pushed down into the index scan.
	IndexCond string `json:"Index Cond,omitzero"`
	// RecheckCond holds the heap recheck predicate on bitmap heap scans.
	RecheckCond string `json:"Recheck Cond,omitzero"`
	// ActualRows records the average rows emitted per execution loop (may be fractional in PostgreSQL 18).
	ActualRows float64 `json:"Actual Rows,omitzero"`
	// ActualLoops records how many times this node executed.
	ActualLoops int64 `json:"Actual Loops,omitzero"`
	// RowsRemovedByFilter records average rows discarded by Filter per loop.
	RowsRemovedByFilter float64 `json:"Rows Removed by Filter,omitzero"`
	// RowsRemovedByIndexRecheck records average rows discarded by RecheckCond per loop.
	RowsRemovedByIndexRecheck float64 `json:"Rows Removed by Index Recheck,omitzero"`
	// SharedHitBlocks records cumulative shared buffer hits across this node and its children.
	SharedHitBlocks int64 `json:"Shared Hit Blocks,omitzero"`
	// SharedReadBlocks records cumulative shared buffer reads across this node and its children.
	SharedReadBlocks int64 `json:"Shared Read Blocks,omitzero"`
	// TempReadBlocks records cumulative temporary file block reads across this node and its children.
	TempReadBlocks int64 `json:"Temp Read Blocks,omitzero"`
	// TempWrittenBlocks records cumulative temporary file block writes across this node and its children.
	TempWrittenBlocks int64 `json:"Temp Written Blocks,omitzero"`
	// Plans lists child plan nodes in execution tree order.
	Plans []PlanNode `json:"Plans,omitzero"`
}

// ExplainPlan stores a parsed PostgreSQL 18 JSON execution plan and its rolled-up deterministic cost metrics.
type ExplainPlan struct {
	// Root is the top-level plan node returned by PostgreSQL.
	Root PlanNode
	// Nodes is the pre-order flattened slice of Root and all recursive child PlanNodes.
	Nodes []PlanNode
	// SharedHitBlocks is the total shared buffer hits reported at Root.
	SharedHitBlocks int64
	// SharedReadBlocks is the total shared buffer reads reported at Root.
	SharedReadBlocks int64
	// TempReadBlocks is the total temp block reads reported at Root.
	TempReadBlocks int64
	// TempWrittenBlocks is the total temp block writes reported at Root.
	TempWrittenBlocks int64
	// TotalFilteredRows is the sum of filtered rows across all plan nodes weighted by ActualLoops.
	TotalFilteredRows int64
	// TotalRecheckRows is the sum of index-recheck discarded rows across all plan nodes weighted by ActualLoops.
	TotalRecheckRows int64
	// RawJSON preserves the original EXPLAIN JSON text for failure diagnostics.
	RawJSON string
}

type explainDocument struct {
	Plan PlanNode `json:"Plan"`
}

// ParseExplainJSON decodes a PostgreSQL 18 EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) payload into ExplainPlan.
func ParseExplainJSON(raw []byte) (ExplainPlan, error) {
	var docs []explainDocument
	if err := json.Unmarshal(raw, &docs); err != nil {
		return ExplainPlan{}, fmt.Errorf("harness: unmarshal explain JSON: %w", err)
	}
	if len(docs) == 0 || docs[0].Plan.NodeType == "" {
		return ExplainPlan{}, errors.New("harness: empty explain JSON document")
	}

	root := docs[0].Plan
	nodes := flattenPlanNodes(root)
	var filtered, recheck int64
	for _, node := range nodes {
		loops := max(node.ActualLoops, 1)
		filtered += int64(math.Round(node.RowsRemovedByFilter * float64(loops)))
		recheck += int64(math.Round(node.RowsRemovedByIndexRecheck * float64(loops)))
	}

	return ExplainPlan{
		Root:              root,
		Nodes:             nodes,
		SharedHitBlocks:   root.SharedHitBlocks,
		SharedReadBlocks:  root.SharedReadBlocks,
		TempReadBlocks:    root.TempReadBlocks,
		TempWrittenBlocks: root.TempWrittenBlocks,
		TotalFilteredRows: filtered,
		TotalRecheckRows:  recheck,
		RawJSON:           string(raw),
	}, nil
}

// ExplainQuery executes EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) for query on q and parses the plan.
func ExplainQuery(ctx context.Context, q ExplainQuerier, query string, args ...any) (ExplainPlan, error) {
	if q == nil {
		return ExplainPlan{}, errors.New("harness: explain querier must not be nil")
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ExplainPlan{}, errors.New("harness: explain query must not be empty")
	}
	var raw []byte
	if err := q.QueryRow(ctx, explainPrefix+trimmed, args...).Scan(&raw); err != nil {
		return ExplainPlan{}, fmt.Errorf("harness: execute explain: %w", err)
	}
	return ParseExplainJSON(raw)
}

// ExplainGenericPlanQuery executes SET LOCAL plan_cache_mode = force_generic_plan followed by
// EXPLAIN (GENERIC_PLAN, FORMAT JSON) over the raw PostgreSQL simple query protocol so every
// typed $N parameter placeholder is planned strictly as a generic plan without parameter sniffing.
func ExplainGenericPlanQuery(ctx context.Context, tx pgx.Tx, query string) (ExplainPlan, error) {
	if tx == nil {
		return ExplainPlan{}, errors.New("harness: explain tx must not be nil")
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ExplainPlan{}, errors.New("harness: explain query must not be empty")
	}
	if _, err := tx.Exec(ctx, explainForceGenericPlanSQL); err != nil {
		return ExplainPlan{}, fmt.Errorf("harness: force generic plan mode: %w", err)
	}
	results, err := tx.Conn().PgConn().Exec(ctx, explainGenericPrefix+trimmed).ReadAll()
	if err != nil {
		return ExplainPlan{}, fmt.Errorf("harness: execute generic explain: %w", err)
	}
	if len(results) == 0 || len(results[0].Rows) == 0 || len(results[0].Rows[0]) == 0 {
		return ExplainPlan{}, errors.New("harness: generic explain returned no plan payload")
	}
	return ParseExplainJSON(results[0].Rows[0][0])
}

// ExplainGenericPlanTenantRead runs ExplainGenericPlanQuery inside a READ ONLY transaction with app.tenant_id set
// on a verified non-bypass runtime role pool.
func ExplainGenericPlanTenantRead(ctx context.Context, pool *db.Pool, tenantID uuid.UUID, query string) (ExplainPlan, error) {
	if tenantID == uuid.Nil() {
		return ExplainPlan{}, db.ErrInvalidTenantID
	}
	return runScopedGenericExplain(ctx, pool, tenantID.String(), "", "", nil, query)
}

// ExplainGenericPlanActorRead runs ExplainGenericPlanQuery inside a READ ONLY transaction with app.actor_id set
// on a verified non-bypass runtime role pool.
func ExplainGenericPlanActorRead(ctx context.Context, pool *db.Pool, actorID uuid.UUID, query string) (ExplainPlan, error) {
	if actorID == uuid.Nil() {
		return ExplainPlan{}, db.ErrInvalidActorID
	}
	return runScopedGenericExplain(ctx, pool, "", "", actorID.String(), nil, query)
}

// ExplainGenericPlanGlobalRead runs ExplainGenericPlanQuery inside a READ ONLY transaction with app.global_tx='on'
// and optional extra GUCs on a verified non-bypass runtime role pool.
func ExplainGenericPlanGlobalRead(
	ctx context.Context,
	pool *db.Pool,
	extraGUCs map[string]string,
	query string,
) (ExplainPlan, error) {
	return runScopedGenericExplain(ctx, pool, "", "on", "", extraGUCs, query)
}

// ExplainTenantRead runs ExplainQuery inside a READ ONLY transaction with app.tenant_id set on a non-bypass role pool.
func ExplainTenantRead(ctx context.Context, pool *db.Pool, tenantID uuid.UUID, query string, args ...any) (ExplainPlan, error) {
	if tenantID == uuid.Nil() {
		return ExplainPlan{}, db.ErrInvalidTenantID
	}
	return runScopedExplain(ctx, pool, pgx.ReadOnly, tenantID.String(), "", "", nil, false, query, args...)
}

// ExplainActorRead runs ExplainQuery inside a READ ONLY transaction with app.actor_id set on a non-bypass role pool.
func ExplainActorRead(ctx context.Context, pool *db.Pool, actorID uuid.UUID, query string, args ...any) (ExplainPlan, error) {
	if actorID == uuid.Nil() {
		return ExplainPlan{}, db.ErrInvalidActorID
	}
	return runScopedExplain(ctx, pool, pgx.ReadOnly, "", "", actorID.String(), nil, false, query, args...)
}

// ExplainGlobalRead runs ExplainQuery inside a READ ONLY transaction with app.global_tx='on' and optional extra GUCs.
func ExplainGlobalRead(
	ctx context.Context,
	pool *db.Pool,
	extraGUCs map[string]string,
	query string,
	args ...any,
) (ExplainPlan, error) {
	return runScopedExplain(ctx, pool, pgx.ReadOnly, "", "on", "", extraGUCs, false, query, args...)
}

// ExplainSystemRead runs ExplainQuery inside a READ ONLY transaction after SET LOCAL ROLE role_system_ro on workerPool.
func ExplainSystemRead(ctx context.Context, workerPool *db.Pool, query string, args ...any) (ExplainPlan, error) {
	return runScopedExplain(ctx, workerPool, pgx.ReadOnly, "", "", "", nil, true, query, args...)
}

// ExplainRollbackTx runs ExplainQuery inside a READ WRITE transaction that always rolls back so DML plans
// leave seeded fixture data unchanged while still executing under a verified non-bypass runtime role.
func ExplainRollbackTx(
	ctx context.Context,
	pool *db.Pool,
	gucs map[string]string,
	query string,
	args ...any,
) (ExplainPlan, error) {
	return runScopedExplain(ctx, pool, pgx.ReadWrite, "", "", "", gucs, false, query, args...)
}

// AssertHasIndexCondScan fails tb when plan contains no Index Scan or Index Only Scan with a non-empty Index Cond.
func AssertHasIndexCondScan(tb testing.TB, plan ExplainPlan) {
	tb.Helper()
	for _, node := range plan.Nodes {
		if (node.NodeType == explainNodeIndexScan || node.NodeType == explainNodeIndexOnlyScan) &&
			strings.TrimSpace(node.IndexCond) != "" {
			return
		}
	}
	tb.Fatalf("harness: expected Index Scan or Index Only Scan with non-empty Index Cond; plan=%s", Summary(plan))
}

// AssertUsesIndex fails tb when no plan node accesses indexName.
func AssertUsesIndex(tb testing.TB, plan ExplainPlan, indexName string) {
	tb.Helper()
	for _, node := range plan.Nodes {
		if node.IndexName == indexName {
			return
		}
	}
	tb.Fatalf("harness: expected index %q in plan; plan=%s", indexName, Summary(plan))
}

// AssertNoSort fails tb when plan contains any Sort node.
func AssertNoSort(tb testing.TB, plan ExplainPlan) {
	tb.Helper()
	for _, node := range plan.Nodes {
		if node.NodeType == explainNodeSort {
			tb.Fatalf("harness: unexpected Sort node in plan; plan=%s", Summary(plan))
		}
	}
}

// AssertNoTableSort fails tb when plan sorts an un-limited table scan instead of at most merging
// pre-limited UNION ALL Append branches. Every Sort node is rejected unless it directly wraps an
// Append whose child branches each begin with Limit and contain zero Sort nodes.
func AssertNoTableSort(tb testing.TB, plan ExplainPlan) {
	tb.Helper()
	var walk func(node PlanNode)
	walk = func(node PlanNode) {
		if node.NodeType == explainNodeSort && !isBoundedUnionAllMergeSort(node) {
			tb.Fatalf("harness: unexpected table-level Sort node in plan; plan=%s", Summary(plan))
		}
		for _, child := range node.Plans {
			walk(child)
		}
	}
	walk(plan.Root)
}

// AssertNoSeqScan fails tb when plan contains any Seq Scan node targeting a table in forbiddenTables,
// or any Seq Scan node at all when forbiddenTables is empty.
func AssertNoSeqScan(tb testing.TB, plan ExplainPlan, forbiddenTables ...string) {
	tb.Helper()
	for _, node := range plan.Nodes {
		if node.NodeType != explainNodeSeqScan {
			continue
		}
		if len(forbiddenTables) == 0 || slices.Contains(forbiddenTables, node.RelationName) {
			tb.Fatalf("harness: unexpected Seq Scan on %q; plan=%s", node.RelationName, Summary(plan))
		}
	}
}

// AssertMaxBuffers fails tb when plan's total shared buffer blocks (hit + read) exceed maxSharedBlocks.
func AssertMaxBuffers(tb testing.TB, plan ExplainPlan, maxSharedBlocks int64) {
	tb.Helper()
	total := plan.SharedHitBlocks + plan.SharedReadBlocks
	if total > maxSharedBlocks {
		tb.Fatalf(
			"harness: shared buffers %d (hit=%d read=%d) exceed budget %d; plan=%s",
			total, plan.SharedHitBlocks, plan.SharedReadBlocks, maxSharedBlocks, Summary(plan),
		)
	}
}

// AssertZeroTempBlocks fails tb when plan spills any blocks to temporary disk storage.
func AssertZeroTempBlocks(tb testing.TB, plan ExplainPlan) {
	tb.Helper()
	if plan.TempReadBlocks != 0 || plan.TempWrittenBlocks != 0 {
		tb.Fatalf(
			"harness: non-zero temp blocks (read=%d written=%d); plan=%s",
			plan.TempReadBlocks, plan.TempWrittenBlocks, Summary(plan),
		)
	}
}

// AssertMaxFilteredRows fails tb when plan's total rows discarded by filter predicates exceed maxFiltered.
func AssertMaxFilteredRows(tb testing.TB, plan ExplainPlan, maxFiltered int64) {
	tb.Helper()
	if plan.TotalFilteredRows > maxFiltered {
		tb.Fatalf(
			"harness: rows removed by filter %d exceed budget %d; plan=%s",
			plan.TotalFilteredRows, maxFiltered, Summary(plan),
		)
	}
}

// HasInitPlan reports whether any node in plan was planned as an InitPlan.
func HasInitPlan(plan ExplainPlan) bool {
	for _, node := range plan.Nodes {
		if strings.EqualFold(node.ParentRelationship, explainParentInitPlan) ||
			strings.HasPrefix(node.SubplanName, explainParentInitPlan) {
			return true
		}
	}
	return false
}

// HasSubPlan reports whether any node in plan was planned as a correlated SubPlan.
func HasSubPlan(plan ExplainPlan) bool {
	for _, node := range plan.Nodes {
		if strings.EqualFold(node.ParentRelationship, explainParentSubPlan) ||
			strings.HasPrefix(node.SubplanName, explainParentSubPlan) {
			return true
		}
	}
	return false
}

// HasBitmapOr reports whether any node in plan uses a BitmapOr operator.
func HasBitmapOr(plan ExplainPlan) bool {
	for _, node := range plan.Nodes {
		if node.NodeType == explainNodeBitmapOr {
			return true
		}
	}
	return false
}

// PlanFilters returns every non-empty residual Filter expression present in plan nodes.
func PlanFilters(plan ExplainPlan) []string {
	var filters []string
	for _, node := range plan.Nodes {
		if node.Filter != "" {
			filters = append(filters, fmt.Sprintf("%s(%s): %s", node.NodeType, node.RelationName, node.Filter))
		}
	}
	return filters
}

// Summary formats a compact single-line diagnostic summary of plan nodes, buffers, and filter statistics.
func Summary(plan ExplainPlan) string {
	parts := make([]string, 0, len(plan.Nodes))
	for _, node := range plan.Nodes {
		parts = append(parts, formatPlanNodeLabel(node))
	}
	return fmt.Sprintf(
		"nodes=[%s] shared_hit=%d shared_read=%d shared_total=%d temp_read=%d temp_written=%d filtered=%d recheck=%d init_plan=%t sub_plan=%t bitmap_or=%t",
		strings.Join(parts, " -> "),
		plan.SharedHitBlocks,
		plan.SharedReadBlocks,
		plan.SharedHitBlocks+plan.SharedReadBlocks,
		plan.TempReadBlocks,
		plan.TempWrittenBlocks,
		plan.TotalFilteredRows,
		plan.TotalRecheckRows,
		HasInitPlan(plan),
		HasSubPlan(plan),
		HasBitmapOr(plan),
	)
}

// StartSeededTemplate boots an ephemeral PostgreSQL 18 cluster migrated once via migrate, populates an isolated
// database once via seed (using a superuser connection solely for bulk pgx.CopyFrom loading into FORCE RLS tables
// followed by ANALYZE), closes the superuser connection, and returns the seeded TestDatabase for non-bypass role pools.
func StartSeededTemplate(
	t *testing.T,
	migrate func(context.Context, db.MigrateConfig) error,
	seed func(context.Context, *pgx.Conn) error,
) *dbtest.TestDatabase {
	t.Helper()
	dbtest.RequirePostgresWithEnv(t, RequireIntegrationEnv)

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		TemplateDBName: explainTemplateDBName,
		Migrate:        migrate,
	})
	testDB := cluster.NewDatabase(t)
	if seed != nil {
		runTemplateSeed(t, testDB.Superuser, seed)
	}
	return testDB
}

func runTemplateSeed(t *testing.T, superDSN string, seed func(context.Context, *pgx.Conn) error) {
	t.Helper()
	seedCtx, cancel := context.WithTimeout(t.Context(), explainSeedTimeout)
	defer cancel()

	conn, err := pgx.Connect(seedCtx, superDSN)
	if err != nil {
		t.Fatalf("harness: connect superuser for template seeding: %v", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(t.Context()), explainSeedCloseTimeout)
		defer closeCancel()
		_ = conn.Close(closeCtx)
	}()

	if err := seed(seedCtx, conn); err != nil {
		t.Fatalf("harness: seed template database: %v", err)
	}
	if _, err := conn.Exec(seedCtx, "ANALYZE"); err != nil {
		t.Fatalf("harness: ANALYZE seeded template database: %v", err)
	}
}

func runScopedGenericExplain(
	ctx context.Context,
	pool *db.Pool,
	tenantID string,
	globalTx string,
	actorID string,
	extraGUCs map[string]string,
	query string,
) (ExplainPlan, error) {
	if pool == nil || pool.RawPool() == nil {
		return ExplainPlan{}, errors.New("harness: database pool must not be nil")
	}

	tx, err := pool.RawPool().BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return ExplainPlan{}, fmt.Errorf("harness: begin generic explain tx: %w", err)
	}
	defer rollbackExplainTx(ctx, tx)

	if err := applyExplainTxScope(ctx, tx, tenantID, globalTx, actorID, extraGUCs, false); err != nil {
		return ExplainPlan{}, err
	}
	if err := verifyNonBypassExplainRole(ctx, tx); err != nil {
		return ExplainPlan{}, err
	}
	return ExplainGenericPlanQuery(ctx, tx, query)
}

func isBoundedUnionAllMergeSort(sortNode PlanNode) bool {
	if len(sortNode.Plans) != 1 {
		return false
	}
	appendNode := unwrapAppendWrapper(sortNode.Plans[0])
	if appendNode.NodeType != explainNodeAppend || len(appendNode.Plans) < 2 {
		return false
	}
	for _, branch := range appendNode.Plans {
		top := unwrapAppendWrapper(branch)
		if top.NodeType != explainNodeLimit || containsPlanNodeType(top, explainNodeSort) {
			return false
		}
	}
	return true
}

func unwrapAppendWrapper(node PlanNode) PlanNode {
	for (node.NodeType == "Subquery Scan" || node.NodeType == "Result") && len(node.Plans) == 1 {
		node = node.Plans[0]
	}
	return node
}

func containsPlanNodeType(root PlanNode, nodeType string) bool {
	if root.NodeType == nodeType {
		return true
	}
	for _, child := range root.Plans {
		if containsPlanNodeType(child, nodeType) {
			return true
		}
	}
	return false
}

func runScopedExplain(
	ctx context.Context,
	pool *db.Pool,
	accessMode pgx.TxAccessMode,
	tenantID string,
	globalTx string,
	actorID string,
	extraGUCs map[string]string,
	useSystemRole bool,
	query string,
	args ...any,
) (ExplainPlan, error) {
	if pool == nil || pool.RawPool() == nil {
		return ExplainPlan{}, errors.New("harness: database pool must not be nil")
	}

	tx, err := pool.RawPool().BeginTx(ctx, pgx.TxOptions{AccessMode: accessMode})
	if err != nil {
		return ExplainPlan{}, fmt.Errorf("harness: begin explain tx: %w", err)
	}
	defer rollbackExplainTx(ctx, tx)

	if err := applyExplainTxScope(ctx, tx, tenantID, globalTx, actorID, extraGUCs, useSystemRole); err != nil {
		return ExplainPlan{}, err
	}
	if err := verifyNonBypassExplainRole(ctx, tx); err != nil {
		return ExplainPlan{}, err
	}
	return ExplainQuery(ctx, tx, query, args...)
}

func applyExplainTxScope(
	ctx context.Context,
	tx pgx.Tx,
	tenantID string,
	globalTx string,
	actorID string,
	extraGUCs map[string]string,
	useSystemRole bool,
) error {
	if _, err := tx.Exec(ctx, explainResetGUCsSQL, tenantID, globalTx, actorID); err != nil {
		return fmt.Errorf("harness: set explain scope GUCs: %w", err)
	}
	for name, val := range extraGUCs {
		if _, err := tx.Exec(ctx, explainSetExtraGUCSQL, name, val); err != nil {
			return fmt.Errorf("harness: set explain GUC %q: %w", name, err)
		}
	}
	if useSystemRole {
		if _, err := tx.Exec(ctx, explainSetSystemRoleSQL); err != nil {
			return fmt.Errorf("harness: set local role_system_ro: %w", err)
		}
	}
	return nil
}

func verifyNonBypassExplainRole(ctx context.Context, q ExplainQuerier) error {
	var (
		roleName string
		isSuper  bool
		bypass   bool
	)
	if err := q.QueryRow(ctx, explainVerifyRoleQuerySQL).Scan(&roleName, &isSuper, &bypass); err != nil {
		return fmt.Errorf("harness: verify explain role: %w", err)
	}
	if isSuper || bypass || roleName == dbtest.RoleMigrator {
		return fmt.Errorf(
			"harness: explain must run under NOSUPERUSER NOBYPASSRLS runtime role, got %q (super=%t bypass=%t)",
			roleName, isSuper, bypass,
		)
	}
	return nil
}

func rollbackExplainTx(ctx context.Context, tx pgx.Tx) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), explainRollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}

func flattenPlanNodes(root PlanNode) []PlanNode {
	var out []PlanNode
	var walk func(PlanNode)
	walk = func(n PlanNode) {
		out = append(out, n)
		for _, child := range n.Plans {
			walk(child)
		}
	}
	walk(root)
	return out
}

func formatPlanNodeLabel(node PlanNode) string {
	var b strings.Builder
	b.WriteString(node.NodeType)
	if node.SubplanName != "" {
		b.WriteByte('[')
		b.WriteString(node.SubplanName)
		b.WriteByte(']')
	}
	if node.RelationName != "" || node.IndexName != "" {
		b.WriteByte('(')
		b.WriteString(node.RelationName)
		if node.IndexName != "" {
			if node.RelationName != "" {
				b.WriteByte('/')
			}
			b.WriteString(node.IndexName)
		}
		if node.ActualLoops != 1 {
			fmt.Fprintf(&b, ",loops=%d", node.ActualLoops)
		}
		b.WriteByte(')')
	}
	return b.String()
}
