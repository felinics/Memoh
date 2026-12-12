package main

import (
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const (
	checkCodeListNoOrderByCase  = "check_list_no_order_by_case"
	checkCodeNoOrKeysetCursor   = "check_no_or_keyset_cursor"
	checkCodeListBoundedLimit   = "check_list_bounded_limit"
	allowUnboundedListDirective = "migrationlint:allow-unbounded-list"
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

func checkListNoOrderByCase(queryName string, tokens []sqllex.Token, displayPath string) []Violation {
	if !hasQueryOrderByCase(tokens) {
		return nil
	}
	return []Violation{{
		Check:   checkCodeListNoOrderByCase,
		File:    displayPath,
		Message: formatQueryLabel(queryName) + " uses CASE inside ORDER BY; split into dedicated index-backed per-axis queries instead of runtime sort branching",
	}}
}

func checkNoOrKeysetCursor(queryName string, tokens []sqllex.Token, displayPath string) []Violation {
	if badArg := findForbiddenDynamicPaginationArg(tokens); badArg != "" {
		return []Violation{{
			Check: checkCodeNoOrKeysetCursor,
			File:  displayPath,
			Message: fmt.Sprintf(
				"%s uses dynamic pagination/sort SQL argument %q; dispatch dedicated static per-axis/per-phase queries in Go",
				formatQueryLabel(queryName), badArg,
			),
		}}
	}
	if reason := findOrKeysetCursorViolation(tokens); reason != "" {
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

func checkListBoundedLimit(block sqlStatementBlock, queryName string, tokens []sqllex.Token, displayPath string) []Violation {
	if !isListManyQuery(block.headerComments, queryName) {
		return nil
	}
	if hasWhitelistDirective(block.headerComments, allowUnboundedListDirective) {
		return nil
	}
	if hasTopLevelBound(tokens) {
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

func extractSQLCQueryCommand(comments []string) string {
	for _, line := range comments {
		after, ok := strings.CutPrefix(strings.TrimSpace(line), "--")
		if !ok {
			continue
		}
		rest, hasName := strings.CutPrefix(strings.TrimSpace(after), sqlcNameDirectivePrefix)
		if !hasName {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) >= 2 {
			return fields[1]
		}
	}
	return ""
}

func hasQueryOrderByCase(tokens []sqllex.Token) bool {
	var openParens []int
	for i := range tokens {
		switch tokens[i].Text {
		case "(":
			openParens = append(openParens, i)
			continue
		case ")":
			if len(openParens) > 0 {
				openParens = openParens[:len(openParens)-1]
			}
			continue
		}
		if !sqllex.IsWord(tokens, i, "order") || !sqllex.IsWord(tokens, i+1, "by") {
			continue
		}
		if len(openParens) > 0 && !isSubqueryParen(tokens, openParens[len(openParens)-1]) {
			continue
		}
		if orderBySliceContainsCase(tokens[i+2:]) {
			return true
		}
	}
	return false
}

func isSubqueryParen(tokens []sqllex.Token, openIdx int) bool {
	for cur := openIdx + 1; cur < len(tokens); cur++ {
		if tokens[cur].Text == "(" {
			continue
		}
		return sqllex.IsWord(tokens, cur, sqlKwSelect) || sqllex.IsWord(tokens, cur, sqlKwWith)
	}
	return false
}

func orderBySliceContainsCase(rest []sqllex.Token) bool {
	depth := 0
	for i := range rest {
		switch rest[i].Text {
		case "(":
			depth++
			continue
		case ")":
			if depth == 0 {
				return false
			}
			depth--
			continue
		}
		if depth == 0 && isOrderByClauseTerminator(rest, i) {
			return false
		}
		if sqllex.IsWord(rest, i, "case") {
			return true
		}
	}
	return false
}

func isOrderByClauseTerminator(tokens []sqllex.Token, i int) bool {
	if tokens[i].Text == ";" {
		return true
	}
	if tokens[i].Kind != sqllex.KindWord {
		return false
	}
	return isSelectClauseTerminator(tokens, i) || sqllex.IsWord(tokens, i, "offset")
}

func findForbiddenDynamicPaginationArg(tokens []sqllex.Token) string {
	for i := range tokens {
		argName, ok := sqlcArgNameAt(tokens, i)
		if ok && forbiddenDynamicPaginationArgs[strings.ToLower(argName)] {
			return argName
		}
	}
	return ""
}

func sqlcArgNameAt(tokens []sqllex.Token, i int) (string, bool) {
	if i+5 >= len(tokens) {
		return "", false
	}
	if !sqllex.IsWord(tokens, i, "sqlc") ||
		tokens[i+1].Text != "." ||
		(!sqllex.IsWord(tokens, i+2, "arg") && !sqllex.IsWord(tokens, i+2, "narg")) ||
		tokens[i+3].Text != "(" ||
		!tokens[i+4].IsIdent() ||
		tokens[i+5].Text != ")" {
		return "", false
	}
	return tokens[i+4].Text, true
}

func findOrKeysetCursorViolation(tokens []sqllex.Token) string {
	for _, whereTokens := range extractAllWhereClauses(tokens) {
		if reason := inspectExprForOrKeyset(whereTokens); reason != "" {
			return reason
		}
	}
	return ""
}

func extractAllWhereClauses(tokens []sqllex.Token) [][]sqllex.Token {
	var clauses [][]sqllex.Token
	for i := range tokens {
		if !sqllex.IsWord(tokens, i, "where") {
			continue
		}
		end := scanWhereClauseEnd(tokens, i+1)
		if end > i+1 {
			clauses = append(clauses, tokens[i+1:end])
		}
	}
	return clauses
}

func scanWhereClauseEnd(tokens []sqllex.Token, start int) int {
	depth := 0
	for i := start; i < len(tokens); i++ {
		switch tokens[i].Text {
		case "(":
			depth++
			continue
		case ")":
			if depth == 0 {
				return i
			}
			depth--
			continue
		}
		if depth != 0 {
			continue
		}
		if isWhereClauseTerminator(tokens, i) {
			return i
		}
	}
	return len(tokens)
}

func isWhereClauseTerminator(tokens []sqllex.Token, i int) bool {
	if tokens[i].Text == ";" {
		return true
	}
	if tokens[i].Kind != sqllex.KindWord {
		return false
	}
	return isSelectClauseTerminator(tokens, i) || sqllex.IsWord(tokens, i, "offset") || sqllex.IsWord(tokens, i, "returning")
}

func inspectExprForOrKeyset(expr []sqllex.Token) string {
	expr = unwrapOuterParens(expr)
	if len(expr) == 0 {
		return ""
	}
	branches := splitTopLevelWord(expr, "or")
	if len(branches) >= 2 {
		if reason := checkOrBranchesForKeyset(branches); reason != "" {
			return reason
		}
	}
	for _, branch := range branches {
		conjuncts := splitTopLevelWord(unwrapOuterParens(branch), "and")
		if reason := checkOuterBoundOrKeyset(conjuncts); reason != "" {
			return reason
		}
		for _, conjunct := range conjuncts {
			if reason := inspectNestedParensForOrKeyset(conjunct); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func inspectNestedParensForOrKeyset(tokens []sqllex.Token) string {
	tokens = unwrapOuterParens(tokens)
	if hasTopLevelWord(tokens, "or") {
		return inspectExprForOrKeyset(tokens)
	}
	for i := 0; i < len(tokens); i++ {
		if tokens[i].Text != "(" {
			continue
		}
		closeIdx := sqllex.FindMatchingParen(tokens, i)
		if closeIdx <= i {
			continue
		}
		inner := tokens[i+1 : closeIdx]
		if !isSubqueryParen(tokens, i) {
			if reason := inspectExprForOrKeyset(inner); reason != "" {
				return reason
			}
		}
		i = closeIdx
	}
	return ""
}

func checkOrBranchesForKeyset(branches [][]sqllex.Token) string {
	if reason := checkNullableCursorOrBranches(branches); reason != "" {
		return reason
	}
	if reason := checkMultiBranchCursorOr(branches); reason != "" {
		return reason
	}
	return checkPositionalMixedDirectionOr(branches)
}

func checkNullableCursorOrBranches(branches [][]sqllex.Token) string {
	for i, branch := range branches {
		param, isNamedCursor, ok := matchParamIsNullBranch(branch)
		if !ok {
			continue
		}
		for j, other := range branches {
			if i == j {
				continue
			}
			if isNamedCursor && hasInequalityOp(other) {
				return param + " IS NULL OR inequality comparison"
			}
			if hasTupleInequalityWithParam(other, param) {
				return param + " IS NULL OR row-tuple comparison"
			}
		}
	}
	return ""
}

func checkMultiBranchCursorOr(branches [][]sqllex.Token) string {
	cursorBranches := 0
	for _, branch := range branches {
		if branchReferencesCursorParam(branch) {
			cursorBranches++
		}
	}
	if cursorBranches >= 2 {
		return "cursor parameter split across multiple OR branches"
	}
	return ""
}

func checkPositionalMixedDirectionOr(branches [][]sqllex.Token) string {
	for i, branch := range branches {
		strictCols := collectColumnStrictInequalityParams(branch)
		if len(strictCols) == 0 {
			continue
		}
		for j, other := range branches {
			if i == j {
				continue
			}
			if hasEqualityAndInequalityMatch(other, strictCols) {
				return "mixed-direction OR keyset expansion"
			}
		}
	}
	return ""
}

func matchParamIsNullBranch(branch []sqllex.Token) (string, bool, bool) {
	b := unwrapOuterParens(branch)
	if len(b) < 3 || !sqllex.IsWord(b, len(b)-1, "null") || !sqllex.IsWord(b, len(b)-2, "is") {
		return "", false, false
	}
	lhs := b[:len(b)-2]
	end := stripTrailingTypeCasts(lhs)
	base := unwrapOuterParens(lhs[:end])
	if argName, ok := sqlcArgNameAt(base, 0); ok && len(base) == 6 {
		return argName, isCursorParamName(argName), true
	}
	if len(base) == 1 && base[0].Kind == sqllex.KindPunct && len(base[0].Text) >= 2 && base[0].Text[0] == '$' {
		return base[0].Text, false, true
	}
	return "", false, false
}

func isCursorParamName(name string) bool {
	lower := strings.ToLower(name)
	return lower == "cursor" || strings.HasPrefix(lower, "cursor_") || strings.HasPrefix(lower, "after_") || strings.HasPrefix(lower, "before_")
}

func branchReferencesCursorParam(tokens []sqllex.Token) bool {
	for i := range tokens {
		if argName, ok := sqlcArgNameAt(tokens, i); ok && isCursorParamName(argName) {
			return true
		}
	}
	return false
}

func hasInequalityOp(tokens []sqllex.Token) bool {
	for _, tok := range tokens {
		if tok.Kind == sqllex.KindPunct {
			switch tok.Text {
			case "<", ">", "<=", ">=":
				return true
			}
		}
	}
	return false
}

func hasTupleInequalityWithParam(tokens []sqllex.Token, param string) bool {
	for i := range tokens {
		if tokens[i].Kind != sqllex.KindPunct || (tokens[i].Text != "<" && tokens[i].Text != ">" && tokens[i].Text != "<=" && tokens[i].Text != ">=") {
			continue
		}
		lhsInner, okLHS := extractTupleBefore(tokens, i)
		rhsInner, okRHS := extractTupleAfter(tokens, i)
		if !okLHS || !okRHS {
			continue
		}
		if containsParamToken(lhsInner, param) || containsParamToken(rhsInner, param) {
			return true
		}
	}
	return false
}

func extractTupleBefore(tokens []sqllex.Token, opIdx int) ([]sqllex.Token, bool) {
	if opIdx == 0 || tokens[opIdx-1].Text != ")" {
		return nil, false
	}
	openIdx := findMatchingOpenParen(tokens, opIdx-1)
	if openIdx < 0 {
		return nil, false
	}
	inner := tokens[openIdx+1 : opIdx-1]
	if !hasTopLevelComma(inner) {
		return nil, false
	}
	return inner, true
}

func extractTupleAfter(tokens []sqllex.Token, opIdx int) ([]sqllex.Token, bool) {
	openIdx := opIdx + 1
	if openIdx < len(tokens) && sqllex.IsWord(tokens, openIdx, "row") {
		openIdx++
	}
	if openIdx >= len(tokens) || tokens[openIdx].Text != "(" {
		return nil, false
	}
	closeIdx := sqllex.FindMatchingParen(tokens, openIdx)
	if closeIdx <= openIdx {
		return nil, false
	}
	inner := tokens[openIdx+1 : closeIdx]
	if !hasTopLevelComma(inner) {
		return nil, false
	}
	return inner, true
}

func findMatchingOpenParen(tokens []sqllex.Token, closeIdx int) int {
	depth := 0
	for i := closeIdx; i >= 0; i-- {
		switch tokens[i].Text {
		case ")":
			depth++
		case "(":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func hasTopLevelComma(tokens []sqllex.Token) bool {
	depth := 0
	for _, tok := range tokens {
		switch tok.Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

func containsParamToken(tokens []sqllex.Token, param string) bool {
	for i := range tokens {
		if tokens[i].Kind == sqllex.KindPunct && tokens[i].Text == param {
			return true
		}
		if argName, ok := sqlcArgNameAt(tokens, i); ok && strings.EqualFold(argName, param) {
			return true
		}
	}
	return false
}

func checkOuterBoundOrKeyset(conjuncts [][]sqllex.Token) string {
	if len(conjuncts) < 2 {
		return ""
	}
	var inclusiveCols []colParamPair
	for _, conjunct := range conjuncts {
		inclusiveCols = append(inclusiveCols, collectColumnInequalityParams(conjunct, true)...)
	}
	if len(inclusiveCols) == 0 {
		return ""
	}
	for _, conjunct := range conjuncts {
		orBranches := splitTopLevelWord(unwrapOuterParens(conjunct), "or")
		if len(orBranches) < 2 {
			continue
		}
		if matchesOuterBoundOrBranches(orBranches, inclusiveCols) {
			return "outer-bounded OR keyset expansion"
		}
	}
	return ""
}

func matchesOuterBoundOrBranches(orBranches [][]sqllex.Token, inclusiveCols []colParamPair) bool {
	for i, branch := range orBranches {
		strictPairs := collectColumnStrictInequalityParams(branch)
		if !hasSharedColParam(strictPairs, inclusiveCols) {
			continue
		}
		for j, other := range orBranches {
			if i != j && hasInequalityOp(other) {
				return true
			}
		}
	}
	return false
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

func collectColumnStrictInequalityParams(branch []sqllex.Token) []colParamPair {
	return collectColumnInequalityParams(branch, false)
}

func collectColumnInequalityParams(branch []sqllex.Token, inclusive bool) []colParamPair {
	var pairs []colParamPair
	for _, conjunct := range splitTopLevelWord(unwrapOuterParens(branch), "and") {
		c := unwrapOuterParens(conjunct)
		for i := 1; i+1 < len(c); i++ {
			if c[i].Kind != sqllex.KindPunct {
				continue
			}
			if inclusive {
				if c[i].Text != "<=" && c[i].Text != ">=" {
					continue
				}
			} else if c[i].Text != "<" && c[i].Text != ">" {
				continue
			}
			if pair, ok := extractColParamComparison(c[:i], c[i+1:]); ok {
				pairs = append(pairs, pair)
			}
		}
	}
	return pairs
}

func hasEqualityAndInequalityMatch(branch []sqllex.Token, strictCols []colParamPair) bool {
	conjuncts := splitTopLevelWord(unwrapOuterParens(branch), "and")
	if len(conjuncts) < 2 {
		return false
	}
	matchedEq := false
	hasOtherIneq := false
	for _, conjunct := range conjuncts {
		c := unwrapOuterParens(conjunct)
		if eqIdx := findTopLevelEquals(c); eqIdx > 0 && eqIdx+1 < len(c) {
			if pair, ok := extractColParamComparison(c[:eqIdx], c[eqIdx+1:]); ok {
				if hasSharedColParam([]colParamPair{pair}, strictCols) {
					matchedEq = true
				}
			}
			continue
		}
		if hasInequalityOp(c) {
			hasOtherIneq = true
		}
	}
	return matchedEq && hasOtherIneq
}

func extractColParamComparison(lhs, rhs []sqllex.Token) (colParamPair, bool) {
	if col, param := extractSimpleColumnKey(lhs), extractParamKey(rhs); col != "" && param != "" {
		return colParamPair{col: col, param: param}, true
	}
	if col, param := extractSimpleColumnKey(rhs), extractParamKey(lhs); col != "" && param != "" {
		return colParamPair{col: col, param: param}, true
	}
	return colParamPair{}, false
}

func extractSimpleColumnKey(expr []sqllex.Token) string {
	expr = unwrapOuterParens(expr)
	if len(expr) == 0 {
		return ""
	}
	end := stripTrailingTypeCasts(expr)
	expr = unwrapOuterParens(expr[:end])
	switch {
	case len(expr) == 1 && expr[0].IsIdent():
		return strings.ToLower(expr[0].Text)
	case len(expr) == 3 && expr[0].IsIdent() && expr[1].Text == "." && expr[2].IsIdent():
		return strings.ToLower(expr[2].Text)
	case len(expr) >= 4 && expr[0].IsIdent() && expr[1].Text == "(" && expr[len(expr)-1].Text == ")":
		if sqllex.FindMatchingParen(expr, 1) != len(expr)-1 {
			return ""
		}
		inner := extractSimpleColumnKey(expr[2 : len(expr)-1])
		if inner == "" {
			return ""
		}
		return strings.ToLower(expr[0].Text) + "(" + inner + ")"
	default:
		return ""
	}
}

func extractParamKey(expr []sqllex.Token) string {
	expr = unwrapOuterParens(expr)
	if len(expr) == 0 {
		return ""
	}
	end := stripTrailingTypeCasts(expr)
	base := unwrapOuterParens(expr[:end])
	if argName, ok := sqlcArgNameAt(base, 0); ok && len(base) == 6 {
		return "arg:" + strings.ToLower(argName)
	}
	if len(base) == 1 && base[0].Kind == sqllex.KindPunct && len(base[0].Text) >= 2 && base[0].Text[0] == '$' {
		return base[0].Text
	}
	return ""
}
