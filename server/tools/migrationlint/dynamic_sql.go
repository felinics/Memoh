package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"
)

const (
	maxDynamicExpansions = 128
	dynamicExprFallback  = "_dyn_expr_"
)

type plpgsqlExtractedStmt struct {
	sql        string
	comments   []string
	dynamic    bool
	exprOnly   bool
	unexpanded bool
}

type plpgsqlFuncEnvelope struct {
	Function *plpgsqlFunction `json:"PLpgSQL_function"`
}

type plpgsqlFunction struct {
	Datums []plpgsqlDatumWrap `json:"datums"`
	Action *plpgsqlStmtWrap   `json:"action"`
}

type plpgsqlDatumWrap struct {
	Var *plpgsqlVar `json:"PLpgSQL_var"`
	Rec *plpgsqlRec `json:"PLpgSQL_rec"`
	Row *plpgsqlRow `json:"PLpgSQL_row"`
}

type plpgsqlVar struct {
	Refname            string           `json:"refname"`
	Lineno             int              `json:"lineno"`
	DefaultVal         *plpgsqlExprWrap `json:"default_val"`
	CursorExplicitExpr *plpgsqlExprWrap `json:"cursor_explicit_expr"`
}

type plpgsqlRec struct {
	Refname string `json:"refname"`
}

type plpgsqlRow struct {
	Refname string `json:"refname"`
	Fields  []struct {
		Name  string `json:"name"`
		Varno int    `json:"varno"`
	} `json:"fields"`
}

type plpgsqlExprWrap struct {
	Expr *plpgsqlExpr `json:"PLpgSQL_expr"`
}

type plpgsqlExpr struct {
	Query string `json:"query"`
}

type plpgsqlStmtWrap struct {
	Block       *plpgsqlStmtBlock       `json:"PLpgSQL_stmt_block"`
	ExecSQL     *plpgsqlStmtExecSQL     `json:"PLpgSQL_stmt_execsql"`
	Perform     *plpgsqlStmtPerform     `json:"PLpgSQL_stmt_perform"`
	Call        *plpgsqlStmtCall        `json:"PLpgSQL_stmt_call"`
	Assign      *plpgsqlStmtAssign      `json:"PLpgSQL_stmt_assign"`
	DynExecute  *plpgsqlStmtDynExecute  `json:"PLpgSQL_stmt_dynexecute"`
	If          *plpgsqlStmtIf          `json:"PLpgSQL_stmt_if"`
	Case        *plpgsqlStmtCase        `json:"PLpgSQL_stmt_case"`
	Loop        *plpgsqlStmtLoop        `json:"PLpgSQL_stmt_loop"`
	While       *plpgsqlStmtWhile       `json:"PLpgSQL_stmt_while"`
	ForI        *plpgsqlStmtForI        `json:"PLpgSQL_stmt_fori"`
	ForS        *plpgsqlStmtForS        `json:"PLpgSQL_stmt_fors"`
	ForC        *plpgsqlStmtForC        `json:"PLpgSQL_stmt_forc"`
	ForEachA    *plpgsqlStmtForEachA    `json:"PLpgSQL_stmt_foreach_a"`
	DynForS     *plpgsqlStmtDynForS     `json:"PLpgSQL_stmt_dynfors"`
	Open        *plpgsqlStmtOpen        `json:"PLpgSQL_stmt_open"`
	Fetch       *plpgsqlStmtFetch       `json:"PLpgSQL_stmt_fetch"`
	Exit        *plpgsqlStmtExit        `json:"PLpgSQL_stmt_exit"`
	Return      *plpgsqlStmtReturn      `json:"PLpgSQL_stmt_return"`
	ReturnNext  *plpgsqlStmtReturnNext  `json:"PLpgSQL_stmt_return_next"`
	ReturnQuery *plpgsqlStmtReturnQuery `json:"PLpgSQL_stmt_return_query"`
	Raise       *plpgsqlStmtRaise       `json:"PLpgSQL_stmt_raise"`
	Assert      *plpgsqlStmtAssert      `json:"PLpgSQL_stmt_assert"`
}

type plpgsqlStmtBlock struct {
	Body       []plpgsqlStmtWrap `json:"body"`
	Exceptions *struct {
		ExcList []struct {
			Exception *struct {
				Action []plpgsqlStmtWrap `json:"action"`
			} `json:"PLpgSQL_exception"`
		} `json:"exc_list"`
	} `json:"exceptions"`
}

type plpgsqlStmtExecSQL struct {
	Lineno  int              `json:"lineno"`
	SQLStmt *plpgsqlExprWrap `json:"sqlstmt"`
}

type plpgsqlStmtPerform struct {
	Lineno int              `json:"lineno"`
	Expr   *plpgsqlExprWrap `json:"expr"`
}

type plpgsqlStmtCall struct {
	Lineno int              `json:"lineno"`
	Expr   *plpgsqlExprWrap `json:"expr"`
}

type plpgsqlStmtAssign struct {
	Lineno int              `json:"lineno"`
	Varno  int              `json:"varno"`
	Expr   *plpgsqlExprWrap `json:"expr"`
}

type plpgsqlStmtDynExecute struct {
	Lineno int               `json:"lineno"`
	Query  *plpgsqlExprWrap  `json:"query"`
	Params []plpgsqlExprWrap `json:"params"`
}

type plpgsqlStmtIf struct {
	Lineno    int               `json:"lineno"`
	Cond      *plpgsqlExprWrap  `json:"cond"`
	ThenBody  []plpgsqlStmtWrap `json:"then_body"`
	ElsifList []struct {
		Elsif *struct {
			Lineno int               `json:"lineno"`
			Cond   *plpgsqlExprWrap  `json:"cond"`
			Stmts  []plpgsqlStmtWrap `json:"stmts"`
		} `json:"PLpgSQL_if_elsif"`
	} `json:"elsif_list"`
	ElseBody []plpgsqlStmtWrap `json:"else_body"`
}

type plpgsqlStmtCase struct {
	Lineno       int              `json:"lineno"`
	TExpr        *plpgsqlExprWrap `json:"t_expr"`
	CaseWhenList []struct {
		When *struct {
			Lineno int               `json:"lineno"`
			Expr   *plpgsqlExprWrap  `json:"expr"`
			Stmts  []plpgsqlStmtWrap `json:"stmts"`
		} `json:"PLpgSQL_case_when"`
	} `json:"case_when_list"`
	ElseStmts []plpgsqlStmtWrap `json:"else_stmts"`
}

type plpgsqlStmtLoop struct {
	Body []plpgsqlStmtWrap `json:"body"`
}

type plpgsqlStmtWhile struct {
	Lineno int               `json:"lineno"`
	Cond   *plpgsqlExprWrap  `json:"cond"`
	Body   []plpgsqlStmtWrap `json:"body"`
}

type plpgsqlStmtForI struct {
	Lineno int               `json:"lineno"`
	Lower  *plpgsqlExprWrap  `json:"lower"`
	Upper  *plpgsqlExprWrap  `json:"upper"`
	Step   *plpgsqlExprWrap  `json:"step"`
	Body   []plpgsqlStmtWrap `json:"body"`
}

type plpgsqlStmtForS struct {
	Lineno int               `json:"lineno"`
	Var    *plpgsqlDatumWrap `json:"var"`
	Query  *plpgsqlExprWrap  `json:"query"`
	Body   []plpgsqlStmtWrap `json:"body"`
}

type plpgsqlStmtForC struct {
	Lineno   int               `json:"lineno"`
	ArgQuery *plpgsqlExprWrap  `json:"argquery"`
	Body     []plpgsqlStmtWrap `json:"body"`
}

type plpgsqlStmtForEachA struct {
	Lineno int               `json:"lineno"`
	Varno  int               `json:"varno"`
	Expr   *plpgsqlExprWrap  `json:"expr"`
	Body   []plpgsqlStmtWrap `json:"body"`
}

type plpgsqlStmtDynForS struct {
	Lineno int               `json:"lineno"`
	Query  *plpgsqlExprWrap  `json:"query"`
	Params []plpgsqlExprWrap `json:"params"`
	Body   []plpgsqlStmtWrap `json:"body"`
}

type plpgsqlStmtOpen struct {
	Lineno   int               `json:"lineno"`
	ArgQuery *plpgsqlExprWrap  `json:"argquery"`
	Query    *plpgsqlExprWrap  `json:"query"`
	DynQuery *plpgsqlExprWrap  `json:"dynquery"`
	Params   []plpgsqlExprWrap `json:"params"`
}

type plpgsqlStmtFetch struct {
	Lineno int              `json:"lineno"`
	Expr   *plpgsqlExprWrap `json:"expr"`
}

type plpgsqlStmtExit struct {
	Lineno int              `json:"lineno"`
	Cond   *plpgsqlExprWrap `json:"cond"`
}

type plpgsqlStmtReturn struct {
	Lineno int              `json:"lineno"`
	Expr   *plpgsqlExprWrap `json:"expr"`
}

type plpgsqlStmtReturnNext struct {
	Lineno int              `json:"lineno"`
	Expr   *plpgsqlExprWrap `json:"expr"`
}

type plpgsqlStmtReturnQuery struct {
	Lineno   int               `json:"lineno"`
	Query    *plpgsqlExprWrap  `json:"query"`
	DynQuery *plpgsqlExprWrap  `json:"dynquery"`
	Params   []plpgsqlExprWrap `json:"params"`
}

type plpgsqlStmtRaise struct {
	Lineno  int               `json:"lineno"`
	Params  []plpgsqlExprWrap `json:"params"`
	Options []struct {
		Option *struct {
			Expr *plpgsqlExprWrap `json:"expr"`
		} `json:"PLpgSQL_raise_option"`
	} `json:"options"`
}

type plpgsqlStmtAssert struct {
	Lineno  int              `json:"lineno"`
	Cond    *plpgsqlExprWrap `json:"cond"`
	Message *plpgsqlExprWrap `json:"message"`
}

type plpgsqlWalker struct {
	bodySrc           string
	lineOffset        int
	inheritedComments []string
	varNames          map[int]string
	env               map[string][]string
	out               []plpgsqlExtractedStmt
}

func (w *plpgsqlWalker) walkStmts(stmts []plpgsqlStmtWrap) {
	for i := range stmts {
		w.walkStmt(&stmts[i])
	}
}

func (w *plpgsqlWalker) walkStmt(wrap *plpgsqlStmtWrap) {
	if wrap == nil {
		return
	}
	if wrap.Block != nil {
		w.walkBlock(wrap.Block)
		return
	}
	if w.walkSimpleStmt(wrap) {
		return
	}
	w.walkControlStmt(wrap)
}

func (w *plpgsqlWalker) walkBlock(b *plpgsqlStmtBlock) {
	w.walkStmts(b.Body)
	if b.Exceptions == nil {
		return
	}
	for _, exc := range b.Exceptions.ExcList {
		if exc.Exception != nil {
			w.walkStmts(exc.Exception.Action)
		}
	}
}

func (w *plpgsqlWalker) walkSimpleStmt(wrap *plpgsqlStmtWrap) bool {
	if w.walkQueryStmt(wrap) {
		return true
	}
	switch {
	case wrap.Return != nil:
		w.recordExpr(wrap.Return.Expr, wrap.Return.Lineno)
	case wrap.ReturnNext != nil:
		w.recordExpr(wrap.ReturnNext.Expr, wrap.ReturnNext.Lineno)
	case wrap.Fetch != nil:
		w.recordExpr(wrap.Fetch.Expr, wrap.Fetch.Lineno)
	case wrap.Exit != nil:
		w.recordExpr(wrap.Exit.Cond, wrap.Exit.Lineno)
	case wrap.Raise != nil:
		w.handleRaise(wrap.Raise)
	case wrap.Assert != nil:
		w.recordExpr(wrap.Assert.Cond, wrap.Assert.Lineno)
		w.recordExpr(wrap.Assert.Message, wrap.Assert.Lineno)
	case wrap.Assign != nil:
		w.handleAssign(wrap.Assign)
	default:
		return false
	}
	return true
}

func (w *plpgsqlWalker) walkQueryStmt(wrap *plpgsqlStmtWrap) bool {
	switch {
	case wrap.ExecSQL != nil:
		w.recordSQL(wrap.ExecSQL.SQLStmt, wrap.ExecSQL.Lineno)
	case wrap.Perform != nil:
		w.recordSQL(wrap.Perform.Expr, wrap.Perform.Lineno)
	case wrap.Call != nil:
		w.recordSQL(wrap.Call.Expr, wrap.Call.Lineno)
	case wrap.ReturnQuery != nil:
		w.recordSQL(wrap.ReturnQuery.Query, wrap.ReturnQuery.Lineno)
		w.recordDynQuery(wrap.ReturnQuery.DynQuery, wrap.ReturnQuery.Params, wrap.ReturnQuery.Lineno)
	case wrap.Open != nil:
		w.recordSQL(wrap.Open.Query, wrap.Open.Lineno)
		w.recordExpr(wrap.Open.ArgQuery, wrap.Open.Lineno)
		w.recordDynQuery(wrap.Open.DynQuery, wrap.Open.Params, wrap.Open.Lineno)
	case wrap.DynExecute != nil:
		w.recordDynQuery(wrap.DynExecute.Query, wrap.DynExecute.Params, wrap.DynExecute.Lineno)
	default:
		return false
	}
	return true
}

func (w *plpgsqlWalker) walkControlStmt(wrap *plpgsqlStmtWrap) {
	switch {
	case wrap.If != nil:
		w.walkIfStmt(wrap.If)
	case wrap.Case != nil:
		w.walkCaseStmt(wrap.Case)
	case wrap.Loop != nil:
		w.walkStmts(wrap.Loop.Body)
	case wrap.While != nil:
		w.recordExpr(wrap.While.Cond, wrap.While.Lineno)
		w.walkStmts(wrap.While.Body)
	case wrap.ForI != nil:
		w.walkForIStmt(wrap.ForI)
	case wrap.ForC != nil:
		w.recordExpr(wrap.ForC.ArgQuery, wrap.ForC.Lineno)
		w.walkStmts(wrap.ForC.Body)
	case wrap.DynForS != nil:
		w.recordDynQuery(wrap.DynForS.Query, wrap.DynForS.Params, wrap.DynForS.Lineno)
		w.walkStmts(wrap.DynForS.Body)
	case wrap.ForEachA != nil:
		w.handleForEachA(wrap.ForEachA)
	case wrap.ForS != nil:
		w.handleForS(wrap.ForS)
	}
}

func (w *plpgsqlWalker) walkIfStmt(stmt *plpgsqlStmtIf) {
	w.recordExpr(stmt.Cond, stmt.Lineno)
	w.walkStmts(stmt.ThenBody)
	for _, el := range stmt.ElsifList {
		if el.Elsif != nil {
			w.recordExpr(el.Elsif.Cond, el.Elsif.Lineno)
			w.walkStmts(el.Elsif.Stmts)
		}
	}
	w.walkStmts(stmt.ElseBody)
}

func (w *plpgsqlWalker) walkCaseStmt(stmt *plpgsqlStmtCase) {
	w.recordExpr(stmt.TExpr, stmt.Lineno)
	for _, cw := range stmt.CaseWhenList {
		if cw.When != nil {
			w.recordExpr(cw.When.Expr, cw.When.Lineno)
			w.walkStmts(cw.When.Stmts)
		}
	}
	w.walkStmts(stmt.ElseStmts)
}

func (w *plpgsqlWalker) walkForIStmt(stmt *plpgsqlStmtForI) {
	w.recordExpr(stmt.Lower, stmt.Lineno)
	w.recordExpr(stmt.Upper, stmt.Lineno)
	w.recordExpr(stmt.Step, stmt.Lineno)
	w.walkStmts(stmt.Body)
}

func (w *plpgsqlWalker) recordSQL(expr *plpgsqlExprWrap, lineno int) {
	q := exprQuery(expr)
	if q == "" {
		return
	}
	w.out = append(w.out, plpgsqlExtractedStmt{
		sql:      q,
		comments: w.commentsForLine(lineno),
	})
}

func (w *plpgsqlWalker) recordExpr(expr *plpgsqlExprWrap, lineno int) {
	q := exprQuery(expr)
	if q == "" {
		return
	}
	sqlText := "SELECT " + q
	if _, err := parsePGSQL(sqlText); err != nil {
		if _, rawErr := parsePGSQL(q); rawErr == nil {
			sqlText = q
		}
	}
	w.out = append(w.out, plpgsqlExtractedStmt{
		sql:      sqlText,
		comments: w.commentsForLine(lineno),
		exprOnly: true,
	})
}

func (w *plpgsqlWalker) recordExprSlice(exprs []plpgsqlExprWrap, lineno int) {
	for i := range exprs {
		w.recordExpr(&exprs[i], lineno)
	}
}

func (w *plpgsqlWalker) handleRaise(r *plpgsqlStmtRaise) {
	w.recordExprSlice(r.Params, r.Lineno)
	for _, opt := range r.Options {
		if opt.Option != nil {
			w.recordExpr(opt.Option.Expr, r.Lineno)
		}
	}
}

func (w *plpgsqlWalker) handleAssign(a *plpgsqlStmtAssign) {
	rhs := extractAssignRHS(exprQuery(a.Expr))
	if rhs == "" {
		return
	}
	w.out = append(w.out, plpgsqlExtractedStmt{
		sql:      "SELECT " + rhs,
		comments: w.commentsForLine(a.Lineno),
		exprOnly: true,
	})
	if varName := w.varNames[a.Varno]; varName != "" {
		w.setEnvExpr(varName, rhs)
	}
}

func (w *plpgsqlWalker) handleForEachA(fe *plpgsqlStmtForEachA) {
	w.recordExpr(fe.Expr, fe.Lineno)
	varName := w.varNames[fe.Varno]
	vals := evalArrayExprCandidates(exprQuery(fe.Expr), w.env)
	w.withScopedVar(varName, vals, func() {
		w.walkStmts(fe.Body)
	})
}

func (w *plpgsqlWalker) handleForS(fs *plpgsqlStmtForS) {
	w.recordSQL(fs.Query, fs.Lineno)
	varName := extractLoopVarName(fs.Var, w.varNames)
	vals := extractForInQueryStrings(exprQuery(fs.Query))
	w.withScopedVar(varName, vals, func() {
		w.walkStmts(fs.Body)
	})
}

func (w *plpgsqlWalker) recordDynQuery(query *plpgsqlExprWrap, params []plpgsqlExprWrap, lineno int) {
	w.recordExprSlice(params, lineno)
	q := exprQuery(query)
	if q == "" {
		return
	}
	w.recordExpr(query, lineno)
	expanded := expandDynamicExecuteExpr(q, w.env)
	comments := w.commentsForLine(lineno)
	if len(expanded) == 0 {
		w.out = append(w.out, plpgsqlExtractedStmt{
			sql:        q,
			comments:   comments,
			dynamic:    true,
			unexpanded: true,
		})
		return
	}
	for _, stmtSQL := range expanded {
		w.out = append(w.out, plpgsqlExtractedStmt{
			sql:      stmtSQL,
			comments: comments,
			dynamic:  true,
		})
	}
}

func (w *plpgsqlWalker) setEnvExpr(varName, exprSQL string) {
	vals := evalArrayExprCandidates(exprSQL, w.env)
	if len(vals) == 0 {
		vals, _ = evalStringExprCandidates(exprSQL, w.env)
	}
	if len(vals) > 0 {
		w.env[varName] = vals
	} else {
		delete(w.env, varName)
	}
}

func (w *plpgsqlWalker) withScopedVar(varName string, vals []string, fn func()) {
	if varName == "" {
		fn()
		return
	}
	prev, hadPrev := w.env[varName]
	if len(vals) > 0 {
		w.env[varName] = vals
	} else {
		delete(w.env, varName)
	}
	fn()
	if hadPrev {
		w.env[varName] = prev
	} else {
		delete(w.env, varName)
	}
}

func (w *plpgsqlWalker) commentsForLine(lineno int) []string {
	local := extractLeadingCommentsBeforeLine(w.bodySrc, lineno-w.lineOffset)
	if len(w.inheritedComments) == 0 {
		return local
	}
	if len(local) == 0 {
		return w.inheritedComments
	}
	merged := make([]string, 0, len(w.inheritedComments)+len(local))
	merged = append(merged, w.inheritedComments...)
	return append(merged, local...)
}

func extractDoBlockStmts(doStmt *pg_query.DoStmt, inheritedComments []string) ([]plpgsqlExtractedStmt, error) {
	body, lang := extractDoBodyAndLang(doStmt)
	if body == "" {
		return nil, nil
	}
	if lang != "" && lang != "plpgsql" {
		return nil, nil
	}
	return extractPLpgSQLBodyStmts(body, inheritedComments)
}

func extractFunctionBodyStmts(origSQL string, fnStmt *pg_query.CreateFunctionStmt, inheritedComments []string) ([]plpgsqlExtractedStmt, bool, error) {
	body, lang := extractFunctionBodyAndLang(fnStmt)
	if body == "" {
		return nil, false, nil
	}
	switch lang {
	case "plpgsql":
		if origSQL != "" {
			stmts, err := extractPLpgSQLFromFuncSQL(origSQL, body, 0, inheritedComments)
			return stmts, true, err
		}
		stmts, err := extractPLpgSQLBodyStmts(body, inheritedComments)
		return stmts, true, err
	case "sql":
		return []plpgsqlExtractedStmt{{sql: body, comments: inheritedComments}}, true, nil
	default:
		return nil, false, nil
	}
}

func extractDoBodyAndLang(doStmt *pg_query.DoStmt) (string, string) {
	var body, lang string
	for _, arg := range doStmt.GetArgs() {
		el := arg.GetDefElem()
		if el == nil {
			continue
		}
		val, ok := defElemString(el)
		if !ok {
			continue
		}
		switch strings.ToLower(el.GetDefname()) {
		case "as":
			body = val
		case "language":
			lang = strings.ToLower(val)
		}
	}
	return body, lang
}

func extractFunctionBodyAndLang(fnStmt *pg_query.CreateFunctionStmt) (string, string) {
	var body, lang string
	for _, opt := range fnStmt.GetOptions() {
		el := opt.GetDefElem()
		if el == nil {
			continue
		}
		val, ok := defElemString(el)
		if !ok {
			continue
		}
		switch strings.ToLower(el.GetDefname()) {
		case "as":
			body = val
		case "language":
			lang = strings.ToLower(val)
		}
	}
	return body, lang
}

func extractPLpgSQLBodyStmts(body string, inheritedComments []string) ([]plpgsqlExtractedStmt, error) {
	tag := pickSafeDollarTag(body)
	wrapped := fmt.Sprintf("CREATE FUNCTION _pgq_plpgsql() RETURNS void LANGUAGE plpgsql AS %s\n%s\n%s;", tag, body, tag)
	return extractPLpgSQLFromFuncSQL(wrapped, body, 1, inheritedComments)
}

func extractPLpgSQLFromFuncSQL(funcSQL, body string, lineOffset int, inheritedComments []string) ([]plpgsqlExtractedStmt, error) {
	//nolint:staticcheck // pg_query_go/v18 only exposes ParsePlPgSqlToJSON; no Protobuf PL/pgSQL API exists yet.
	rawJSON, err := pg_query.ParsePlPgSqlToJSON(funcSQL)
	if err != nil {
		return nil, fmt.Errorf("parse PL/pgSQL: %w", err)
	}
	sanitized := sanitizeLibPGQueryPLpgSQLJSON(rawJSON)
	var funcs []plpgsqlFuncEnvelope
	if unmarshalErr := json.Unmarshal([]byte(sanitized), &funcs); unmarshalErr != nil {
		return nil, fmt.Errorf("decode PL/pgSQL AST JSON: %w", unmarshalErr)
	}
	if len(funcs) == 0 || funcs[0].Function == nil {
		return nil, errors.New("PL/pgSQL parser returned empty function AST")
	}
	fn := funcs[0].Function
	walker := &plpgsqlWalker{
		bodySrc:           body,
		lineOffset:        lineOffset,
		inheritedComments: inheritedComments,
		varNames:          make(map[int]string, len(fn.Datums)),
		env:               make(map[string][]string),
	}
	for idx, d := range fn.Datums {
		if d.Var != nil {
			name := strings.ToLower(d.Var.Refname)
			walker.varNames[idx] = name
			if q := exprQuery(d.Var.DefaultVal); q != "" {
				walker.recordExpr(d.Var.DefaultVal, d.Var.Lineno)
				walker.setEnvExpr(name, q)
			}
			if d.Var.CursorExplicitExpr != nil {
				walker.recordSQL(d.Var.CursorExplicitExpr, d.Var.Lineno)
			}
		} else if d.Rec != nil {
			walker.varNames[idx] = strings.ToLower(d.Rec.Refname)
		}
	}
	walker.walkStmt(fn.Action)
	return walker.out, nil
}

// sanitizeLibPGQueryPLpgSQLJSON repairs an upstream libpg_query JSON emitter bug where
// unrecognized PL/pgSQL datums (e.g. implicit trigger TG_* promise variables) emit an
// empty element followed by an extra closing brace ("{}}") inside the datums array.
// Only rewrites "{}}" immediately following "[" or "," outside JSON string literals.
func sanitizeLibPGQueryPLpgSQLJSON(raw string) string {
	var sb strings.Builder
	sb.Grow(len(raw))
	inString := false
	escaped := false
	var prevNonSpace byte

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inString {
			sb.WriteByte(ch)
			inString, escaped, prevNonSpace = advanceJSONStringState(ch, escaped, prevNonSpace)
			continue
		}
		if ch == '"' {
			inString = true
			sb.WriteByte(ch)
			continue
		}
		if isBrokenArrayEmptyDatum(raw, i, prevNonSpace) {
			sb.WriteString("{}")
			i += 2
			prevNonSpace = '}'
			continue
		}
		sb.WriteByte(ch)
		if !isJSONWhitespace(ch) {
			prevNonSpace = ch
		}
	}
	return sb.String()
}

func advanceJSONStringState(ch byte, escaped bool, prevNonSpace byte) (bool, bool, byte) {
	switch {
	case escaped:
		return true, false, prevNonSpace
	case ch == '\\':
		return true, true, prevNonSpace
	case ch == '"':
		return false, false, '"'
	default:
		return true, false, prevNonSpace
	}
}

func isBrokenArrayEmptyDatum(raw string, i int, prevNonSpace byte) bool {
	return (prevNonSpace == '[' || prevNonSpace == ',') &&
		i+2 < len(raw) &&
		raw[i] == '{' && raw[i+1] == '}' && raw[i+2] == '}'
}

func isJSONWhitespace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func pickSafeDollarTag(body string) string {
	for i := 0; ; i++ {
		tag := fmt.Sprintf("$_pgq_%d_$", i)
		if !strings.Contains(body, tag) {
			return tag
		}
	}
}

func exprQuery(wrap *plpgsqlExprWrap) string {
	if wrap == nil || wrap.Expr == nil {
		return ""
	}
	return strings.TrimSpace(wrap.Expr.Query)
}

func extractAssignRHS(assignQuery string) string {
	if _, rhs, ok := strings.Cut(assignQuery, ":="); ok {
		return strings.TrimSpace(rhs)
	}
	if _, rhs, ok := strings.Cut(assignQuery, "="); ok {
		return strings.TrimSpace(rhs)
	}
	return ""
}

func extractLoopVarName(v *plpgsqlDatumWrap, varNames map[int]string) string {
	if v == nil {
		return ""
	}
	if v.Var != nil {
		return strings.ToLower(v.Var.Refname)
	}
	if v.Rec != nil {
		return strings.ToLower(v.Rec.Refname)
	}
	if v.Row != nil && len(v.Row.Fields) > 0 {
		if name := varNames[v.Row.Fields[0].Varno]; name != "" {
			return name
		}
		return strings.ToLower(v.Row.Fields[0].Name)
	}
	return ""
}

func parseSingleExprNode(exprSQL string) *pg_query.Node {
	if strings.TrimSpace(exprSQL) == "" {
		return nil
	}
	tree, err := parsePGSQL("SELECT " + exprSQL)
	if err != nil || len(tree.GetStmts()) == 0 {
		return nil
	}
	sel := tree.GetStmts()[0].GetStmt().GetSelectStmt()
	if sel == nil || len(sel.GetTargetList()) == 0 {
		return nil
	}
	rt := sel.GetTargetList()[0].GetResTarget()
	if rt == nil {
		return nil
	}
	return rt.GetVal()
}

func expandDynamicExecuteExpr(exprSQL string, env map[string][]string) []string {
	node := parseSingleExprNode(exprSQL)
	if node == nil {
		return nil
	}
	if fc := node.GetFuncCall(); fc != nil {
		schema, name := funcCallParts(fc)
		if (schema == "" || schema == schemaPGCatalog) && name == "format" {
			return expandFormatFuncCall(fc, env)
		}
	}
	cands, ok := evalASTStringCandidates(node, env)
	if !ok {
		return nil
	}
	return cands
}

func expandFormatFuncCall(fc *pg_query.FuncCall, env map[string][]string) []string {
	args := fc.GetArgs()
	if len(args) == 0 {
		return nil
	}
	templates, ok := evalASTStringCandidates(args[0], env)
	if !ok || len(templates) == 0 {
		return nil
	}
	argSets := make([][]string, 0, len(args)-1)
	for _, rawArg := range args[1:] {
		cands, resolved := evalASTStringCandidates(rawArg, env)
		if !resolved || len(cands) == 0 {
			cands = []string{dynamicExprFallback}
		}
		argSets = append(argSets, cands)
	}
	return expandPGFormatCombinations(templates, argSets)
}

func evalArrayExprCandidates(exprSQL string, env map[string][]string) []string {
	node := unwrapTypeCast(parseSingleExprNode(exprSQL))
	if node == nil {
		return nil
	}
	if arr := node.GetAArrayExpr(); arr != nil {
		var out []string
		for _, elem := range arr.GetElements() {
			if cands, ok := evalASTStringCandidates(elem, env); ok {
				out = append(out, cands...)
			}
		}
		return out
	}
	if cr := node.GetColumnRef(); cr != nil {
		if vals, ok := lookupColumnRefEnv(cr, env); ok {
			return slices.Clone(vals)
		}
	}
	return nil
}

func evalStringExprCandidates(exprSQL string, env map[string][]string) ([]string, bool) {
	node := parseSingleExprNode(exprSQL)
	if node == nil {
		return nil, false
	}
	return evalASTStringCandidates(node, env)
}

func evalASTStringCandidates(node *pg_query.Node, env map[string][]string) ([]string, bool) {
	node = unwrapTypeCast(node)
	if node == nil {
		return nil, false
	}
	if ac := node.GetAConst(); ac != nil && ac.GetSval() != nil {
		return []string{ac.GetSval().GetSval()}, true
	}
	if cr := node.GetColumnRef(); cr != nil {
		return lookupColumnRefEnv(cr, env)
	}
	if ae := node.GetAExpr(); ae != nil && ae.GetKind() == pg_query.A_Expr_Kind_AEXPR_OP {
		if ops := nodeStringList(ae.GetName()); len(ops) == 1 && ops[0] == "||" {
			return evalASTConcatCandidates(ae, env)
		}
	}
	return nil, false
}

func lookupColumnRefEnv(cr *pg_query.ColumnRef, env map[string][]string) ([]string, bool) {
	parts := nodeStringList(cr.GetFields())
	if len(parts) == 0 {
		return nil, false
	}
	if vals, ok := env[parts[0]]; ok && len(vals) > 0 {
		return vals, true
	}
	return nil, false
}

func evalASTConcatCandidates(ae *pg_query.A_Expr, env map[string][]string) ([]string, bool) {
	lhs, okL := evalASTStringCandidates(ae.GetLexpr(), env)
	rhs, okR := evalASTStringCandidates(ae.GetRexpr(), env)
	if !okL && !okR {
		return nil, false
	}
	if !okL {
		lhs = []string{dynamicExprFallback}
	}
	if !okR {
		rhs = []string{dynamicExprFallback}
	}
	return combineStringParts([][]string{lhs, rhs}), true
}

func extractForInQueryStrings(querySQL string) []string {
	tree, err := parsePGSQL(querySQL)
	if err != nil {
		return nil
	}
	var out []string
	for _, raw := range tree.GetStmts() {
		walkAST(raw.GetStmt(), func(n any) bool {
			if ac, ok := n.(*pg_query.A_Const); ok && ac.GetSval() != nil {
				out = append(out, ac.GetSval().GetSval())
			}
			return true
		})
	}
	return out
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
	case 's':
		sb.WriteString(val)
	case 'I':
		sb.WriteString(quotePGIdent(val))
	case 'L':
		sb.WriteByte('\'')
		sb.WriteString(strings.ReplaceAll(val, "'", "''"))
		sb.WriteByte('\'')
	}
}

func quotePGIdent(val string) string {
	if val == "" {
		val = dynamicExprFallback
	}
	if left, right, ok := strings.Cut(val, "."); ok && isSimpleASCIIIdent(left) && isSimpleASCIIIdent(right) {
		return left + "." + right
	}
	return `"` + strings.ReplaceAll(val, `"`, `""`) + `"`
}

func isSimpleASCIIIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		ch := s[i]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit && ch != '$' {
			return false
		}
	}
	return true
}
