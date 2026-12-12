package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const (
	checkCodeRLSInitPlan             = "check_rls_initplan"
	allowBareCurrentSettingDirective = "migrationlint:allow-bare-current-setting"
)

var rlsRawLexOpts = sqllex.Options{DollarMode: sqllex.DollarQuoteToken, RedactStringLiteral: false}

func checkMigrationRLSInitPlan(upSQL, displayPath string) []Violation {
	return checkRLSInitPlanBlocks(upSQL, displayPath, false, false)
}

func checkRLSInitPlanBlocks(sqlText, displayPath string, inheritedAllow, dynamic bool) []Violation {
	var violations []Violation
	for _, block := range splitSQLStatementBlocks(sqlText) {
		comments, subSQL := peelPLpgSQLControlPrefix(block)
		if subSQL == "" {
			continue
		}
		allowBare := inheritedAllow || hasWhitelistDirective(comments, allowBareCurrentSettingDirective)
		tokens := sqllex.Tokenize(subSQL, rlsRawLexOpts)
		if len(tokens) == 0 {
			continue
		}
		violations = append(violations, checkRLSInitPlanStmt(tokens, displayPath, allowBare, dynamic)...)
	}
	return violations
}

func checkRLSInitPlanStmt(tokens []sqllex.Token, displayPath string, allowBare, dynamic bool) []Violation {
	switch {
	case (sqllex.IsWord(tokens, 0, "create") || sqllex.IsWord(tokens, 0, "alter")) && sqllex.IsWord(tokens, 1, "policy"):
		if allowBare {
			return nil
		}
		return checkPolicyStmtInitPlan(tokens, displayPath, dynamic)
	case sqllex.IsWord(tokens, 0, "execute"):
		return checkDynamicExecutePolicy(tokens, displayPath, allowBare)
	case sqllex.IsWord(tokens, 0, "do"):
		return checkDoBlockRLSInitPlan(tokens, displayPath, allowBare)
	case sqllex.IsWord(tokens, 0, "create"):
		return checkFunctionDollarBodiesRLSInitPlan(tokens, displayPath, allowBare)
	default:
		return nil
	}
}

func checkDoBlockRLSInitPlan(tokens []sqllex.Token, displayPath string, allowBare bool) []Violation {
	var violations []Violation
	for _, tok := range tokens[1:] {
		if tok.Kind == sqllex.KindDollarString || tok.Kind == sqllex.KindString {
			violations = append(violations, checkRLSInitPlanBlocks(tok.Text, displayPath, allowBare, false)...)
		}
	}
	return violations
}

func checkFunctionDollarBodiesRLSInitPlan(tokens []sqllex.Token, displayPath string, allowBare bool) []Violation {
	var violations []Violation
	for _, tok := range tokens[1:] {
		if tok.Kind == sqllex.KindDollarString {
			violations = append(violations, checkRLSInitPlanBlocks(tok.Text, displayPath, allowBare, false)...)
		}
	}
	return violations
}

func checkDynamicExecutePolicy(tokens []sqllex.Token, displayPath string, allowBare bool) []Violation {
	dynSQL, ok := extractExecutePolicySQL(tokens)
	if !ok {
		return nil
	}
	return checkRLSInitPlanBlocks(dynSQL, displayPath, allowBare, true)
}

func extractExecutePolicySQL(tokens []sqllex.Token) (string, bool) {
	k := skipOptionalPGCatalogPrefix(tokens, 1)
	if sqllex.IsWord(tokens, k, "format") && k+1 < len(tokens) && tokens[k+1].Text == "(" {
		return extractFormatTemplateSQL(tokens, k+1)
	}
	exprEnd := findExecuteExprEnd(tokens, k)
	return extractConcatenatedSQL(tokens[k:exprEnd])
}

func skipOptionalPGCatalogPrefix(tokens []sqllex.Token, k int) int {
	if sqllex.IsWord(tokens, k, "pg_catalog") && k+1 < len(tokens) && tokens[k+1].Text == "." {
		return k + 2
	}
	return k
}

func extractFormatTemplateSQL(tokens []sqllex.Token, openParenIdx int) (string, bool) {
	closeIdx := sqllex.FindMatchingParen(tokens, openParenIdx)
	if closeIdx <= openParenIdx {
		return "", false
	}
	args := sqllex.SplitTopLevelComma(tokens[openParenIdx+1 : closeIdx])
	if len(args) == 0 {
		return "", false
	}
	return extractConcatenatedSQL(args[0])
}

func findExecuteExprEnd(tokens []sqllex.Token, start int) int {
	depth := 0
	for i := start; i < len(tokens); i++ {
		switch tokens[i].Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && (sqllex.IsWord(tokens, i, sqlKwInto) || sqllex.IsWord(tokens, i, sqlKwUsing)) {
				return i
			}
		}
	}
	return len(tokens)
}

func extractConcatenatedSQL(expr []sqllex.Token) (string, bool) {
	parts := splitTopLevelConcat(expr)
	var sb strings.Builder
	hasLiteral := false
	for _, part := range parts {
		if lit, ok := singleSQLStringPart(part); ok {
			sb.WriteString(lit)
			hasLiteral = true
		} else if len(part) > 0 {
			sb.WriteString(" _dyn_expr_ ")
		}
	}
	return sb.String(), hasLiteral
}

func splitTopLevelConcat(expr []sqllex.Token) [][]sqllex.Token {
	var parts [][]sqllex.Token
	depth := 0
	start := 0
	for i, tok := range expr {
		switch tok.Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case "||":
			if depth == 0 && tok.Kind == sqllex.KindPunct {
				parts = append(parts, expr[start:i])
				start = i + 1
			}
		}
	}
	if start < len(expr) {
		parts = append(parts, expr[start:])
	}
	return parts
}

func singleSQLStringPart(part []sqllex.Token) (string, bool) {
	if len(part) == 1 && (part[0].Kind == sqllex.KindString || part[0].Kind == sqllex.KindDollarString) {
		return part[0].Text, true
	}
	return "", false
}

func checkPolicyStmtInitPlan(stmt []sqllex.Token, displayPath string, dynamic bool) []Violation {
	policyName := formatPolicyLabel(stmt)
	var violations []Violation
	for i := 2; i < len(stmt); i++ {
		if stmt[i].Text == "(" {
			if closeIdx := sqllex.FindMatchingParen(stmt, i); closeIdx > i {
				i = closeIdx
			}
			continue
		}
		if sqllex.IsWord(stmt, i, sqlKwUsing) && i+1 < len(stmt) && stmt[i+1].Text == "(" {
			closeIdx := sqllex.FindMatchingParen(stmt, i+1)
			if closeIdx > i+1 {
				violations = append(violations, checkPolicyExprInitPlan(stmt[i+2:closeIdx], policyName, "USING", displayPath, dynamic)...)
				i = closeIdx
			}
			continue
		}
		if sqllex.IsWord(stmt, i, sqlKwWith) && sqllex.IsWord(stmt, i+1, "check") && i+2 < len(stmt) && stmt[i+2].Text == "(" {
			closeIdx := sqllex.FindMatchingParen(stmt, i+2)
			if closeIdx > i+2 {
				violations = append(violations, checkPolicyExprInitPlan(stmt[i+3:closeIdx], policyName, "WITH CHECK", displayPath, dynamic)...)
				i = closeIdx
			}
		}
	}
	return violations
}

func formatPolicyLabel(stmt []sqllex.Token) string {
	if len(stmt) < 3 {
		return "<unnamed>"
	}
	if stmt[2].Text == "%" && len(stmt) >= 4 && stmt[3].Kind == sqllex.KindWord {
		return "%" + stmt[3].Text
	}
	return stmt[2].Text
}

func checkPolicyExprInitPlan(expr []sqllex.Token, policyName, clause, displayPath string, dynamic bool) []Violation {
	var violations []Violation
	for i := range expr {
		if !sqllex.IsWord(expr, i, "current_setting") || i+1 >= len(expr) || expr[i+1].Text != "(" {
			continue
		}
		if isWrappedInScalarSelectInitPlan(expr, i) {
			continue
		}
		scope := "policy"
		if dynamic {
			scope = "dynamic policy"
		}
		violations = append(violations, Violation{
			Check: checkCodeRLSInitPlan,
			File:  displayPath,
			Message: fmt.Sprintf(
				"%s %q %s clause calls current_setting(...) outside a scalar (SELECT ...) InitPlan subquery (wrap in (SELECT ...) or annotate with \"-- %s <reason>\")",
				scope, policyName, clause, allowBareCurrentSettingDirective,
			),
		})
	}
	return violations
}

func isWrappedInScalarSelectInitPlan(expr []sqllex.Token, callIdx int) bool {
	var openStack []int
	for i := range callIdx {
		switch expr[i].Text {
		case "(":
			openStack = append(openStack, i)
		case ")":
			if len(openStack) > 0 {
				openStack = openStack[:len(openStack)-1]
			}
		}
	}
	for _, openIdx := range slices.Backward(openStack) {
		if !sqllex.IsWord(expr, openIdx+1, sqlKwSelect) {
			continue
		}
		if openIdx > 0 && sqllex.IsWord(expr, openIdx-1, "exists") {
			return false
		}
		closeIdx := sqllex.FindMatchingParen(expr, openIdx)
		if closeIdx <= openIdx {
			return false
		}
		return !hasTopLevelFromClause(expr[openIdx+1 : closeIdx])
	}
	return false
}

func hasTopLevelFromClause(subquery []sqllex.Token) bool {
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
		if sqllex.IsWord(subquery, i, sqlKwFrom) && (i == 0 || !sqllex.IsWord(subquery, i-1, "distinct")) {
			return true
		}
	}
	return false
}

func peelPLpgSQLControlPrefix(block sqlStatementBlock) ([]string, string) {
	comments := slices.Clone(block.headerComments)
	s := block.rawSQL
	i := 0
	for i < len(s) {
		var leading []string
		leading, i = scanLeadingHeader(s, i)
		if len(leading) > 0 {
			comments = append(comments, leading...)
		}
		if i >= len(s) {
			return comments, ""
		}
		word, _ := readLeadingASCIIWord(s, i)
		if isRLSInspectableStmtStart(word) {
			return comments, s[i:]
		}
		nextIdx, found := advancePastControlKeyword(s, i)
		if !found {
			return comments, s[i:]
		}
		i = nextIdx
	}
	return comments, ""
}

func isRLSInspectableStmtStart(word string) bool {
	switch strings.ToLower(word) {
	case "create", "alter", "execute", "do":
		return true
	default:
		return false
	}
}

func advancePastControlKeyword(s string, i int) (int, bool) {
	n := len(s)
	depth := 0
	for i < n {
		c := s[i]
		if next, skipped := skipNonCodeSpan(s, i); skipped {
			i = next
			continue
		}
		switch c {
		case '(':
			depth++
			i++
		case ')':
			if depth > 0 {
				depth--
			}
			i++
		default:
			if depth == 0 && isASCIIWordStart(c) {
				word, end := readLeadingASCIIWord(s, i)
				if isPLpgSQLBlockBoundaryWord(word) {
					return end, true
				}
				i = end
				continue
			}
			i++
		}
	}
	return n, false
}

func skipNonCodeSpan(s string, i int) (int, bool) {
	n := len(s)
	switch s[i] {
	case '\'':
		return sqllex.SkipSingleQuoted(s, i), true
	case '"':
		return sqllex.SkipDoubleQuoted(s, i), true
	case '-':
		if i+1 < n && s[i+1] == '-' {
			return sqllex.SkipLineComment(s, i), true
		}
	case '/':
		if i+1 < n && s[i+1] == '*' {
			return sqllex.SkipBlockComment(s, i), true
		}
	case '$':
		if next, ok := sqllex.SkipDollarQuoted(s, i); ok {
			return next, true
		}
	}
	return i, false
}

func isPLpgSQLBlockBoundaryWord(word string) bool {
	switch strings.ToLower(word) {
	case "begin", "then", "else", "loop":
		return true
	default:
		return false
	}
}

func readLeadingASCIIWord(s string, i int) (string, int) {
	if i >= len(s) || !isASCIIWordStart(s[i]) {
		return "", i
	}
	j := i + 1
	for j < len(s) && isASCIIWordContinue(s[j]) {
		j++
	}
	return s[i:j], j
}

func isASCIIWordStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isASCIIWordContinue(c byte) bool {
	return isASCIIWordStart(c) || (c >= '0' && c <= '9')
}
