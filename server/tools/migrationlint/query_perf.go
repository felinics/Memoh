package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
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

type cteDef struct {
	name string
	body []sqllex.Token
}

func checkDomainQueryPerformance(sqlText, displayPath string) []Violation {
	blocks := splitSQLStatementBlocks(sqlText)
	var violations []Violation
	for _, block := range blocks {
		tokens := sqllex.Tokenize(block.rawSQL, queryLexOpts)
		if len(tokens) == 0 {
			continue
		}
		queryName := extractSQLCQueryName(block.headerComments)
		violations = append(violations, checkReadOnlyQueryNoDML(block, queryName, tokens, displayPath)...)
		violations = append(violations, checkScannerNoOffset(block, queryName, tokens, displayPath)...)
		violations = append(violations, checkRetentionDeleteBounded(block, queryName, tokens, displayPath)...)
		violations = append(violations, checkListNoOrderByCase(queryName, tokens, displayPath)...)
		violations = append(violations, checkNoOrKeysetCursor(queryName, tokens, displayPath)...)
		violations = append(violations, checkListBoundedLimit(block, queryName, tokens, displayPath)...)
	}
	return violations
}

func checkReadOnlyQueryNoDML(block sqlStatementBlock, queryName string, tokens []sqllex.Token, displayPath string) []Violation {
	if !hasReadOnlyQueryPrefix(queryName) {
		return nil
	}
	if hasWhitelistDirective(block.headerComments, allowDMLInReadDirective) {
		return nil
	}
	dmlKw := findForbiddenReadDML(tokens)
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

func findForbiddenReadDML(tokens []sqllex.Token) string {
	starts := computeStmtStarts(tokens, true)
	for idx := range starts {
		if kw := readDMLKeyword(tokens, idx); kw != "" {
			return kw
		}
	}
	for _, body := range extractAllCTEBodies(tokens) {
		if kw := findForbiddenReadDML(body); kw != "" {
			return kw
		}
	}
	for i := range tokens {
		if i > 0 && tokens[i-1].Text == "(" && isParenthesizedDMLStart(tokens, i) {
			return strings.ToUpper(tokens[i].Text)
		}
	}
	return ""
}

func readDMLKeyword(tokens []sqllex.Token, idx int) string {
	if idx < 0 || idx >= len(tokens) || tokens[idx].Kind != sqllex.KindWord {
		return ""
	}
	switch strings.ToLower(tokens[idx].Text) {
	case sqlKwInsert, sqlKwUpdate, sqlKwDelete, sqlKwMerge:
		return strings.ToUpper(tokens[idx].Text)
	default:
		return ""
	}
}

func isParenthesizedDMLStart(tokens []sqllex.Token, idx int) bool {
	if idx < 0 || idx >= len(tokens) || tokens[idx].Kind != sqllex.KindWord {
		return false
	}
	switch strings.ToLower(tokens[idx].Text) {
	case sqlKwInsert, sqlKwMerge:
		return sqllex.IsWord(tokens, idx+1, sqlKwInto)
	case sqlKwDelete:
		return sqllex.IsWord(tokens, idx+1, sqlKwFrom)
	case sqlKwUpdate:
		if idx == 0 || tokens[idx-1].Text != "(" {
			return false
		}
		closeIdx := sqllex.FindMatchingParen(tokens, idx-1)
		if closeIdx <= idx {
			return false
		}
		return hasTopLevelWord(tokens[idx+1:closeIdx], "set")
	default:
		return false
	}
}

func extractAllCTEBodies(tokens []sqllex.Token) [][]sqllex.Token {
	var bodies [][]sqllex.Token
	for i := range tokens {
		if !sqllex.IsWord(tokens, i, sqlKwWith) || (i > 0 && tokens[i-1].Text != "(") {
			continue
		}
		ctes, _ := parseWithClauseCTEs(tokens, i)
		for _, cte := range ctes {
			bodies = append(bodies, cte.body)
		}
	}
	return bodies
}

func parseWithClauseCTEs(tokens []sqllex.Token, withIdx int) ([]cteDef, int) {
	if !sqllex.IsWord(tokens, withIdx, sqlKwWith) {
		return nil, withIdx
	}
	j := withIdx + 1
	if sqllex.IsWord(tokens, j, "recursive") {
		j++
	}
	var defs []cteDef
	for j < len(tokens) {
		def, nextIdx, ok := parseSingleCTE(tokens, j)
		if !ok {
			break
		}
		defs = append(defs, def)
		j = nextIdx
		if j < len(tokens) && tokens[j].Text == "," {
			j++
			continue
		}
		break
	}
	return defs, j
}

func parseSingleCTE(stmt []sqllex.Token, j int) (cteDef, int, bool) {
	if j >= len(stmt) || !stmt[j].IsIdent() {
		return cteDef{}, j, false
	}
	name := strings.ToLower(stmt[j].Text)
	j++
	if j < len(stmt) && stmt[j].Text == "(" {
		closeIdx := sqllex.FindMatchingParen(stmt, j)
		if closeIdx < 0 {
			return cteDef{}, j, false
		}
		j = closeIdx + 1
	}
	if !sqllex.IsWord(stmt, j, "as") {
		return cteDef{}, j, false
	}
	j++
	if sqllex.IsWord(stmt, j, "not") {
		j++
	}
	if sqllex.IsWord(stmt, j, "materialized") {
		j++
	}
	if j >= len(stmt) || stmt[j].Text != "(" {
		return cteDef{}, j, false
	}
	closeIdx := sqllex.FindMatchingParen(stmt, j)
	if closeIdx < 0 {
		return cteDef{}, j, false
	}
	return cteDef{name: name, body: stmt[j+1 : closeIdx]}, closeIdx + 1, true
}

func checkScannerNoOffset(block sqlStatementBlock, queryName string, tokens []sqllex.Token, displayPath string) []Violation {
	if !hasOffsetKeyword(tokens) {
		return nil
	}
	if hasWhitelistDirective(block.headerComments, allowOffsetDirective) {
		return nil
	}
	label := "query"
	if queryName != "" {
		label = fmt.Sprintf("query %q", queryName)
	}
	return []Violation{{
		Check: checkCodeScannerNoOffset,
		File:  displayPath,
		Message: fmt.Sprintf(
			"%s uses OFFSET pagination; use keyset cursor pagination instead (or annotate with \"-- %s <reason>\")",
			label, allowOffsetDirective,
		),
	}}
}

func hasOffsetKeyword(tokens []sqllex.Token) bool {
	for i := range tokens {
		if !sqllex.IsWord(tokens, i, "offset") {
			continue
		}
		if i > 0 && tokens[i-1].Text == "." {
			continue
		}
		if isInsideSQLCArgMacro(tokens, i) {
			continue
		}
		return true
	}
	return false
}

func isInsideSQLCArgMacro(tokens []sqllex.Token, idx int) bool {
	return idx >= 4 &&
		tokens[idx-1].Text == "(" &&
		(sqllex.IsWord(tokens, idx-2, "arg") || sqllex.IsWord(tokens, idx-2, "narg")) &&
		tokens[idx-3].Text == "." &&
		sqllex.IsWord(tokens, idx-4, "sqlc")
}

func checkRetentionDeleteBounded(block sqlStatementBlock, queryName string, tokens []sqllex.Token, displayPath string) []Violation {
	if !isDeleteQuery(tokens) {
		return nil
	}
	if hasWhitelistDirective(block.headerComments, allowUnboundedDeleteDirective) {
		return nil
	}
	byName := hasRetentionDeletePrefix(queryName)
	byRange := !byName && hasRangeOrTimePredicate(tokens) && !isSingleEntityEqualityDelete(tokens)
	if !byName && !byRange {
		return nil
	}
	if hasBoundedDeleteLimit(tokens) {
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

func isDeleteQuery(tokens []sqllex.Token) bool {
	for idx := range computeStmtStarts(tokens, true) {
		if sqllex.IsWord(tokens, idx, sqlKwDelete) {
			return true
		}
	}
	return slices.ContainsFunc(extractAllCTEBodies(tokens), isDeleteQuery)
}

func hasRetentionDeletePrefix(queryName string) bool {
	for _, prefix := range retentionNamePrefixes {
		if strings.HasPrefix(queryName, prefix) {
			return true
		}
	}
	return false
}

func hasRangeOrTimePredicate(tokens []sqllex.Token) bool {
	for i, tok := range tokens {
		if tok.Kind == sqllex.KindPunct {
			switch tok.Text {
			case "<", "<=", ">", ">=":
				return true
			}
		}
		if sqllex.IsWord(tokens, i, "interval") || sqllex.IsWord(tokens, i, "between") {
			return true
		}
	}
	return false
}

func isSingleEntityEqualityDelete(tokens []sqllex.Token) bool {
	delIdx := findTopLevelDeleteStart(tokens)
	if delIdx < 0 {
		return false
	}
	whereClause := extractDeleteWhereClause(tokens[delIdx:])
	whereClause = unwrapOuterParens(whereClause)
	if len(whereClause) == 0 || hasTopLevelWord(whereClause, "or") {
		return false
	}
	for _, conjunct := range splitTopLevelWord(whereClause, "and") {
		if isEntityKeyEqualityConjunct(unwrapOuterParens(conjunct)) {
			return true
		}
	}
	return false
}

func findTopLevelDeleteStart(tokens []sqllex.Token) int {
	for idx := range computeStmtStarts(tokens, true) {
		if sqllex.IsWord(tokens, idx, sqlKwDelete) {
			return idx
		}
	}
	return -1
}

func extractDeleteWhereClause(delTokens []sqllex.Token) []sqllex.Token {
	depth := 0
	whereStart := -1
	for i := range delTokens {
		switch delTokens[i].Text {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if whereStart < 0 && sqllex.IsWord(delTokens, i, "where") {
			whereStart = i + 1
			continue
		}
		if whereStart >= 0 && sqllex.IsWord(delTokens, i, "returning") {
			return delTokens[whereStart:i]
		}
	}
	if whereStart < 0 {
		return nil
	}
	return delTokens[whereStart:]
}

func unwrapOuterParens(tokens []sqllex.Token) []sqllex.Token {
	for len(tokens) >= 2 && tokens[0].Text == "(" && sqllex.FindMatchingParen(tokens, 0) == len(tokens)-1 {
		tokens = tokens[1 : len(tokens)-1]
	}
	return tokens
}

func hasTopLevelWord(tokens []sqllex.Token, wordLower string) bool {
	depth := 0
	for i := range tokens {
		switch tokens[i].Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && sqllex.IsWord(tokens, i, wordLower) {
				return true
			}
		}
	}
	return false
}

func splitTopLevelWord(tokens []sqllex.Token, wordLower string) [][]sqllex.Token {
	var parts [][]sqllex.Token
	depth := 0
	start := 0
	for i := range tokens {
		switch tokens[i].Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && sqllex.IsWord(tokens, i, wordLower) {
				if i > start {
					parts = append(parts, tokens[start:i])
				}
				start = i + 1
			}
		}
	}
	if start < len(tokens) {
		parts = append(parts, tokens[start:])
	}
	return parts
}

func isEntityKeyEqualityConjunct(conjunct []sqllex.Token) bool {
	eqIdx := findTopLevelEquals(conjunct)
	if eqIdx <= 0 || eqIdx >= len(conjunct)-1 {
		return false
	}
	lhs := conjunct[:eqIdx]
	rhs := conjunct[eqIdx+1:]
	return (isEntityKeyColExpr(lhs) && isScalarParamOrLiteralExpr(rhs)) ||
		(isEntityKeyColExpr(rhs) && isScalarParamOrLiteralExpr(lhs))
}

func findTopLevelEquals(tokens []sqllex.Token) int {
	depth := 0
	for i := range tokens {
		switch tokens[i].Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case "=":
			if depth == 0 && tokens[i].Kind == sqllex.KindPunct {
				return i
			}
		}
	}
	return -1
}

func isEntityKeyColExpr(expr []sqllex.Token) bool {
	expr = unwrapOuterParens(expr)
	var col string
	switch {
	case len(expr) == 1 && expr[0].IsIdent():
		col = strings.ToLower(expr[0].Text)
	case len(expr) == 3 && expr[0].IsIdent() && expr[1].Text == "." && expr[2].IsIdent():
		col = strings.ToLower(expr[2].Text)
	default:
		return false
	}
	switch col {
	case "id", "ctid", "key", "code", "slug", "handle", "email", "email_normalized":
		return true
	}
	return strings.HasSuffix(col, "_id") ||
		strings.HasSuffix(col, "_key") ||
		strings.HasSuffix(col, "_sha256") ||
		strings.HasSuffix(col, "_hmac")
}

func isScalarParamOrLiteralExpr(expr []sqllex.Token) bool {
	expr = unwrapOuterParens(expr)
	if len(expr) == 0 {
		return false
	}
	end := stripTrailingTypeCasts(expr)
	base := unwrapOuterParens(expr[:end])
	if len(base) == 1 {
		tok := base[0]
		if tok.Kind == sqllex.KindString || tok.Kind == sqllex.KindNumber {
			return true
		}
		return tok.Kind == sqllex.KindPunct && len(tok.Text) >= 2 && tok.Text[0] == '$'
	}
	return isSQLCParamExpr(base)
}

func stripTrailingTypeCasts(expr []sqllex.Token) int {
	end := len(expr)
	for end >= 3 {
		castIdx := end - 2
		if expr[castIdx].Text == "[" && end >= 5 {
			castIdx -= 2
		}
		if castIdx > 0 && expr[castIdx].Text == "::" {
			end = castIdx
			continue
		}
		break
	}
	return end
}

func isSQLCParamExpr(tokens []sqllex.Token) bool {
	return len(tokens) >= 6 &&
		sqllex.IsWord(tokens, 0, "sqlc") &&
		tokens[1].Text == "." &&
		(sqllex.IsWord(tokens, 2, "arg") || sqllex.IsWord(tokens, 2, "narg")) &&
		tokens[3].Text == "(" &&
		sqllex.FindMatchingParen(tokens, 3) == len(tokens)-1
}

func hasBoundedDeleteLimit(tokens []sqllex.Token) bool {
	return hasBoundedDeleteLimitWithCTEs(tokens, nil)
}

func hasBoundedDeleteLimitWithCTEs(tokens []sqllex.Token, outerBounded map[string]bool) bool {
	boundedCTEs := make(map[string]bool, len(outerBounded))
	maps.Copy(boundedCTEs, outerBounded)

	ctes, _ := parseWithClauseCTEs(tokens, 0)
	foundCTEDelete := false
	allCTEDeletesBounded := true
	for _, cte := range ctes {
		if isDeleteQuery(cte.body) {
			foundCTEDelete = true
			if hasBoundedDeleteLimitWithCTEs(cte.body, boundedCTEs) {
				boundedCTEs[cte.name] = true
			} else {
				allCTEDeletesBounded = false
			}
			continue
		}
		if hasTopLevelBound(cte.body) || subquerySelectsFromBoundedCTE(cte.body, boundedCTEs) {
			boundedCTEs[cte.name] = true
		}
	}

	delIdx := findTopLevelDeleteStart(tokens)
	if delIdx < 0 {
		return foundCTEDelete && allCTEDeletesBounded
	}
	if foundCTEDelete && !allCTEDeletesBounded {
		return false
	}
	return isDeleteStmtBounded(tokens[delIdx:], boundedCTEs)
}

func isDeleteStmtBounded(delTokens []sqllex.Token, boundedCTEs map[string]bool) bool {
	if hasBoundedUsingClause(delTokens, boundedCTEs) {
		return true
	}
	whereClause := unwrapOuterParens(extractDeleteWhereClause(delTokens))
	if len(whereClause) == 0 || hasTopLevelWord(whereClause, "or") {
		return false
	}
	return hasBoundedInOrAnySubquery(whereClause, boundedCTEs)
}

func hasBoundedUsingClause(delTokens []sqllex.Token, boundedCTEs map[string]bool) bool {
	usingTokens := extractDeleteUsingClause(delTokens)
	if len(usingTokens) == 0 {
		return false
	}
	depth := 0
	expectRel := true
	for i := 0; i < len(usingTokens); i++ {
		if depth == 0 && expectRel {
			if matched, nextIdx := matchBoundedUsingItem(usingTokens, i, boundedCTEs); matched {
				return true
			} else if nextIdx > i {
				i = nextIdx - 1
				expectRel = false
				continue
			}
		}
		switch usingTokens[i].Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				expectRel = true
			}
		default:
			if depth == 0 && sqllex.IsWord(usingTokens, i, "join") {
				expectRel = true
			}
		}
	}
	return false
}

func extractDeleteUsingClause(delTokens []sqllex.Token) []sqllex.Token {
	depth := 0
	usingStart := -1
	for i := range delTokens {
		switch delTokens[i].Text {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if sqllex.IsWord(delTokens, i, "where") || sqllex.IsWord(delTokens, i, "returning") {
			if usingStart >= 0 {
				return delTokens[usingStart:i]
			}
			return nil
		}
		if usingStart < 0 && sqllex.IsWord(delTokens, i, sqlKwUsing) {
			usingStart = i + 1
		}
	}
	if usingStart < 0 {
		return nil
	}
	return delTokens[usingStart:]
}

func matchBoundedUsingItem(usingTokens []sqllex.Token, i int, boundedCTEs map[string]bool) (bool, int) {
	for i < len(usingTokens) && (sqllex.IsWord(usingTokens, i, "lateral") || sqllex.IsWord(usingTokens, i, "only")) {
		i++
	}
	if i >= len(usingTokens) {
		return false, i
	}
	if usingTokens[i].Text == "(" {
		closeIdx := sqllex.FindMatchingParen(usingTokens, i)
		if closeIdx > i {
			inner := usingTokens[i+1 : closeIdx]
			return hasTopLevelBound(inner) || subquerySelectsFromBoundedCTE(inner, boundedCTEs), closeIdx + 1
		}
		return false, i + 1
	}
	ref, nextIdx, ok := sqllex.ReadTableRef(usingTokens, i)
	if !ok {
		return false, i
	}
	return ref.Schema == "" && boundedCTEs[ref.Table], nextIdx
}

func hasBoundedInOrAnySubquery(whereTokens []sqllex.Token, boundedCTEs map[string]bool) bool {
	for _, conjunct := range splitTopLevelWord(whereTokens, "and") {
		if conjunctHasBoundedSubquery(unwrapOuterParens(conjunct), boundedCTEs) {
			return true
		}
	}
	return false
}

func conjunctHasBoundedSubquery(conjunct []sqllex.Token, boundedCTEs map[string]bool) bool {
	depth := 0
	for i := range conjunct {
		if conjunct[i].Text == "(" {
			if depth == 0 && isBoundedMembershipOp(conjunct, i) {
				closeIdx := sqllex.FindMatchingParen(conjunct, i)
				if closeIdx > i && checkInOrAnyBodyBounded(conjunct[i+1:closeIdx], boundedCTEs) {
					return true
				}
			}
			depth++
		} else if conjunct[i].Text == ")" && depth > 0 {
			depth--
		}
	}
	return false
}

func isBoundedMembershipOp(conjunct []sqllex.Token, openParenIdx int) bool {
	if openParenIdx <= 0 {
		return false
	}
	if sqllex.IsWord(conjunct, openParenIdx-1, "in") {
		return openParenIdx < 2 || !sqllex.IsWord(conjunct, openParenIdx-2, "not")
	}
	return sqllex.IsWord(conjunct, openParenIdx-1, "any") &&
		openParenIdx >= 2 &&
		conjunct[openParenIdx-2].Kind == sqllex.KindPunct &&
		conjunct[openParenIdx-2].Text == "="
}

func checkInOrAnyBodyBounded(body []sqllex.Token, boundedCTEs map[string]bool) bool {
	if hasTopLevelBound(body) || subquerySelectsFromBoundedCTE(body, boundedCTEs) {
		return true
	}
	if sqllex.IsWord(body, 0, "array") && len(body) >= 3 && body[1].Text == "(" {
		closeIdx := sqllex.FindMatchingParen(body, 1)
		if closeIdx > 1 {
			inner := body[2:closeIdx]
			return hasTopLevelBound(inner) || subquerySelectsFromBoundedCTE(inner, boundedCTEs)
		}
	}
	return false
}

func subquerySelectsFromBoundedCTE(subq []sqllex.Token, boundedCTEs map[string]bool) bool {
	subq = unwrapOuterParens(subq)
	if len(subq) == 0 {
		return false
	}
	localBounded := boundedCTEs
	if sqllex.IsWord(subq, 0, sqlKwWith) {
		localBounded = make(map[string]bool, len(boundedCTEs))
		maps.Copy(localBounded, boundedCTEs)
		ctes, afterWith := parseWithClauseCTEs(subq, 0)
		for _, cte := range ctes {
			if hasTopLevelBound(cte.body) || subquerySelectsFromBoundedCTE(cte.body, localBounded) {
				localBounded[cte.name] = true
			}
		}
		subq = subq[afterWith:]
	}
	if len(localBounded) == 0 || len(subq) == 0 || hasTopLevelWord(subq, "union") {
		return false
	}
	if sqllex.IsWord(subq, 0, "table") {
		ref, _, ok := sqllex.ReadTableRef(subq, 1)
		return ok && ref.Schema == "" && localBounded[ref.Table]
	}
	if !sqllex.IsWord(subq, 0, sqlKwSelect) {
		return false
	}
	return selectFromClauseIsBoundedCTE(subq, localBounded)
}

func selectFromClauseIsBoundedCTE(selTokens []sqllex.Token, boundedCTEs map[string]bool) bool {
	fromTokens := extractSelectFromClause(selTokens)
	if len(fromTokens) == 0 || hasUnboundedFromCombiner(fromTokens) {
		return false
	}
	pos := 0
	for pos < len(fromTokens) && (sqllex.IsWord(fromTokens, pos, "only") || sqllex.IsWord(fromTokens, pos, "lateral")) {
		pos++
	}
	ref, _, ok := sqllex.ReadTableRef(fromTokens, pos)
	return ok && ref.Schema == "" && boundedCTEs[ref.Table]
}

func extractSelectFromClause(selTokens []sqllex.Token) []sqllex.Token {
	depth := 0
	fromStart := -1
	for i := range selTokens {
		switch selTokens[i].Text {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if fromStart < 0 {
			if sqllex.IsWord(selTokens, i, sqlKwFrom) && (i == 0 || !sqllex.IsWord(selTokens, i-1, "distinct")) {
				fromStart = i + 1
			}
			continue
		}
		if isSelectClauseTerminator(selTokens, i) {
			return selTokens[fromStart:i]
		}
	}
	if fromStart < 0 {
		return nil
	}
	return selTokens[fromStart:]
}

func isSelectClauseTerminator(tokens []sqllex.Token, i int) bool {
	if tokens[i].Kind != sqllex.KindWord {
		return false
	}
	switch strings.ToLower(tokens[i].Text) {
	case "where", "group", "having", "window", "order", "limit", "fetch", "for", "union", "intersect", "except":
		return true
	default:
		return false
	}
}

func hasUnboundedFromCombiner(fromTokens []sqllex.Token) bool {
	depth := 0
	for i := range fromTokens {
		switch fromTokens[i].Text {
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
		default:
			if depth == 0 && (sqllex.IsWord(fromTokens, i, "cross") || sqllex.IsWord(fromTokens, i, "right") || sqllex.IsWord(fromTokens, i, "full")) {
				return true
			}
		}
	}
	return false
}

func hasTopLevelBound(subquery []sqllex.Token) bool {
	depth := 0
	for i := range subquery {
		switch subquery[i].Text {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if sqllex.IsWord(subquery, i, "limit") &&
			i+1 < len(subquery) &&
			!sqllex.IsWord(subquery, i+1, "all") &&
			!sqllex.IsWord(subquery, i+1, "null") {
			return true
		}
		if sqllex.IsWord(subquery, i, "fetch") &&
			(sqllex.IsWord(subquery, i+1, "first") || sqllex.IsWord(subquery, i+1, "next")) {
			return true
		}
	}
	return false
}
