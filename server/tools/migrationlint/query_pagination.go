package main

import (
	"fmt"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"
)

const (
	checkCodeListNoOrderByCase           = "check_list_no_order_by_case"
	checkCodeNoNullableUnionSort         = "check_no_nullable_union_sort"
	checkCodeNoOrKeysetCursor            = "check_no_or_keyset_cursor"
	checkCodeNoIndexBreakingPredicates   = "check_no_index_breaking_predicates"
	checkCodeListBoundedLimit            = "check_list_bounded_limit"
	allowUnboundedListDirective          = "migrationlint:allow-unbounded-list"
	allowIndexBreakingPredicateDirective = "migrationlint:allow-index-breaking-predicate"
)

var forbiddenDynamicPaginationArgs = map[string]bool{
	"sort_by":        true,
	"sort_dir":       true,
	"sort_field":     true,
	"sort_direction": true,
	"cursor_null":    true,
	"cursor_is_null": true,
}

type colParamPair struct {
	col   string
	param string
}

func checkListNoOrderByCaseAST(queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if !hasQuerySortClauseMatchingAST(stmt, func(n any) bool { _, ok := n.(*pg_query.CaseExpr); return ok }) {
		return nil
	}
	return []Violation{{
		Check:   checkCodeListNoOrderByCase,
		File:    displayPath,
		Message: formatQueryLabel(queryName) + " uses CASE inside ORDER BY; split into dedicated index-backed per-axis queries instead of runtime sort branching",
	}}
}

func checkNoNullableUnionSortAST(queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if !hasUnionSortedByNullTestAST(stmt) {
		return nil
	}
	return []Violation{{
		Check:   checkCodeNoNullableUnionSort,
		File:    displayPath,
		Message: formatQueryLabel(queryName) + " sorts a UNION result with ORDER BY (... IS [NOT] NULL), forcing a full materialize-and-sort; use dedicated single-partition non-null and null-tail queries instead",
	}}
}

func checkNoOrKeysetCursorAST(queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if badArg := findForbiddenDynamicPaginationArgAST(stmt); badArg != "" {
		return []Violation{{
			Check: checkCodeNoOrKeysetCursor,
			File:  displayPath,
			Message: fmt.Sprintf(
				"%s uses dynamic pagination/sort SQL argument %q; dispatch dedicated static per-axis/per-phase queries in Go",
				formatQueryLabel(queryName), badArg,
			),
		}}
	}
	if reason := findOrKeysetCursorViolationAST(stmt); reason != "" {
		return []Violation{{
			Check: checkCodeNoOrKeysetCursor,
			File:  displayPath,
			Message: fmt.Sprintf(
				"%s uses an OR keyset cursor predicate (%s); split cursor-free First and strict non-null Seek queries to preserve B-tree Index Cond",
				formatQueryLabel(queryName), reason,
			),
		}}
	}
	return nil
}

func checkIndexBreakingPredicatesAST(comments []string, queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if hasWhitelistDirective(comments, allowIndexBreakingPredicateDirective) {
		return nil
	}
	var violations []Violation
	if detail := findTextCastBeforeLikeAST(stmt); detail != "" {
		violations = append(violations, Violation{
			Check: checkCodeNoIndexBreakingPredicates,
			File:  displayPath,
			Message: fmt.Sprintf(
				"%s applies a text cast on the left-hand side of LIKE/ILIKE (%s), defeating B-tree and trigram indexes; use exact equality/lookup or index the native column (or annotate with \"-- %s <reason>\")",
				formatQueryLabel(queryName), detail, allowIndexBreakingPredicateDirective,
			),
		})
	}
	if op := findIsNullBooleanComparisonAST(stmt); op != "" {
		violations = append(violations, Violation{
			Check: checkCodeNoIndexBreakingPredicates,
			File:  displayPath,
			Message: fmt.Sprintf(
				"%s compares a boolean (expr IS [NOT] NULL) predicate with %s, blocking partial-index matching; split into explicit IS NULL / IS NOT NULL queries (or annotate with \"-- %s <reason>\")",
				formatQueryLabel(queryName), op, allowIndexBreakingPredicateDirective,
			),
		})
	}
	return violations
}

func checkListBoundedLimitAST(comments []string, queryName string, stmt *pg_query.Node, displayPath string) []Violation {
	if !isListManyQuery(comments, queryName) || hasWhitelistDirective(comments, allowUnboundedListDirective) {
		return nil
	}
	if sel := stmt.GetSelectStmt(); sel != nil && hasBoundedLimitAST(sel) {
		return nil
	}
	return []Violation{{
		Check: checkCodeListBoundedLimit,
		File:  displayPath,
		Message: fmt.Sprintf(
			"list query %q (:many) must specify an explicit top-level LIMIT (or annotate with \"-- %s <reason>\" for bounded hydration helpers)",
			queryName, allowUnboundedListDirective,
		),
	}}
}

func formatQueryLabel(queryName string) string {
	if queryName == "" {
		return "query"
	}
	return fmt.Sprintf("query %q", queryName)
}

func isListManyQuery(comments []string, queryName string) bool {
	if !strings.HasPrefix(queryName, "List") && !strings.HasPrefix(queryName, "AdminList") {
		return false
	}
	return extractSQLCQueryCommand(comments) == ":many"
}

func hasUnionSortedByNullTestAST(stmt *pg_query.Node) bool {
	unionCTEs := collectUnionCTENamesAST(stmt)
	found := false
	walkAST(stmt, func(n any) bool {
		if found {
			return false
		}
		sel, ok := n.(*pg_query.SelectStmt)
		if !ok || !selectSortClauseHasNullTestAST(sel) {
			return true
		}
		if sel.GetOp() == pg_query.SetOperation_SETOP_UNION || fromClauseReadsUnionAST(sel.GetFromClause(), unionCTEs) {
			found = true
			return false
		}
		return true
	})
	return found
}

func collectUnionCTENamesAST(stmt *pg_query.Node) map[string]bool {
	out := make(map[string]bool)
	walkAST(stmt, func(n any) bool {
		cte, ok := n.(*pg_query.CommonTableExpr)
		if !ok {
			return true
		}
		if hasUnionSelectAST(cte.GetCtequery()) {
			out[strings.ToLower(cte.GetCtename())] = true
		}
		return true
	})
	return out
}

func selectSortClauseHasNullTestAST(sel *pg_query.SelectStmt) bool {
	found := false
	for _, sortNode := range sel.GetSortClause() {
		sb := sortNode.GetSortBy()
		if sb == nil {
			continue
		}
		walkAST(sb.GetNode(), func(inner any) bool {
			if _, ok := inner.(*pg_query.NullTest); ok {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

func fromClauseReadsUnionAST(fromItems []*pg_query.Node, unionCTEs map[string]bool) bool {
	for _, item := range fromItems {
		if fromItemReadsUnionAST(item, unionCTEs) {
			return true
		}
	}
	return false
}

func fromItemReadsUnionAST(item *pg_query.Node, unionCTEs map[string]bool) bool {
	if item == nil {
		return false
	}
	if rv := item.GetRangeVar(); rv != nil {
		return rv.GetSchemaname() == "" && unionCTEs[strings.ToLower(rv.GetRelname())]
	}
	if rs := item.GetRangeSubselect(); rs != nil {
		return hasUnionSelectAST(rs.GetSubquery())
	}
	if je := item.GetJoinExpr(); je != nil {
		return fromItemReadsUnionAST(je.GetLarg(), unionCTEs) || fromItemReadsUnionAST(je.GetRarg(), unionCTEs)
	}
	return false
}

func hasUnionSelectAST(stmt *pg_query.Node) bool {
	found := false
	walkAST(stmt, func(n any) bool {
		if sel, ok := n.(*pg_query.SelectStmt); ok && sel.GetOp() == pg_query.SetOperation_SETOP_UNION {
			found = true
			return false
		}
		return true
	})
	return found
}

func hasQuerySortClauseMatchingAST(stmt *pg_query.Node, match func(any) bool) bool {
	found := false
	walkAST(stmt, func(n any) bool {
		if found {
			return false
		}
		sel, ok := n.(*pg_query.SelectStmt)
		if !ok {
			return true
		}
		for _, sortNode := range sel.GetSortClause() {
			sb := sortNode.GetSortBy()
			if sb == nil {
				continue
			}
			walkAST(sb.GetNode(), func(inner any) bool {
				if match(inner) {
					found = true
					return false
				}
				return true
			})
			if found {
				return false
			}
		}
		return true
	})
	return found
}

func findForbiddenDynamicPaginationArgAST(stmt *pg_query.Node) string {
	badArg := ""
	walkAST(stmt, func(n any) bool {
		if badArg != "" {
			return false
		}
		fc, ok := n.(*pg_query.FuncCall)
		if !ok {
			return true
		}
		if argName, matched := sqlcArgNameFromFuncCall(fc); matched && forbiddenDynamicPaginationArgs[argName] {
			badArg = argName
			return false
		}
		return true
	})
	return badArg
}

func findOrKeysetCursorViolationAST(stmt *pg_query.Node) string {
	reason := ""
	walkAST(stmt, func(n any) bool {
		if reason != "" {
			return false
		}
		switch v := n.(type) {
		case *pg_query.SelectStmt:
			reason = inspectWhereExprForOrKeysetAST(v.GetWhereClause())
		case *pg_query.UpdateStmt:
			reason = inspectWhereExprForOrKeysetAST(v.GetWhereClause())
		case *pg_query.DeleteStmt:
			reason = inspectWhereExprForOrKeysetAST(v.GetWhereClause())
		}
		return reason == ""
	})
	return reason
}

func inspectWhereExprForOrKeysetAST(expr *pg_query.Node) string {
	if expr == nil {
		return ""
	}
	reason := ""
	walkAST(expr, func(n any) bool {
		if reason != "" {
			return false
		}
		if _, isSub := n.(*pg_query.SubLink); isSub {
			return false
		}
		be, ok := n.(*pg_query.BoolExpr)
		if !ok {
			return true
		}
		switch be.GetBoolop() {
		case pg_query.BoolExprType_OR_EXPR:
			reason = checkOrBranchesForKeysetAST(flattenBoolExpr(be, pg_query.BoolExprType_OR_EXPR))
		case pg_query.BoolExprType_AND_EXPR:
			reason = checkOuterBoundOrKeysetAST(flattenBoolExpr(be, pg_query.BoolExprType_AND_EXPR))
		default:
		}
		return reason == ""
	})
	return reason
}

func flattenBoolExpr(be *pg_query.BoolExpr, op pg_query.BoolExprType) []*pg_query.Node {
	args := be.GetArgs()
	out := make([]*pg_query.Node, 0, len(args))
	for _, arg := range args {
		out = append(out, flattenBoolArgs(arg, op)...)
	}
	return out
}

func checkOrBranchesForKeysetAST(branches []*pg_query.Node) string {
	if len(branches) < 2 {
		return ""
	}
	if reason := checkNullableCursorOrBranchesAST(branches); reason != "" {
		return reason
	}
	if reason := checkMultiBranchCursorOrAST(branches); reason != "" {
		return reason
	}
	return checkPositionalMixedDirectionOrAST(branches)
}

func checkNullableCursorOrBranchesAST(branches []*pg_query.Node) string {
	for i, branch := range branches {
		param, isNamedCursor, ok := matchParamIsNullBranchAST(branch)
		if !ok {
			continue
		}
		for j, other := range branches {
			if i == j {
				continue
			}
			if isNamedCursor && hasInequalityExprAST(other) {
				return param + " IS NULL OR inequality comparison"
			}
			if hasTupleInequalityWithParamAST(other, param) {
				return param + " IS NULL OR row-tuple comparison"
			}
		}
	}
	return ""
}

func checkMultiBranchCursorOrAST(branches []*pg_query.Node) string {
	cursorBranches := 0
	for _, branch := range branches {
		if branchReferencesCursorParamAST(branch) {
			cursorBranches++
		}
	}
	if cursorBranches >= 2 {
		return "cursor parameter split across multiple OR branches"
	}
	return ""
}

func checkPositionalMixedDirectionOrAST(branches []*pg_query.Node) string {
	for i, branch := range branches {
		strictCols := collectColumnInequalityParamsAST(branch, false)
		if len(strictCols) == 0 {
			continue
		}
		for j, other := range branches {
			if i != j && hasEqualityAndInequalityMatchAST(other, strictCols) {
				return "mixed-direction OR keyset expansion"
			}
		}
	}
	return ""
}

func checkOuterBoundOrKeysetAST(conjuncts []*pg_query.Node) string {
	if len(conjuncts) < 2 {
		return ""
	}
	var inclusiveCols []colParamPair
	for _, c := range conjuncts {
		inclusiveCols = append(inclusiveCols, collectColumnInequalityParamsAST(c, true)...)
	}
	if len(inclusiveCols) == 0 {
		return ""
	}
	for _, c := range conjuncts {
		be := c.GetBoolExpr()
		if be == nil || be.GetBoolop() != pg_query.BoolExprType_OR_EXPR {
			continue
		}
		orBranches := flattenBoolArgs(c, pg_query.BoolExprType_OR_EXPR)
		if matchesOuterBoundOrBranchesAST(orBranches, inclusiveCols) {
			return "outer-bounded OR keyset expansion"
		}
	}
	return ""
}

func matchesOuterBoundOrBranchesAST(orBranches []*pg_query.Node, inclusiveCols []colParamPair) bool {
	for i, branch := range orBranches {
		strictPairs := collectColumnInequalityParamsAST(branch, false)
		if !hasSharedColParam(strictPairs, inclusiveCols) {
			continue
		}
		for j, other := range orBranches {
			if i != j && hasInequalityExprAST(other) {
				return true
			}
		}
	}
	return false
}

func matchParamIsNullBranchAST(branch *pg_query.Node) (string, bool, bool) {
	nt := branch.GetNullTest()
	if nt == nil || nt.GetNulltesttype() != pg_query.NullTestType_IS_NULL {
		return "", false, false
	}
	base := unwrapTypeCast(nt.GetArg())
	if argName, ok := sqlcArgName(base); ok {
		return argName, isCursorParamName(argName), true
	}
	if pr := base.GetParamRef(); pr != nil {
		return fmt.Sprintf("$%d", pr.GetNumber()), false, true
	}
	return "", false, false
}

func isCursorParamName(name string) bool {
	lower := strings.ToLower(name)
	return lower == "cursor" || strings.HasPrefix(lower, "cursor_") || strings.HasPrefix(lower, "after_") || strings.HasPrefix(lower, "before_")
}

func branchReferencesCursorParamAST(branch *pg_query.Node) bool {
	found := false
	walkAST(branch, func(n any) bool {
		if found {
			return false
		}
		if fc, ok := n.(*pg_query.FuncCall); ok {
			if argName, matched := sqlcArgNameFromFuncCall(fc); matched && isCursorParamName(argName) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func hasInequalityExprAST(node *pg_query.Node) bool {
	found := false
	walkAST(node, func(n any) bool {
		if found {
			return false
		}
		if _, isSub := n.(*pg_query.SubLink); isSub {
			return false
		}
		if ae, ok := n.(*pg_query.A_Expr); ok && ae.GetKind() == pg_query.A_Expr_Kind_AEXPR_OP && isInequalityOpName(ae.GetName()) {
			found = true
			return false
		}
		return true
	})
	return found
}

func hasTupleInequalityWithParamAST(node *pg_query.Node, param string) bool {
	found := false
	walkAST(node, func(n any) bool {
		if found {
			return false
		}
		if _, isSub := n.(*pg_query.SubLink); isSub {
			return false
		}
		ae, ok := n.(*pg_query.A_Expr)
		if !ok || ae.GetKind() != pg_query.A_Expr_Kind_AEXPR_OP || !isInequalityOpName(ae.GetName()) {
			return true
		}
		if ae.GetLexpr().GetRowExpr() == nil || ae.GetRexpr().GetRowExpr() == nil {
			return true
		}
		if nodeContainsParamAST(ae.GetLexpr(), param) || nodeContainsParamAST(ae.GetRexpr(), param) {
			found = true
			return false
		}
		return true
	})
	return found
}

func nodeContainsParamAST(node *pg_query.Node, param string) bool {
	found := false
	walkAST(node, func(n any) bool {
		if found {
			return false
		}
		switch v := n.(type) {
		case *pg_query.ParamRef:
			if fmt.Sprintf("$%d", v.GetNumber()) == param {
				found = true
				return false
			}
		case *pg_query.FuncCall:
			if argName, ok := sqlcArgNameFromFuncCall(v); ok && strings.EqualFold(argName, param) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func collectColumnInequalityParamsAST(branch *pg_query.Node, inclusive bool) []colParamPair {
	var pairs []colParamPair
	for _, c := range flattenBoolArgs(branch, pg_query.BoolExprType_AND_EXPR) {
		ae := c.GetAExpr()
		if ae == nil || ae.GetKind() != pg_query.A_Expr_Kind_AEXPR_OP {
			continue
		}
		ops := nodeStringList(ae.GetName())
		if len(ops) != 1 {
			continue
		}
		if inclusive {
			if ops[0] != "<=" && ops[0] != ">=" {
				continue
			}
		} else if ops[0] != "<" && ops[0] != ">" {
			continue
		}
		if pair, ok := extractColParamComparisonAST(ae.GetLexpr(), ae.GetRexpr()); ok {
			pairs = append(pairs, pair)
		}
	}
	return pairs
}

func hasEqualityAndInequalityMatchAST(branch *pg_query.Node, strictCols []colParamPair) bool {
	conjuncts := flattenBoolArgs(branch, pg_query.BoolExprType_AND_EXPR)
	if len(conjuncts) < 2 {
		return false
	}
	matchedEq := false
	hasOtherIneq := false
	for _, c := range conjuncts {
		if pair, ok := matchEqualityColParamAST(c); ok {
			if hasSharedColParam([]colParamPair{pair}, strictCols) {
				matchedEq = true
			}
			continue
		}
		if hasInequalityExprAST(c) {
			hasOtherIneq = true
		}
	}
	return matchedEq && hasOtherIneq
}

func matchEqualityColParamAST(c *pg_query.Node) (colParamPair, bool) {
	ae := c.GetAExpr()
	if ae == nil || ae.GetKind() != pg_query.A_Expr_Kind_AEXPR_OP {
		return colParamPair{}, false
	}
	if ops := nodeStringList(ae.GetName()); len(ops) != 1 || ops[0] != "=" {
		return colParamPair{}, false
	}
	return extractColParamComparisonAST(ae.GetLexpr(), ae.GetRexpr())
}

func hasSharedColParam(a, b []colParamPair) bool {
	for _, pa := range a {
		for _, pb := range b {
			if pa.col == pb.col && pa.param == pb.param {
				return true
			}
		}
	}
	return false
}

func extractColParamComparisonAST(lhs, rhs *pg_query.Node) (colParamPair, bool) {
	if col, param := extractSimpleColumnKeyAST(lhs), extractParamKeyAST(rhs); col != "" && param != "" {
		return colParamPair{col: col, param: param}, true
	}
	if col, param := extractSimpleColumnKeyAST(rhs), extractParamKeyAST(lhs); col != "" && param != "" {
		return colParamPair{col: col, param: param}, true
	}
	return colParamPair{}, false
}

func extractSimpleColumnKeyAST(node *pg_query.Node) string {
	base := unwrapTypeCast(node)
	if base == nil {
		return ""
	}
	if cr := base.GetColumnRef(); cr != nil {
		parts := nodeStringList(cr.GetFields())
		if len(parts) == 1 || len(parts) == 2 {
			return parts[len(parts)-1]
		}
		return ""
	}
	if fc := base.GetFuncCall(); fc != nil && len(fc.GetArgs()) == 1 {
		_, name := funcCallParts(fc)
		inner := extractSimpleColumnKeyAST(fc.GetArgs()[0])
		if name != "" && inner != "" {
			return name + "(" + inner + ")"
		}
	}
	return ""
}

func extractParamKeyAST(node *pg_query.Node) string {
	base := unwrapTypeCast(node)
	if base == nil {
		return ""
	}
	if argName, ok := sqlcArgName(base); ok {
		return "arg:" + argName
	}
	if pr := base.GetParamRef(); pr != nil {
		return fmt.Sprintf("$%d", pr.GetNumber())
	}
	return ""
}

func findTextCastBeforeLikeAST(stmt *pg_query.Node) string {
	detail := ""
	walkAST(stmt, func(n any) bool {
		if detail != "" {
			return false
		}
		ae, ok := n.(*pg_query.A_Expr)
		if !ok {
			return true
		}
		if ae.GetKind() != pg_query.A_Expr_Kind_AEXPR_LIKE && ae.GetKind() != pg_query.A_Expr_Kind_AEXPR_ILIKE {
			return true
		}
		detail = findColumnTextCastAST(ae.GetLexpr())
		return detail == ""
	})
	return detail
}

func findColumnTextCastAST(expr *pg_query.Node) string {
	detail := ""
	walkAST(expr, func(n any) bool {
		if detail != "" {
			return false
		}
		if _, isSub := n.(*pg_query.SubLink); isSub {
			return false
		}
		tc, ok := n.(*pg_query.TypeCast)
		if !ok {
			return true
		}
		typeName, matched := isTextTypeName(tc.GetTypeName())
		if !matched || isScalarParamOrLiteralAST(tc.GetArg()) {
			return true
		}
		detail = "::" + typeName
		return false
	})
	return detail
}

func findIsNullBooleanComparisonAST(stmt *pg_query.Node) string {
	op := ""
	walkAST(stmt, func(n any) bool {
		if op != "" {
			return false
		}
		for _, predRoot := range extractPredicateRoots(n) {
			if found := scanPredicateIsNullComparisonAST(predRoot); found != "" {
				op = found
				return false
			}
		}
		return true
	})
	return op
}

func extractPredicateRoots(n any) []*pg_query.Node {
	switch v := n.(type) {
	case *pg_query.SelectStmt:
		return []*pg_query.Node{v.GetWhereClause(), v.GetHavingClause()}
	case *pg_query.JoinExpr:
		return []*pg_query.Node{v.GetQuals()}
	case *pg_query.UpdateStmt:
		return []*pg_query.Node{v.GetWhereClause()}
	case *pg_query.DeleteStmt:
		return []*pg_query.Node{v.GetWhereClause()}
	case *pg_query.FuncCall:
		return []*pg_query.Node{v.GetAggFilter()}
	default:
		return nil
	}
}

func scanPredicateIsNullComparisonAST(pred *pg_query.Node) string {
	if pred == nil {
		return ""
	}
	found := ""
	walkAST(pred, func(n any) bool {
		if found != "" {
			return false
		}
		if _, isSub := n.(*pg_query.SubLink); isSub {
			return false
		}
		ae, ok := n.(*pg_query.A_Expr)
		if !ok {
			return true
		}
		opLabel, matched := matchBooleanNullComparisonOp(ae)
		if !matched {
			return true
		}
		if unwrapTypeCast(ae.GetLexpr()).GetNullTest() != nil || unwrapTypeCast(ae.GetRexpr()).GetNullTest() != nil {
			found = opLabel
			return false
		}
		return true
	})
	return found
}

func matchBooleanNullComparisonOp(ae *pg_query.A_Expr) (string, bool) {
	switch ae.GetKind() {
	case pg_query.A_Expr_Kind_AEXPR_DISTINCT:
		return "IS DISTINCT FROM", true
	case pg_query.A_Expr_Kind_AEXPR_NOT_DISTINCT:
		return "IS NOT DISTINCT FROM", true
	case pg_query.A_Expr_Kind_AEXPR_OP:
		ops := nodeStringList(ae.GetName())
		if len(ops) == 1 && (ops[0] == "=" || ops[0] == "<>" || ops[0] == "!=") {
			return ops[0], true
		}
		return "", false
	default:
		return "", false
	}
}
