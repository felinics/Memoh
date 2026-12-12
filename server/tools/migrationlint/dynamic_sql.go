package main

import (
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const (
	maxDynamicExpansions = 128
	dynamicExprFallback  = "_dyn_expr_"
)

type plpgsqlLoopFrame struct {
	varName string
	prev    []string
	hadPrev bool
}

type plpgsqlBlockState struct {
	env       map[string][]string
	loopStack []plpgsqlLoopFrame
	inDeclare bool
}

// extractDynamicExecuteSQL extracts expanded SQL strings from EXECUTE and EXECUTE format(...) statements
// inside DO blocks and CREATE FUNCTION/PROCEDURE dollar-quoted bodies.
func extractDynamicExecuteSQL(sqlText string) []string {
	tokens := sqllex.Tokenize(sqlText, rlsRawLexOpts)
	stmts := sqllex.SplitTokensOnSemicolon(tokens)

	var out []string
	for _, stmt := range stmts {
		switch {
		case sqllex.IsWord(stmt, 0, "do"):
			for _, tok := range stmt[1:] {
				if tok.Kind == sqllex.KindDollarString || tok.Kind == sqllex.KindString {
					out = append(out, extractDynamicSQLFromPLpgSQLBody(tok.Text)...)
				}
			}
		case sqllex.IsWord(stmt, 0, "create"):
			for _, tok := range stmt[1:] {
				if tok.Kind == sqllex.KindDollarString {
					out = append(out, extractDynamicSQLFromPLpgSQLBody(tok.Text)...)
				}
			}
		}
	}
	return out
}

func extractDynamicSQLFromPLpgSQLBody(body string) []string {
	toks := sqllex.Tokenize(body, rlsRawLexOpts)
	state := &plpgsqlBlockState{env: make(map[string][]string)}

	var out []string
	for pos := 0; pos < len(toks); {
		if toks[pos].Text == ";" {
			pos++
			continue
		}
		if nextPos, handled := state.handleControlHeader(toks, pos); handled {
			pos = nextPos
			continue
		}
		semiIdx := findPLpgSQLSemicolonOrEnd(toks, pos)
		stmt := toks[pos:semiIdx]
		pos = semiIdx + 1
		if len(stmt) == 0 {
			continue
		}
		switch {
		case state.inDeclare:
			state.recordDeclareBinding(stmt)
		case sqllex.IsWord(stmt, 0, "execute"):
			out = append(out, expandExecuteDynamicSQL(stmt, state.env)...)
		default:
			state.recordAssignmentBinding(stmt)
		}
	}
	return out
}

func (s *plpgsqlBlockState) handleControlHeader(toks []sqllex.Token, pos int) (int, bool) {
	if isForeach, ok := matchLoopHeaderStart(toks, pos); ok {
		return s.enterLoopHeader(toks, pos, isForeach), true
	}
	switch {
	case sqllex.IsWord(toks, pos, "declare"):
		s.inDeclare = true
		return pos + 1, true
	case sqllex.IsWord(toks, pos, "begin"):
		s.inDeclare = false
		return pos + 1, true
	case sqllex.IsWord(toks, pos, "else"), sqllex.IsWord(toks, pos, "exception"):
		return pos + 1, true
	case sqllex.IsWord(toks, pos, "if"), sqllex.IsWord(toks, pos, "elsif"), sqllex.IsWord(toks, pos, "when"):
		return advanceAfterTopLevelWord(toks, pos+1, "then"), true
	case sqllex.IsWord(toks, pos, "end") && sqllex.IsWord(toks, pos+1, "loop"):
		s.popLoopFrame()
		return findPLpgSQLSemicolonOrEnd(toks, pos) + 1, true
	case sqllex.IsWord(toks, pos, "end"):
		return findPLpgSQLSemicolonOrEnd(toks, pos) + 1, true
	default:
		return pos, false
	}
}

func matchLoopHeaderStart(toks []sqllex.Token, pos int) (bool, bool) {
	if pos+2 >= len(toks) || !toks[pos+1].IsIdent() || !sqllex.IsWord(toks, pos+2, "in") {
		return false, false
	}
	if sqllex.IsWord(toks, pos, "foreach") {
		return true, true
	}
	if sqllex.IsWord(toks, pos, "for") {
		return false, true
	}
	return false, false
}

func (s *plpgsqlBlockState) enterLoopHeader(toks []sqllex.Token, pos int, isForeach bool) int {
	varName := strings.ToLower(toks[pos+1].Text)
	loopIdx := findPLpgSQLTopLevelWord(toks, pos+3, "loop")
	if loopIdx < 0 {
		return len(toks)
	}
	var vals []string
	if isForeach {
		vals = extractForeachValues(toks[pos+3:loopIdx], s.env)
	} else {
		vals = extractForInValues(toks[pos+3 : loopIdx])
	}
	prev, hadPrev := s.env[varName]
	s.loopStack = append(s.loopStack, plpgsqlLoopFrame{
		varName: varName,
		prev:    prev,
		hadPrev: hadPrev,
	})
	if len(vals) > 0 {
		s.env[varName] = vals
	} else {
		delete(s.env, varName)
	}
	return loopIdx + 1
}

func (s *plpgsqlBlockState) popLoopFrame() {
	if len(s.loopStack) == 0 {
		return
	}
	frame := s.loopStack[len(s.loopStack)-1]
	s.loopStack = s.loopStack[:len(s.loopStack)-1]
	if frame.hadPrev {
		s.env[frame.varName] = frame.prev
	} else {
		delete(s.env, frame.varName)
	}
}

func (s *plpgsqlBlockState) recordDeclareBinding(stmt []sqllex.Token) {
	if len(stmt) < 3 || !stmt[0].IsIdent() {
		return
	}
	rhs, ok := findDeclareInitializerRHS(stmt)
	if !ok {
		return
	}
	s.setEnvBinding(strings.ToLower(stmt[0].Text), rhs)
}

func (s *plpgsqlBlockState) recordAssignmentBinding(stmt []sqllex.Token) {
	if len(stmt) < 3 || !stmt[0].IsIdent() {
		return
	}
	var rhs []sqllex.Token
	switch {
	case stmt[1].Text == ":" && stmt[2].Text == "=":
		rhs = stmt[3:]
	case stmt[1].Text == "=":
		rhs = stmt[2:]
	default:
		return
	}
	s.setEnvBinding(strings.ToLower(stmt[0].Text), rhs)
}

func (s *plpgsqlBlockState) setEnvBinding(varName string, rhs []sqllex.Token) {
	vals := evalBindingValues(rhs, s.env)
	if len(vals) > 0 {
		s.env[varName] = vals
	} else {
		delete(s.env, varName)
	}
}

func findDeclareInitializerRHS(stmt []sqllex.Token) ([]sqllex.Token, bool) {
	depth := 0
	for i := 1; i < len(stmt); i++ {
		switch stmt[i].Text {
		case "(", "[":
			depth++
			continue
		case ")", "]":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if stmt[i].Text == ":" && i+1 < len(stmt) && stmt[i+1].Text == "=" {
			return stmt[i+2:], true
		}
		if stmt[i].Text == "=" || sqllex.IsWord(stmt, i, "default") {
			return stmt[i+1:], true
		}
	}
	return nil, false
}

func evalBindingValues(rhs []sqllex.Token, env map[string][]string) []string {
	if len(rhs) == 0 {
		return nil
	}
	if sqllex.IsWord(rhs, 0, "array") && len(rhs) >= 3 && rhs[1].Text == "[" {
		return extractArrayLiteralStrings(rhs[2:], env)
	}
	cands, ok := evalExecuteExprCandidates(rhs, env)
	if !ok {
		return nil
	}
	return cands
}

func extractArrayLiteralStrings(tokens []sqllex.Token, env map[string][]string) []string {
	endIdx := findMatchingBracket(tokens)
	if endIdx < 0 {
		return nil
	}
	var out []string
	for _, item := range sqllex.SplitTopLevelComma(tokens[:endIdx]) {
		if cands, ok := evalExecuteExprCandidates(item, env); ok {
			out = append(out, cands...)
		}
	}
	return out
}

func findMatchingBracket(tokens []sqllex.Token) int {
	depth := 1
	for i, tok := range tokens {
		switch tok.Text {
		case "[":
			depth++
		case "]":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func extractForeachValues(clause []sqllex.Token, env map[string][]string) []string {
	var literals []string
	for _, tok := range clause {
		if tok.Kind == sqllex.KindString {
			literals = append(literals, tok.Text)
		}
	}
	if len(literals) > 0 {
		return literals
	}
	for i, tok := range slices.Backward(clause) {
		if !tok.IsIdent() || sqllex.IsWord(clause, i, "array") {
			continue
		}
		if vals, ok := env[strings.ToLower(tok.Text)]; ok {
			return slices.Clone(vals)
		}
		break
	}
	return nil
}

func extractForInValues(clause []sqllex.Token) []string {
	var vals []string
	for i := range clause {
		switch {
		case sqllex.IsWord(clause, i, "in") && i+1 < len(clause) && clause[i+1].Text == "(":
			if closeIdx := sqllex.FindMatchingParen(clause, i+1); closeIdx > i+1 {
				vals = append(vals, collectStringLiterals(clause[i+2:closeIdx])...)
			}
		case sqllex.IsWord(clause, i, "array") && i+1 < len(clause) && clause[i+1].Text == "[":
			if endRel := findMatchingBracket(clause[i+2:]); endRel > 0 {
				vals = append(vals, collectStringLiterals(clause[i+2:i+2+endRel])...)
			}
		case sqllex.IsWord(clause, i, "values") && i+1 < len(clause) && clause[i+1].Text == "(":
			vals = append(vals, collectValuesTupleStrings(clause[i+1:])...)
		}
	}
	return vals
}

func collectStringLiterals(tokens []sqllex.Token) []string {
	var out []string
	for _, tok := range tokens {
		if tok.Kind == sqllex.KindString {
			out = append(out, tok.Text)
		}
	}
	return out
}

func collectValuesTupleStrings(tokens []sqllex.Token) []string {
	var out []string
	for i := 0; i < len(tokens); {
		if tokens[i].Text != "(" {
			break
		}
		closeIdx := sqllex.FindMatchingParen(tokens, i)
		if closeIdx <= i {
			break
		}
		out = append(out, collectStringLiterals(tokens[i+1:closeIdx])...)
		i = closeIdx + 1
		if i < len(tokens) && tokens[i].Text == "," {
			i++
		}
	}
	return out
}

func expandExecuteDynamicSQL(tokens []sqllex.Token, env map[string][]string) []string {
	k := skipOptionalPGCatalogPrefix(tokens, 1)
	if sqllex.IsWord(tokens, k, "format") && k+1 < len(tokens) && tokens[k+1].Text == "(" {
		return expandExecuteFormatCall(tokens, k+1, env)
	}
	exprEnd := findExecuteExprEnd(tokens, k)
	cands, ok := evalExecuteExprCandidates(tokens[k:exprEnd], env)
	if !ok {
		return nil
	}
	return cands
}

func expandExecuteFormatCall(tokens []sqllex.Token, openParenIdx int, env map[string][]string) []string {
	closeIdx := sqllex.FindMatchingParen(tokens, openParenIdx)
	if closeIdx <= openParenIdx {
		return nil
	}
	args := sqllex.SplitTopLevelComma(tokens[openParenIdx+1 : closeIdx])
	if len(args) == 0 {
		return nil
	}
	templates, ok := evalExecuteExprCandidates(args[0], env)
	if !ok || len(templates) == 0 {
		return nil
	}
	argSets := make([][]string, 0, len(args)-1)
	for _, rawArg := range args[1:] {
		cands, resolved := evalExecuteExprCandidates(rawArg, env)
		if !resolved || len(cands) == 0 {
			cands = []string{dynamicExprFallback}
		}
		argSets = append(argSets, cands)
	}
	return expandPGFormatCombinations(templates, argSets)
}

func evalExecuteExprCandidates(expr []sqllex.Token, env map[string][]string) ([]string, bool) {
	parts := splitTopLevelConcat(expr)
	if len(parts) == 0 {
		return nil, false
	}
	partSets := make([][]string, 0, len(parts))
	resolvedAny := false
	for _, part := range parts {
		cands, ok := evalSingleConcatPart(part, env)
		if ok {
			resolvedAny = true
			partSets = append(partSets, cands)
		} else if len(part) > 0 {
			partSets = append(partSets, []string{" " + dynamicExprFallback + " "})
		}
	}
	if !resolvedAny {
		return nil, false
	}
	return combineStringParts(partSets), true
}

func evalSingleConcatPart(part []sqllex.Token, env map[string][]string) ([]string, bool) {
	if lit, ok := singleSQLStringPart(part); ok {
		return []string{lit}, true
	}
	if len(part) == 1 && part[0].IsIdent() {
		if vals, ok := env[strings.ToLower(part[0].Text)]; ok && len(vals) > 0 {
			return vals, true
		}
	}
	return nil, false
}

func combineStringParts(partSets [][]string) []string {
	tuples := enumerateCandidateTuples(partSets)
	out := make([]string, 0, len(tuples))
	for _, tuple := range tuples {
		out = append(out, strings.Join(tuple, ""))
	}
	return out
}

func expandPGFormatCombinations(templates []string, argSets [][]string) []string {
	allSets := make([][]string, 0, 1+len(argSets))
	allSets = append(allSets, templates)
	allSets = append(allSets, argSets...)
	tuples := enumerateCandidateTuples(allSets)

	out := make([]string, 0, len(tuples))
	for _, tuple := range tuples {
		out = append(out, expandPGFormat(tuple[0], tuple[1:]))
	}
	return out
}

func enumerateCandidateTuples(sets [][]string) [][]string {
	if len(sets) == 0 {
		return nil
	}
	if exceedsExpansionCap(sets) {
		return linearFallbackTuples(sets)
	}
	acc := [][]string{{}}
	for _, choices := range sets {
		next := make([][]string, 0, len(acc)*len(choices))
		for _, prefix := range acc {
			for _, choice := range choices {
				row := make([]string, len(prefix)+1)
				copy(row, prefix)
				row[len(prefix)] = choice
				next = append(next, row)
			}
		}
		acc = next
	}
	return acc
}

func exceedsExpansionCap(sets [][]string) bool {
	product := 1
	for _, choices := range sets {
		if len(choices) == 0 {
			return true
		}
		if product > maxDynamicExpansions/len(choices) {
			return true
		}
		product *= len(choices)
	}
	return false
}

func linearFallbackTuples(sets [][]string) [][]string {
	base := make([]string, len(sets))
	for i, choices := range sets {
		if len(choices) > 0 {
			base[i] = choices[0]
		}
	}
	out := [][]string{base}
	for i, choices := range sets {
		for _, choice := range choices[1:] {
			row := slices.Clone(base)
			row[i] = choice
			out = append(out, row)
		}
	}
	return out
}

func expandPGFormat(fmtStr string, args []string) string {
	var sb strings.Builder
	nextArg := 0
	for i := 0; i < len(fmtStr); i++ {
		if fmtStr[i] != '%' || i+1 >= len(fmtStr) {
			sb.WriteByte(fmtStr[i])
			continue
		}
		if fmtStr[i+1] == '%' {
			sb.WriteByte('%')
			i++
			continue
		}
		spec, posIdx, endIdx, ok := parsePGFormatSpec(fmtStr, i+1)
		if !ok {
			sb.WriteByte(fmtStr[i])
			continue
		}
		argIdx := nextArg
		if posIdx > 0 {
			argIdx = posIdx - 1
		} else {
			nextArg++
		}
		if argIdx >= 0 && argIdx < len(args) {
			writePGFormatArg(&sb, spec, args[argIdx])
		}
		i = endIdx
	}
	return sb.String()
}

func parsePGFormatSpec(s string, start int) (byte, int, int, bool) {
	j := scanASCIIDigits(s, start)
	posIdx := 0
	if j > start && j < len(s) && s[j] == '$' {
		posIdx = parseDecimalDigits(s[start:j])
		j++
	} else {
		j = start
	}
	if j < len(s) && s[j] == '-' {
		j++
	}
	j = scanASCIIDigits(s, j)
	if j >= len(s) {
		return 0, 0, start, false
	}
	switch s[j] {
	case 's', 'I', 'L':
		return s[j], posIdx, j, true
	default:
		return 0, 0, start, false
	}
}

func scanASCIIDigits(s string, i int) int {
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
}

func parseDecimalDigits(digits string) int {
	val := 0
	for i := range len(digits) {
		val = val*10 + int(digits[i]-'0')
	}
	return val
}

func writePGFormatArg(sb *strings.Builder, spec byte, val string) {
	switch spec {
	case 's', 'I':
		sb.WriteString(val)
	case 'L':
		sb.WriteByte('\'')
		sb.WriteString(strings.ReplaceAll(val, "'", "''"))
		sb.WriteByte('\'')
	}
}

func findPLpgSQLSemicolonOrEnd(toks []sqllex.Token, pos int) int {
	for pos < len(toks) && toks[pos].Text != ";" {
		pos++
	}
	return pos
}

func advanceAfterTopLevelWord(toks []sqllex.Token, start int, wantLower string) int {
	idx := findPLpgSQLTopLevelWord(toks, start, wantLower)
	if idx < 0 {
		return len(toks)
	}
	return idx + 1
}

func findPLpgSQLTopLevelWord(toks []sqllex.Token, start int, wantLower string) int {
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
