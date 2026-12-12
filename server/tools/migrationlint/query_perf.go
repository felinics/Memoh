package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"
)

const (
	checkCodeReadOnlyQueryNoDML     = "check_readonly_query_no_dml"
	checkCodeScannerNoOffset        = "check_scanner_no_offset"
	checkCodeRetentionDeleteBounded = "check_retention_delete_bounded"

	allowDMLInReadDirective       = "migrationlint:allow-dml-in-read"
	allowOffsetDirective          = "migrationlint:allow-offset"
	allowUnboundedDeleteDirective = "migrationlint:allow-unbounded-delete"
)

var (
	readOnlyQueryPrefixes = []string{"Get", "List", "Find", "Count"}
	retentionNamePrefixes = []string{
		"Purge",
		"Expire",
		"Prune",
		"Cleanup",
		"CleanUp",
		"DeleteExpired",
		"DeleteOld",
		"DeleteAged",
		"DeleteStale",
	}
)

func checkDomainQueryPerformanceAST(comments []string, stmt *pg_query.Node, displayPath string) []Violation {
	queryName := extractSQLCQueryName(comments)
	violations := make([]Violation, 0, 4)
	violations = append(violations, checkReadOnlyQueryNoDMLAST(comments, queryName, stmt, displayPath)...)
	violations = append(violations, checkScannerNoOffsetAST(comments, queryName, stmt, displayPath)...)
	violations = append(violations, checkRetentionDeleteBoundedAST(comments, queryName, stmt, displayPath)...)
	violations = append(violations, checkListNoOrderByCaseAST(queryName, stmt, displayPath)...)
	violations = append(violations, checkNoNullableUnionSortAST(queryName, stmt, displayPath)...)
	violations = append(violations, checkNoOrKeysetCursorAST(queryName, stmt, displayPath)...)
	violations = append(violations, checkIndexBreakingPredicatesAST(comments, queryName, stmt, displayPath)...)
	violations = append(violations, checkListBoundedLimitAST(comments, queryName, stmt, displayPath)...)
	return violations
}

func checkReadOnlyQueryNoDMLAST(comments []string, queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if !hasReadOnlyQueryPrefix(queryName) || hasWhitelistDirective(comments, allowDMLInReadDirective) {
		return nil
	}
	dmlKw := findForbiddenReadDMLAST(stmt)
	if dmlKw == "" {
		return nil
	}
	return []Violation{{
		Check: checkCodeReadOnlyQueryNoDML,
		File:  displayPath,
		Message: fmt.Sprintf(
			"read-named query %q must not contain %s DML (annotate with \"-- %s <reason>\" if intentionally mutating)",
			queryName, dmlKw, allowDMLInReadDirective,
		),
	}}
}

func hasReadOnlyQueryPrefix(queryName string) bool {
	for _, prefix := range readOnlyQueryPrefixes {
		if strings.HasPrefix(queryName, prefix) {
			return true
		}
	}
	return false
}

func findForbiddenReadDMLAST(stmt *pg_query.Node) string {
	dml := ""
	walkAST(stmt, func(n any) bool {
		if dml != "" {
			return false
		}
		switch n.(type) {
		case *pg_query.InsertStmt:
			dml = "INSERT"
		case *pg_query.UpdateStmt:
			dml = "UPDATE"
		case *pg_query.DeleteStmt:
			dml = "DELETE"
		case *pg_query.MergeStmt:
			dml = "MERGE"
		}
		return dml == ""
	})
	return dml
}

func checkScannerNoOffsetAST(comments []string, queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if hasWhitelistDirective(comments, allowOffsetDirective) {
		return nil
	}
	hasOffset := false
	walkAST(stmt, func(n any) bool {
		if sel, ok := n.(*pg_query.SelectStmt); ok && sel.GetLimitOffset() != nil {
			hasOffset = true
			return false
		}
		return true
	})
	if !hasOffset {
		return nil
	}
	return []Violation{{
		Check: checkCodeScannerNoOffset,
		File:  displayPath,
		Message: fmt.Sprintf(
			"%s uses OFFSET pagination; use keyset cursor pagination instead (or annotate with \"-- %s <reason>\")",
			formatQueryLabel(queryName), allowOffsetDirective,
		),
	}}
}

func checkRetentionDeleteBoundedAST(comments []string, queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if !containsDeleteStmtAST(stmt) || hasWhitelistDirective(comments, allowUnboundedDeleteDirective) {
		return nil
	}
	byName := hasRetentionDeletePrefix(queryName)
	byRange := !byName && hasRangeOrTimePredicateAST(stmt) && !isSingleEntityEqualityDeleteAST(stmt)
	if !byName && !byRange {
		return nil
	}
	if hasBoundedDeleteLimitAST(stmt, nil) {
		return nil
	}
	label := "DELETE query"
	if queryName != "" {
		label = fmt.Sprintf("DELETE query %q", queryName)
	}
	return []Violation{{
		Check: checkCodeRetentionDeleteBounded,
		File:  displayPath,
		Message: fmt.Sprintf(
			"bulk/retention %s must bound batch size with LIMIT (e.g., WHERE id/ctid IN (SELECT ... LIMIT ...) or CTE WITH doomed AS (SELECT ... LIMIT ...); or annotate with \"-- %s <reason>\")",
			label, allowUnboundedDeleteDirective,
		),
	}}
}

func containsDeleteStmtAST(stmt *pg_query.Node) bool {
	found := false
	walkAST(stmt, func(n any) bool {
		if _, ok := n.(*pg_query.DeleteStmt); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

func hasRetentionDeletePrefix(queryName string) bool {
	for _, prefix := range retentionNamePrefixes {
		if strings.HasPrefix(queryName, prefix) {
			return true
		}
	}
	return false
}

func hasRangeOrTimePredicateAST(stmt *pg_query.Node) bool {
	found := false
	walkAST(stmt, func(n any) bool {
		if found {
			return false
		}
		switch v := n.(type) {
		case *pg_query.A_Expr:
			switch v.GetKind() {
			case pg_query.A_Expr_Kind_AEXPR_BETWEEN,
				pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN,
				pg_query.A_Expr_Kind_AEXPR_BETWEEN_SYM,
				pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN_SYM:
				found = true
				return false
			case pg_query.A_Expr_Kind_AEXPR_OP:
				if isInequalityOpName(v.GetName()) {
					found = true
					return false
				}
			default:
			}
		case *pg_query.TypeName:
			parts := nodeStringList(v.GetNames())
			if len(parts) > 0 && parts[len(parts)-1] == "interval" {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func isInequalityOpName(nodes []*pg_query.Node) bool {
	ops := nodeStringList(nodes)
	if len(ops) != 1 {
		return false
	}
	switch ops[0] {
	case "<", "<=", ">", ">=":
		return true
	default:
		return false
	}
}

func isSingleEntityEqualityDeleteAST(stmt *pg_query.Node) bool {
	del := stmt.GetDeleteStmt()
	if del == nil || del.GetWhereClause() == nil {
		return false
	}
	where := del.GetWhereClause()
	if be := where.GetBoolExpr(); be != nil && be.GetBoolop() == pg_query.BoolExprType_OR_EXPR {
		return false
	}
	return slices.ContainsFunc(flattenBoolArgs(where, pg_query.BoolExprType_AND_EXPR), isEntityKeyEqualityAST)
}

func isEntityKeyEqualityAST(node *pg_query.Node) bool {
	ae := node.GetAExpr()
	if ae == nil || ae.GetKind() != pg_query.A_Expr_Kind_AEXPR_OP {
		return false
	}
	if ops := nodeStringList(ae.GetName()); len(ops) != 1 || ops[0] != "=" {
		return false
	}
	return (isEntityKeyColAST(ae.GetLexpr()) && isScalarParamOrLiteralAST(ae.GetRexpr())) ||
		(isEntityKeyColAST(ae.GetRexpr()) && isScalarParamOrLiteralAST(ae.GetLexpr()))
}

func isEntityKeyColAST(node *pg_query.Node) bool {
	cr := unwrapTypeCast(node).GetColumnRef()
	if cr == nil {
		return false
	}
	parts := nodeStringList(cr.GetFields())
	if len(parts) == 0 || len(parts) > 2 {
		return false
	}
	col := parts[len(parts)-1]
	switch col {
	case "id", "ctid", "key", "code", "slug", "handle", "email", "email_normalized":
		return true
	}
	return strings.HasSuffix(col, "_id") ||
		strings.HasSuffix(col, "_key") ||
		strings.HasSuffix(col, "_sha256") ||
		strings.HasSuffix(col, "_hmac")
}

func isScalarParamOrLiteralAST(node *pg_query.Node) bool {
	base := unwrapTypeCast(node)
	if base == nil {
		return false
	}
	if base.GetAConst() != nil || base.GetParamRef() != nil {
		return true
	}
	_, ok := sqlcArgName(base)
	return ok
}

func hasBoundedDeleteLimitAST(stmt *pg_query.Node, outerBounded map[string]bool) bool {
	boundedCTEs := make(map[string]bool, len(outerBounded))
	maps.Copy(boundedCTEs, outerBounded)

	wc := extractStatementWithClause(stmt)
	foundCTEDelete := false
	allCTEDeletesBounded := true
	for _, cteNode := range wc.GetCtes() {
		cte := cteNode.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		name := strings.ToLower(cte.GetCtename())
		body := cte.GetCtequery()
		if containsDeleteStmtAST(body) {
			foundCTEDelete = true
			if hasBoundedDeleteLimitAST(body, boundedCTEs) {
				boundedCTEs[name] = true
			} else {
				allCTEDeletesBounded = false
			}
			continue
		}
		if selectIsBoundedAST(body, boundedCTEs) {
			boundedCTEs[name] = true
		}
	}

	del := stmt.GetDeleteStmt()
	if del == nil {
		return foundCTEDelete && allCTEDeletesBounded
	}
	if foundCTEDelete && !allCTEDeletesBounded {
		return false
	}
	return isDeleteStmtBoundedAST(del, boundedCTEs)
}

func extractStatementWithClause(stmt *pg_query.Node) *pg_query.WithClause {
	switch {
	case stmt.GetDeleteStmt() != nil:
		return stmt.GetDeleteStmt().GetWithClause()
	case stmt.GetSelectStmt() != nil:
		return stmt.GetSelectStmt().GetWithClause()
	case stmt.GetUpdateStmt() != nil:
		return stmt.GetUpdateStmt().GetWithClause()
	case stmt.GetInsertStmt() != nil:
		return stmt.GetInsertStmt().GetWithClause()
	default:
		return nil
	}
}

func isDeleteStmtBoundedAST(del *pg_query.DeleteStmt, boundedCTEs map[string]bool) bool {
	for _, u := range del.GetUsingClause() {
		if fromItemIsBoundedAST(u, boundedCTEs) {
			return true
		}
	}
	where := del.GetWhereClause()
	if where == nil {
		return false
	}
	if be := where.GetBoolExpr(); be != nil && be.GetBoolop() == pg_query.BoolExprType_OR_EXPR {
		return false
	}
	for _, conjunct := range flattenBoolArgs(where, pg_query.BoolExprType_AND_EXPR) {
		if conjunctHasBoundedMembershipAST(conjunct, boundedCTEs) {
			return true
		}
	}
	return false
}

func fromItemIsBoundedAST(item *pg_query.Node, boundedCTEs map[string]bool) bool {
	if rv := item.GetRangeVar(); rv != nil {
		return rv.GetSchemaname() == "" && boundedCTEs[strings.ToLower(rv.GetRelname())]
	}
	if rs := item.GetRangeSubselect(); rs != nil {
		return selectIsBoundedAST(rs.GetSubquery(), boundedCTEs)
	}
	if je := item.GetJoinExpr(); je != nil {
		left := fromItemIsBoundedAST(je.GetLarg(), boundedCTEs)
		right := fromItemIsBoundedAST(je.GetRarg(), boundedCTEs)
		switch je.GetJointype() {
		case pg_query.JoinType_JOIN_INNER:
			return left || right
		case pg_query.JoinType_JOIN_LEFT:
			return left
		case pg_query.JoinType_JOIN_RIGHT:
			return right
		case pg_query.JoinType_JOIN_FULL:
			return left && right
		default:
			return false
		}
	}
	return false
}

func conjunctHasBoundedMembershipAST(conjunct *pg_query.Node, boundedCTEs map[string]bool) bool {
	if sl := conjunct.GetSubLink(); sl != nil && sl.GetSubLinkType() == pg_query.SubLinkType_ANY_SUBLINK {
		ops := nodeStringList(sl.GetOperName())
		if len(ops) == 0 || (len(ops) == 1 && ops[0] == "=") {
			return selectIsBoundedAST(sl.GetSubselect(), boundedCTEs)
		}
	}
	if ae := conjunct.GetAExpr(); ae != nil && ae.GetKind() == pg_query.A_Expr_Kind_AEXPR_OP_ANY {
		if ops := nodeStringList(ae.GetName()); len(ops) == 1 && ops[0] == "=" {
			if sl := ae.GetRexpr().GetSubLink(); sl != nil && sl.GetSubLinkType() == pg_query.SubLinkType_ARRAY_SUBLINK {
				return selectIsBoundedAST(sl.GetSubselect(), boundedCTEs)
			}
		}
	}
	return false
}

func selectIsBoundedAST(node *pg_query.Node, outerBounded map[string]bool) bool {
	sel := node.GetSelectStmt()
	if sel == nil {
		return false
	}
	localBounded := outerBounded
	if wc := sel.GetWithClause(); wc != nil {
		localBounded = make(map[string]bool, len(outerBounded)+len(wc.GetCtes()))
		maps.Copy(localBounded, outerBounded)
		for _, cteNode := range wc.GetCtes() {
			cte := cteNode.GetCommonTableExpr()
			if cte != nil && selectIsBoundedAST(cte.GetCtequery(), localBounded) {
				localBounded[strings.ToLower(cte.GetCtename())] = true
			}
		}
	}
	if hasBoundedLimitAST(sel) {
		return true
	}
	if sel.GetOp() != pg_query.SetOperation_SETOP_NONE || len(sel.GetFromClause()) != 1 {
		return false
	}
	rv := sel.GetFromClause()[0].GetRangeVar()
	return rv != nil && rv.GetSchemaname() == "" && localBounded[strings.ToLower(rv.GetRelname())]
}

func hasBoundedLimitAST(sel *pg_query.SelectStmt) bool {
	if sel == nil || sel.GetLimitCount() == nil {
		return false
	}
	return !isNullAConst(sel.GetLimitCount())
}

func flattenBoolArgs(node *pg_query.Node, op pg_query.BoolExprType) []*pg_query.Node {
	if node == nil {
		return nil
	}
	be := node.GetBoolExpr()
	if be == nil || be.GetBoolop() != op {
		return []*pg_query.Node{node}
	}
	var out []*pg_query.Node
	for _, arg := range be.GetArgs() {
		out = append(out, flattenBoolArgs(arg, op)...)
	}
	return out
}
