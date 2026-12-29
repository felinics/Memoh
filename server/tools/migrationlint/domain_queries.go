package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

// LintDomains enforces Check 2 (cross-domain table boundaries), Check 3 (wildcard row serialization),
// and SQL query performance rules across domainsDir.
func LintDomains(domainsDir string, cfg Config) ([]Violation, error) {
	root, err := os.OpenRoot(domainsDir)
	if err != nil {
		return nil, fmt.Errorf("open domains root %q: %w", domainsDir, err)
	}
	defer func() { _ = root.Close() }()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("read domains dir %q: %w", domainsDir, err)
	}

	var violations []Violation
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		domainViolations, walkErr := lintDomainDir(root, domainsDir, entry.Name(), cfg)
		if walkErr != nil {
			return nil, walkErr
		}
		violations = append(violations, domainViolations...)
	}

	return violations, nil
}

func lintDomainDir(root *os.Root, domainsDir, domain string, cfg Config) ([]Violation, error) {
	var violations []Violation
	err := fs.WalkDir(root.FS(), domain, func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			if strings.HasPrefix(filepath.Base(relPath), ".") {
				return fs.SkipDir
			}
			return nil
		}
		relPath = filepath.ToSlash(relPath)
		if !strings.HasSuffix(strings.ToLower(relPath), ".sql") || !strings.Contains(relPath, "/queries/") {
			return nil
		}
		rawBytes, readErr := root.ReadFile(relPath)
		if readErr != nil {
			return readErr
		}
		displayPath := filepath.ToSlash(filepath.Join(domainsDir, relPath))
		isStoreQuery := isDomainStoreQueryPath(domain, relPath)
		violations = append(violations, lintDomainQueryFile(domain, string(rawBytes), displayPath, isStoreQuery, cfg)...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk domain %q: %w", domain, err)
	}
	return violations, nil
}

func isDomainStoreQueryPath(domain, relPath string) bool {
	rest, ok := strings.CutPrefix(relPath, domain+"/internal/store/")
	if !ok {
		return false
	}
	return strings.HasPrefix(rest, "queries/") || strings.Contains(rest, "/queries/")
}

func lintDomainQueryFile(domain, sqlText, displayPath string, isStoreQuery bool, cfg Config) []Violation {
	tree, err := parsePGSQL(sqlText)
	if err != nil {
		return []Violation{{
			Check:   checkSQLSyntax,
			File:    displayPath,
			Message: fmt.Sprintf("PostgreSQL 18 parser rejected query SQL: %v", err),
		}}
	}

	var violations []Violation
	for _, raw := range tree.GetStmts() {
		stmt := raw.GetStmt()
		if stmt == nil {
			continue
		}
		comments := extractLeadingComments(sqlText, raw.GetStmtLocation())
		violations = append(violations, checkWildcardRowSerializationAST(stmt, displayPath)...)
		if isStoreQuery {
			violations = append(violations, checkDomainQueryPerformanceAST(comments, stmt, displayPath)...)
			violations = append(violations, checkDomainQueryBoundariesAST(domain, stmt, displayPath, cfg)...)
		}
	}
	return violations
}

func checkDomainQueryBoundariesAST(domain string, stmt *pg_query.Node, displayPath string, cfg Config) []Violation {
	cteNames := collectCTENamesAST(stmt)
	var violations []Violation
	for _, ref := range collectQueryTableRefsAST(stmt) {
		if (ref.Schema == "" && cteNames[ref.Table]) || isPGSystemCatalogRef(ref) {
			continue
		}
		if v, ok := checkDomainQueryTableRefAST(domain, stmt, ref, displayPath, cfg); ok {
			violations = append(violations, v)
		}
	}
	return violations
}

func collectCTENamesAST(stmt *pg_query.Node) map[string]bool {
	ctes := make(map[string]bool)
	walkAST(stmt, func(n any) bool {
		if cte, ok := n.(*pg_query.CommonTableExpr); ok {
			ctes[strings.ToLower(cte.GetCtename())] = true
		}
		return true
	})
	return ctes
}

func collectQueryTableRefsAST(stmt *pg_query.Node) []sqllex.TableRef {
	var refs []sqllex.TableRef
	walkAST(stmt, func(n any) bool {
		if _, isLock := n.(*pg_query.LockingClause); isLock {
			return false
		}
		if rv, ok := n.(*pg_query.RangeVar); ok {
			refs = append(refs, rangeVarRef(rv))
		}
		return true
	})
	return refs
}

func checkDomainQueryTableRefAST(
	domain string,
	stmt *pg_query.Node,
	ref sqllex.TableRef,
	displayPath string,
	cfg Config,
) (Violation, bool) {
	policy := cfg.domain(domain)
	expectedSchema := policy.Schema
	if ref.Table == tableSysEventInbox {
		expectedSchema = schemaPublic
	}
	if ref.Schema == "" {
		return Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q query must explicitly qualify %q with schema %q (e.g. %s.%s)", domain, ref.Table, expectedSchema, expectedSchema, ref.Table),
		}, true
	}
	if !strings.EqualFold(ref.Schema, expectedSchema) {
		if v, handled := checkMirrorCrossSchemaReadOnlyAST(domain, stmt, ref, displayPath, policy); handled {
			if v != nil {
				return *v, true
			}
			return Violation{}, false
		}
		return Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q query must reference %q in schema %q", domain, ref.QualifiedKey(), expectedSchema),
		}, true
	}
	return checkDomainTableOwnershipAST(domain, ref, displayPath, policy, cfg)
}

func checkDomainTableOwnershipAST(
	domain string,
	ref sqllex.TableRef,
	displayPath string,
	policy domainPolicy,
	cfg Config,
) (Violation, bool) {
	if owner, owned := cfg.explicitTableOwner(ref.Schema, ref.Table); owned {
		if owner == domain {
			return Violation{}, false
		}
		return Violation{
			Check:   checkCrossDomainTable,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q query references table %q owned by %q", domain, ref.Canonical(), owner),
		}, true
	}
	if ref.Table == tableSysEventInbox || (policy.Prefix != "" && strings.HasPrefix(ref.Table, policy.Prefix)) {
		return Violation{}, false
	}
	if policy.Prefix == "" && len(policy.Tables) > 0 {
		return Violation{
			Check: checkCrossDomainTable,
			File:  displayPath,
			Message: fmt.Sprintf(
				"domain %q query references table %q outside allowed tables %q (or shared %q)",
				domain, ref.Canonical(), policy.Tables, tableSysEventInbox,
			),
		}, true
	}
	return Violation{
		Check: checkCrossDomainTable,
		File:  displayPath,
		Message: fmt.Sprintf(
			"domain %q query references table %q outside allowed prefix %q (or shared %q)",
			domain, ref.Canonical(), policy.Prefix, tableSysEventInbox,
		),
	}, true
}

// checkMirrorCrossSchemaReadOnlyAST implements fail-closed cross-schema mirror reads:
// a non-public domain may only read public tables explicitly listed in policy.MirrorReadTables,
// and every such query must be a pure read-only SELECT without writes, data-modifying CTEs,
// row locks, or wildcard projections.
func checkMirrorCrossSchemaReadOnlyAST(
	domain string,
	stmt *pg_query.Node,
	ref sqllex.TableRef,
	displayPath string,
	policy domainPolicy,
) (*Violation, bool) {
	if policy.Schema == schemaPublic ||
		!strings.EqualFold(ref.Schema, schemaPublic) ||
		!slices.Contains(policy.MirrorReadTables, strings.ToLower(ref.Table)) {
		return nil, false
	}
	if !isPureReadOnlySelectAST(stmt) {
		return &Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q mirror reference to %q must be a pure read-only SELECT without DML or data-modifying CTEs", domain, ref.Canonical()),
		}, true
	}
	if hasRowLockClauseAST(stmt) {
		return &Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q mirror read of %q must not use row locks (FOR UPDATE / FOR SHARE)", domain, ref.Canonical()),
		}, true
	}
	if hasWildcardSelectProjectionAST(stmt) {
		return &Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q mirror read of %q must use explicit column projection (no SELECT * or alias.*)", domain, ref.Canonical()),
		}, true
	}
	return nil, true
}

func isPureReadOnlySelectAST(stmt *pg_query.Node) bool {
	if ex := stmt.GetExplainStmt(); ex != nil {
		stmt = ex.GetQuery()
	}
	if stmt.GetSelectStmt() == nil {
		return false
	}
	hasMutation := false
	walkAST(stmt, func(n any) bool {
		switch v := n.(type) {
		case *pg_query.SelectStmt:
			if v.GetIntoClause() != nil {
				hasMutation = true
				return false
			}
		case *pg_query.InsertStmt, *pg_query.UpdateStmt, *pg_query.DeleteStmt,
			*pg_query.MergeStmt, *pg_query.TruncateStmt, *pg_query.LockStmt:
			hasMutation = true
			return false
		}
		return true
	})
	return !hasMutation
}

func hasRowLockClauseAST(stmt *pg_query.Node) bool {
	found := false
	walkAST(stmt, func(n any) bool {
		if sel, ok := n.(*pg_query.SelectStmt); ok && len(sel.GetLockingClause()) > 0 {
			found = true
			return false
		}
		return true
	})
	return found
}

func hasWildcardSelectProjectionAST(stmt *pg_query.Node) bool {
	found := false
	walkAST(stmt, func(n any) bool {
		switch v := n.(type) {
		case *pg_query.FuncCall:
			schema, name := funcCallParts(v)
			if schema == "sqlc" && name == "embed" {
				found = true
				return false
			}
		case *pg_query.ResTarget:
			if resTargetHasStarAST(v.GetVal()) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func resTargetHasStarAST(val *pg_query.Node) bool {
	if val == nil {
		return false
	}
	found := false
	walkAST(val, func(n any) bool {
		if _, ok := n.(*pg_query.A_Star); ok {
			found = true
			return false
		}
		return true
	})
	return found
}
