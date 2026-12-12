package main

import (
	"errors"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

// Interpret the subset of PL/pgSQL that migrations use to apply grants and policies.
func (c *SchemaCatalog) applyDoBlock(stmt []sqllex.Token, sourceName string) error {
	var body string
	for _, tok := range stmt {
		if tok.Kind == sqllex.KindDollarString || tok.Kind == sqllex.KindString {
			body = tok.Text
			break
		}
	}
	if body == "" {
		return nil
	}

	toks := sqllex.Tokenize(body, sqllex.Options{})
	beginIdx := -1
	for i := range toks {
		if sqllex.IsWord(toks, i, "begin") {
			beginIdx = i + 1
			break
		}
	}
	if beginIdx < 0 {
		return nil
	}

	endIdx := len(toks)
	for i := len(toks) - 1; i >= beginIdx; i-- {
		if sqllex.IsWord(toks, i, "end") {
			endIdx = i
			break
		}
	}
	if endIdx <= beginIdx {
		return nil
	}

	env := make(map[string]string)
	_, err := c.execPLpgSQLBlock(toks[beginIdx:endIdx], 0, env, true, sourceName)
	return err
}

// execPLpgSQLBlock walks PL/pgSQL statements inside DO blocks until block terminators (END IF, ELSIF, ELSE, END LOOP).
func (c *SchemaCatalog) execPLpgSQLBlock(
	toks []sqllex.Token,
	pos int,
	env map[string]string,
	active bool,
	sourceName string,
) (int, error) {
	n := len(toks)
	for pos < n {
		if toks[pos].Text == ";" {
			pos++
			continue
		}
		if isPLpgSQLBlockTerminator(toks, pos) {
			return pos, nil
		}
		if handled, nextPos, err := c.dispatchPLpgSQLControlStmt(toks, pos, env, active, sourceName); handled {
			if err != nil {
				return nextPos, err
			}
			pos = nextPos
			continue
		}
		semiIdx := findSemicolonOrEnd(toks, pos)
		stmt := toks[pos:semiIdx]
		if active && len(stmt) > 0 {
			if err := c.execPLpgSQLStatement(stmt, env, sourceName); err != nil {
				return semiIdx, err
			}
		}
		pos = semiIdx + 1
	}
	return pos, nil
}

func isPLpgSQLBlockTerminator(toks []sqllex.Token, pos int) bool {
	if sqllex.IsWord(toks, pos, "elsif") || sqllex.IsWord(toks, pos, "else") {
		return true
	}
	return sqllex.IsWord(toks, pos, "end") && (sqllex.IsWord(toks, pos+1, "if") || sqllex.IsWord(toks, pos+1, "loop"))
}

func (c *SchemaCatalog) dispatchPLpgSQLControlStmt(
	toks []sqllex.Token,
	pos int,
	env map[string]string,
	active bool,
	sourceName string,
) (bool, int, error) {
	n := len(toks)
	switch {
	case sqllex.IsWord(toks, pos, "if"):
		nextPos, err := c.execPLpgSQLIf(toks, pos, env, active, sourceName)
		return true, nextPos, err
	case sqllex.IsWord(toks, pos, "for") && pos+2 < n && toks[pos+1].IsIdent() && sqllex.IsWord(toks, pos+2, "in"):
		nextPos, err := c.execPLpgSQLForLoop(toks, pos, env, active, sourceName)
		return true, nextPos, err
	case sqllex.IsWord(toks, pos, "foreach") && pos+2 < n && toks[pos+1].IsIdent() && sqllex.IsWord(toks, pos+2, "in"):
		nextPos, err := c.execPLpgSQLForeachLoop(toks, pos, env, active, sourceName)
		return true, nextPos, err
	default:
		return false, pos, nil
	}
}

func findSemicolonOrEnd(toks []sqllex.Token, pos int) int {
	for pos < len(toks) && toks[pos].Text != ";" {
		pos++
	}
	return pos
}

func (c *SchemaCatalog) execPLpgSQLIf(
	toks []sqllex.Token,
	pos int,
	env map[string]string,
	parentActive bool,
	sourceName string,
) (int, error) {
	n := len(toks)
	branchTaken := false

	for pos < n && (sqllex.IsWord(toks, pos, "if") || sqllex.IsWord(toks, pos, "elsif")) {
		pos++ // consume IF or ELSIF
		thenIdx := findTopLevelWord(toks, pos, "then")
		if thenIdx < 0 {
			return n, errors.New("unterminated IF condition in DO block")
		}
		cond := evalPLpgSQLCondition(toks[pos:thenIdx], env)
		runBranch := parentActive && !branchTaken && cond
		if cond {
			branchTaken = true
		}
		nextPos, err := c.execPLpgSQLBlock(toks, thenIdx+1, env, runBranch, sourceName)
		if err != nil {
			return nextPos, err
		}
		pos = nextPos
	}

	if sqllex.IsWord(toks, pos, "else") {
		runElse := parentActive && !branchTaken
		nextPos, err := c.execPLpgSQLBlock(toks, pos+1, env, runElse, sourceName)
		if err != nil {
			return nextPos, err
		}
		pos = nextPos
	}

	if sqllex.IsWord(toks, pos, "end") && sqllex.IsWord(toks, pos+1, "if") {
		return consumeOptionalSemicolon(toks, pos+2), nil
	}
	return pos, nil
}

func consumeOptionalSemicolon(toks []sqllex.Token, pos int) int {
	if pos < len(toks) && toks[pos].Text == ";" {
		return pos + 1
	}
	return pos
}

func (c *SchemaCatalog) execPLpgSQLForLoop(
	toks []sqllex.Token,
	pos int,
	env map[string]string,
	parentActive bool,
	sourceName string,
) (int, error) {
	varName := strings.ToLower(toks[pos+1].Text)
	loopIdx := findTopLevelWord(toks, pos+3, "loop")
	if loopIdx < 0 {
		return len(toks), errors.New("unterminated FOR ... LOOP in DO block")
	}

	values := extractStringLiteralsInClause(toks[pos+3 : loopIdx])
	bodyStart := loopIdx + 1

	if !parentActive || len(values) == 0 {
		endPos, err := c.execPLpgSQLBlock(toks, bodyStart, env, false, sourceName)
		if err != nil {
			return endPos, err
		}
		return consumeEndLoop(toks, endPos), nil
	}

	var endPos int
	prevVal, hadPrev := env[varName]
	for _, val := range values {
		env[varName] = val
		var err error
		endPos, err = c.execPLpgSQLBlock(toks, bodyStart, env, true, sourceName)
		if err != nil {
			return endPos, err
		}
	}
	if hadPrev {
		env[varName] = prevVal
	} else {
		delete(env, varName)
	}
	return consumeEndLoop(toks, endPos), nil
}

func (c *SchemaCatalog) execPLpgSQLForeachLoop(
	toks []sqllex.Token,
	pos int,
	env map[string]string,
	parentActive bool,
	sourceName string,
) (int, error) {
	varName := strings.ToLower(toks[pos+1].Text)
	loopIdx := findTopLevelWord(toks, pos+3, "loop")
	if loopIdx < 0 {
		return len(toks), errors.New("unterminated FOREACH ... LOOP in DO block")
	}

	var values []string
	for _, tok := range toks[pos+3 : loopIdx] {
		if tok.Kind == sqllex.KindString {
			values = append(values, tok.Text)
		}
	}
	bodyStart := loopIdx + 1

	if !parentActive || len(values) == 0 {
		endPos, err := c.execPLpgSQLBlock(toks, bodyStart, env, false, sourceName)
		if err != nil {
			return endPos, err
		}
		return consumeEndLoop(toks, endPos), nil
	}

	var endPos int
	prevVal, hadPrev := env[varName]
	for _, val := range values {
		env[varName] = val
		var err error
		endPos, err = c.execPLpgSQLBlock(toks, bodyStart, env, true, sourceName)
		if err != nil {
			return endPos, err
		}
	}
	if hadPrev {
		env[varName] = prevVal
	} else {
		delete(env, varName)
	}
	return consumeEndLoop(toks, endPos), nil
}

func consumeEndLoop(toks []sqllex.Token, pos int) int {
	if sqllex.IsWord(toks, pos, "end") && sqllex.IsWord(toks, pos+1, "loop") {
		pos += 2
		if pos < len(toks) && toks[pos].Text == ";" {
			pos++
		}
	}
	return pos
}

func (c *SchemaCatalog) execPLpgSQLStatement(stmt []sqllex.Token, env map[string]string, sourceName string) error {
	if sqllex.IsWord(stmt, 0, "execute") {
		dynamicSQL := evalPLpgSQLExecute(stmt[1:], env)
		if dynamicSQL != "" {
			return c.applySQLBlock(dynamicSQL, sourceName)
		}
		return nil
	}
	return c.applyStatement(stmt, sourceName)
}

func evalPLpgSQLExecute(expr []sqllex.Token, env map[string]string) string {
	if len(expr) == 0 {
		return ""
	}
	// EXECUTE 'GRANT ...'
	if expr[0].Kind == sqllex.KindString {
		return expr[0].Text
	}
	// EXECUTE format('...', arg1, arg2, ...)
	if sqllex.IsWord(expr, 0, "format") && len(expr) >= 2 && expr[1].Text == "(" {
		closeIdx := sqllex.FindMatchingParen(expr, 1)
		if closeIdx < 0 {
			return ""
		}
		args := sqllex.SplitTopLevelComma(expr[2:closeIdx])
		if len(args) == 0 || len(args[0]) == 0 || args[0][0].Kind != sqllex.KindString {
			return ""
		}
		fmtStr := args[0][0].Text
		resolvedArgs := make([]string, 0, len(args)-1)
		for _, rawArg := range args[1:] {
			resolvedArgs = append(resolvedArgs, evalSimpleScalar(rawArg, env))
		}
		return expandPGFormat(fmtStr, resolvedArgs)
	}
	return ""
}

func evalSimpleScalar(tokens []sqllex.Token, env map[string]string) string {
	if len(tokens) == 0 {
		return ""
	}
	if tokens[0].Kind == sqllex.KindString {
		return tokens[0].Text
	}
	if tokens[0].IsIdent() {
		if val, ok := env[strings.ToLower(tokens[0].Text)]; ok {
			return val
		}
		return tokens[0].Text
	}
	return sqllex.FormatTokens(tokens)
}

func expandPGFormat(fmtStr string, args []string) string {
	var sb strings.Builder
	argIdx := 0
	for i := 0; i < len(fmtStr); i++ {
		if fmtStr[i] != '%' || i+1 >= len(fmtStr) {
			sb.WriteByte(fmtStr[i])
			continue
		}
		spec := fmtStr[i+1]
		i++
		switch spec {
		case '%':
			sb.WriteByte('%')
		case 'I', 's':
			if argIdx < len(args) {
				sb.WriteString(args[argIdx])
				argIdx++
			}
		case 'L':
			if argIdx < len(args) {
				sb.WriteByte('\'')
				sb.WriteString(strings.ReplaceAll(args[argIdx], "'", "''"))
				sb.WriteByte('\'')
				argIdx++
			}
		default:
			sb.WriteByte('%')
			sb.WriteByte(spec)
		}
	}
	return sb.String()
}

func evalPLpgSQLCondition(cond []sqllex.Token, env map[string]string) bool {
	if len(cond) == 0 || !cond[0].IsIdent() {
		return true
	}
	lhs, ok := env[strings.ToLower(cond[0].Text)]
	if !ok {
		return true
	}
	if len(cond) == 3 {
		rhs := evalSimpleScalar(cond[2:3], env)
		switch cond[1].Text {
		case "=":
			return lhs == rhs
		case "<>", "!=":
			return lhs != rhs
		}
	}
	if matched, handled := evalPLpgSQLInCondition(cond, lhs, env); handled {
		return matched
	}
	// Role-existence guards like EXISTS (SELECT 1 FROM pg_roles ...) always evaluate true for documentation.
	return true
}

func evalPLpgSQLInCondition(cond []sqllex.Token, lhs string, env map[string]string) (bool, bool) {
	negate := false
	inIdx := 1
	if sqllex.IsWord(cond, 1, "not") && sqllex.IsWord(cond, 2, "in") {
		negate = true
		inIdx = 2
	}
	if !sqllex.IsWord(cond, inIdx, "in") || inIdx+1 >= len(cond) || cond[inIdx+1].Text != "(" {
		return false, false
	}
	closeIdx := sqllex.FindMatchingParen(cond, inIdx+1)
	if closeIdx <= inIdx+1 {
		return false, false
	}
	matched := false
	for _, item := range sqllex.SplitTopLevelComma(cond[inIdx+2 : closeIdx]) {
		if evalSimpleScalar(item, env) == lhs {
			matched = true
			break
		}
	}
	if negate {
		return !matched, true
	}
	return matched, true
}

func extractStringLiteralsInClause(toks []sqllex.Token) []string {
	for i := range toks {
		if sqllex.IsWord(toks, i, "in") && i+1 < len(toks) && toks[i+1].Text == "(" {
			if closeIdx := sqllex.FindMatchingParen(toks, i+1); closeIdx > i+1 {
				var vals []string
				for _, t := range toks[i+2 : closeIdx] {
					if t.Kind == sqllex.KindString {
						vals = append(vals, t.Text)
					}
				}
				return vals
			}
		}
	}
	return nil
}

func findTopLevelWord(toks []sqllex.Token, start int, wantLower string) int {
	depth := 0
	for i := start; i < len(toks); i++ {
		switch toks[i].Text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && sqllex.IsWord(toks, i, wantLower) {
				return i
			}
		}
	}
	return -1
}
