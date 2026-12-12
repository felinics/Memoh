package policy

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"
)

const (
	ruleNoErrorLeakInAppErr           = "rule3_no_error_leak_in_apperr"
	ruleInvalidInputRequiresViolation = "rule3_invalid_input_requires_violation"
	apperrPkgDir                      = "server/kernel/apperr"

	labelSafeMessage     = "safeMessage"
	labelViolationDesc   = "violation description"
	labelViolationParams = "violation params"
	labelFieldValue      = "field value"

	fnAdd                 = "Add"
	fnAddWithParams       = "AddWithParams"
	fnNewValidator        = "NewValidator"
	fnWrapFieldError      = "WrapFieldError"
	fnWrapInvalidInput    = "WrapInvalidInput"
	fnWithField           = "WithField"
	fnWithViolation       = "WithViolation"
	fnWithViolationParams = "WithViolationParams"
)

var appErrConstructorLeakSpecs = map[string]constructorLeakSpec{
	"New":                  {exactArgs: 3, causeIdx: -1, safeMsgIdx: 2, descIdx: -1, paramsIdx: -1},
	"Wrap":                 {exactArgs: 4, causeIdx: 0, safeMsgIdx: 3, descIdx: -1, paramsIdx: -1},
	"FieldError":           {exactArgs: 5, causeIdx: -1, safeMsgIdx: 1, descIdx: 4, paramsIdx: -1},
	"FieldErrorWithParams": {exactArgs: 6, causeIdx: -1, safeMsgIdx: 1, descIdx: 4, paramsIdx: 5},
	"InvalidInput":         {minArgs: 3, causeIdx: -1, safeMsgIdx: 1, descIdx: -1, paramsIdx: -1},
	fnWrapFieldError:       {exactArgs: 6, causeIdx: 0, safeMsgIdx: 2, descIdx: 5, paramsIdx: -1},
	fnWrapInvalidInput:     {minArgs: 4, causeIdx: 0, safeMsgIdx: 2, descIdx: -1, paramsIdx: -1},
	fnNewValidator:         {exactArgs: 2, causeIdx: -1, safeMsgIdx: 1, descIdx: -1, paramsIdx: -1},
}

type errorRuleContext struct {
	pf                   parsedGoFile
	apperrAliases        map[string]bool
	fmtAliases           map[string]bool
	inAppErrPkg          bool
	skipInvalidInputRule bool
	parents              map[ast.Node]ast.Node
}

type leakCheckTarget struct {
	label           string
	expr            ast.Expr
	checkErrorValue bool
}

type constructorLeakSpec struct {
	minArgs    int
	exactArgs  int
	causeIdx   int
	safeMsgIdx int
	descIdx    int
	paramsIdx  int
}

func (c errorRuleContext) hasAppErrImport() bool {
	return c.inAppErrPkg || len(c.apperrAliases) > 0
}

// --- Rule 3: Safe apperr messages/violations and structured FieldViolation enforcement ---

func checkRule3NoAppErrMessageLeak(pf parsedGoFile) []Violation {
	ctx := errorRuleContext{
		pf:            pf,
		apperrAliases: resolveImportAliases(pf.astFile, apperrImport, "apperr"),
		fmtAliases:    resolveImportAliases(pf.astFile, "fmt", "fmt"),
		inAppErrPkg:   pf.relDir == apperrPkgDir,
		skipInvalidInputRule: strings.HasSuffix(pf.relPath, "_test.go") ||
			pf.relDir == apperrPkgDir ||
			strings.HasPrefix(pf.relDir, apperrPkgDir+"/"),
		parents: buildASTParentMap(pf.astFile),
	}

	var out []Violation
	for _, decl := range pf.astFile.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				out = append(out, inspectAppErrScope(ctx, d.Type, d.Body)...)
			}
		case *ast.GenDecl:
			out = append(out, inspectAppErrScope(ctx, nil, d)...)
		}
	}
	return out
}

func buildASTParentMap(root ast.Node) map[ast.Node]ast.Node {
	parents := make(map[ast.Node]ast.Node)
	var stack []ast.Node
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return false
		}
		if len(stack) > 0 {
			parents[n] = stack[len(stack)-1]
		}
		stack = append(stack, n)
		return true
	})
	return parents
}

func inspectAppErrScope(ctx errorRuleContext, fnType *ast.FuncType, root ast.Node) []Violation {
	errorVars := make(map[string]bool)
	validatorVars := make(map[string]bool)
	localExprs := make(map[string]ast.Expr)

	collectErrorTypedParams(fnType, errorVars)
	collectValidatorTypedParams(fnType, ctx, validatorVars)

	var out []Violation
	ast.Inspect(root, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			collectErrorTypedParams(node.Type, errorVars)
			collectValidatorTypedParams(node.Type, ctx, validatorVars)
		case *ast.ValueSpec:
			recordAppErrValueSpec(node, ctx, errorVars, validatorVars, localExprs)
		case *ast.AssignStmt:
			recordAppErrAssignStmt(node, errorVars, validatorVars, localExprs)
		case *ast.CallExpr:
			out = append(out, checkCallLeakAndViolations(node, ctx, errorVars, validatorVars, localExprs)...)
		case *ast.CompositeLit:
			out = append(out, checkCompositeLitLeakAndViolations(node, ctx, errorVars, localExprs)...)
		}
		return true
	})
	return out
}

func checkCallLeakAndViolations(
	call *ast.CallExpr,
	ctx errorRuleContext,
	errorVars, validatorVars map[string]bool,
	localExprs map[string]ast.Expr,
) []Violation {
	var out []Violation
	targets, causeIdent := extractAppErrLeakTargets(call, ctx, validatorVars)
	for _, target := range targets {
		if reason, leaked := targetLeaksErrorDetail(target, causeIdent, errorVars, localExprs, ctx.fmtAliases); leaked {
			out = append(out, Violation{
				Rule:    ruleNoErrorLeakInAppErr,
				File:    ctx.pf.relPath,
				Line:    ctx.pf.fset.Position(call.Pos()).Line,
				Message: fmt.Sprintf("apperr %s must not include internal error text (%s)", target.label, reason),
			})
		}
	}
	if !ctx.skipInvalidInputRule {
		out = append(out, checkCallInvalidInputRule(call, ctx, validatorVars)...)
	}
	return out
}

func checkCompositeLitLeakAndViolations(
	lit *ast.CompositeLit,
	ctx errorRuleContext,
	errorVars map[string]bool,
	localExprs map[string]ast.Expr,
) []Violation {
	var out []Violation
	if isAppErrFieldViolationLit(lit, ctx) {
		causeIdent := enclosingWrapCauseIdent(lit, ctx)
		out = append(out, checkFieldViolationLitLeaks(lit, causeIdent, ctx, errorVars, localExprs)...)
		if !ctx.skipInvalidInputRule {
			out = append(out, checkFieldViolationLitRequired(lit, ctx)...)
		}
	}
	if !ctx.skipInvalidInputRule && isAppErrErrorLit(lit, ctx) {
		out = append(out, checkErrorLitInvalidInput(lit, ctx)...)
	}
	return out
}

func recordAppErrValueSpec(
	stmt *ast.ValueSpec,
	ctx errorRuleContext,
	errorVars, validatorVars map[string]bool,
	localExprs map[string]ast.Expr,
) {
	isErrType := exprTypeString(stmt.Type) == "error"
	isValType := isValidatorTypeExpr(stmt.Type, ctx)
	for i, name := range stmt.Names {
		if isErrType {
			errorVars[name.Name] = true
		}
		if isValType {
			validatorVars[name.Name] = true
		}
		if i < len(stmt.Values) {
			rhs := stmt.Values[i]
			localExprs[name.Name] = rhs
			if isValidatorExpr(rhs, validatorVars) {
				validatorVars[name.Name] = true
			}
		}
	}
}

func recordAppErrAssignStmt(
	stmt *ast.AssignStmt,
	errorVars, validatorVars map[string]bool,
	localExprs map[string]ast.Expr,
) {
	for i, lhs := range stmt.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok {
			continue
		}
		if i < len(stmt.Rhs) {
			rhs := stmt.Rhs[i]
			localExprs[id.Name] = rhs
			if isValidatorExpr(rhs, validatorVars) {
				validatorVars[id.Name] = true
			}
		}
		if isErrorIdentName(id.Name) {
			errorVars[id.Name] = true
		}
	}
}

func collectErrorTypedParams(ft *ast.FuncType, dst map[string]bool) {
	if ft == nil {
		return
	}
	for _, list := range []*ast.FieldList{ft.Params, ft.Results} {
		if list == nil {
			continue
		}
		for _, f := range list.List {
			tStr := exprTypeString(f.Type)
			if tStr == "error" || strings.HasSuffix(tStr, ".Error") {
				for _, n := range f.Names {
					dst[n.Name] = true
				}
			}
		}
	}
}

func collectValidatorTypedParams(ft *ast.FuncType, ctx errorRuleContext, dst map[string]bool) {
	if ft == nil {
		return
	}
	for _, list := range []*ast.FieldList{ft.Params, ft.Results} {
		if list == nil {
			continue
		}
		for _, f := range list.List {
			if isValidatorTypeExpr(f.Type, ctx) {
				for _, n := range f.Names {
					dst[n.Name] = true
				}
			}
		}
	}
}

func isValidatorTypeExpr(expr ast.Expr, ctx errorRuleContext) bool {
	if expr == nil {
		return false
	}
	for {
		star, ok := expr.(*ast.StarExpr)
		if !ok {
			break
		}
		expr = star.X
	}
	switch t := expr.(type) {
	case *ast.SelectorExpr:
		pkgIdent, ok := t.X.(*ast.Ident)
		return ok && ctx.apperrAliases[pkgIdent.Name] && t.Sel.Name == "Validator"
	case *ast.Ident:
		return ctx.inAppErrPkg && t.Name == "Validator"
	default:
		return false
	}
}

func isValidatorExpr(expr ast.Expr, validatorVars map[string]bool) bool {
	expr = unwrapParens(expr)
	switch node := expr.(type) {
	case *ast.Ident:
		return validatorVars[node.Name]
	case *ast.CallExpr:
		if isNewValidatorCall(node) {
			return true
		}
		sel, ok := node.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		switch sel.Sel.Name {
		case fnAdd, fnAddWithParams, "AddViolation":
			return isValidatorExpr(sel.X, validatorVars)
		}
	}
	return false
}

func isNewValidatorCall(call *ast.CallExpr) bool {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fun.Sel.Name == fnNewValidator
	case *ast.Ident:
		return fun.Name == fnNewValidator
	default:
		return false
	}
}

func resolveAppErrFuncName(call *ast.CallExpr, ctx errorRuleContext) (string, bool) {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		pkgIdent, isIdent := fun.X.(*ast.Ident)
		if !isIdent || !ctx.apperrAliases[pkgIdent.Name] {
			return "", false
		}
		return fun.Sel.Name, true
	case *ast.Ident:
		if !ctx.inAppErrPkg {
			return "", false
		}
		return fun.Name, true
	default:
		return "", false
	}
}

func extractCauseIdent(arg ast.Expr) string {
	if id, ok := unwrapParensAndAddr(arg).(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func extractAppErrLeakTargets(
	call *ast.CallExpr,
	ctx errorRuleContext,
	validatorVars map[string]bool,
) ([]leakCheckTarget, string) {
	if fnName, ok := resolveAppErrFuncName(call, ctx); ok {
		return extractAppErrConstructorLeakTargets(fnName, call.Args)
	}
	sel, isSel := call.Fun.(*ast.SelectorExpr)
	if !isSel {
		return nil, ""
	}
	return extractAppErrMethodLeakTargets(sel, call.Args, ctx, validatorVars), ""
}

func extractAppErrConstructorLeakTargets(fnName string, args []ast.Expr) ([]leakCheckTarget, string) {
	spec, ok := appErrConstructorLeakSpecs[fnName]
	if !ok {
		return nil, ""
	}
	if spec.exactArgs > 0 && len(args) != spec.exactArgs {
		return nil, ""
	}
	if spec.minArgs > 0 && len(args) < spec.minArgs {
		return nil, ""
	}
	var targets []leakCheckTarget
	if spec.safeMsgIdx >= 0 {
		targets = append(targets, leakCheckTarget{label: labelSafeMessage, expr: args[spec.safeMsgIdx]})
	}
	if spec.descIdx >= 0 {
		targets = append(targets, leakCheckTarget{label: labelViolationDesc, expr: args[spec.descIdx]})
	}
	if spec.paramsIdx >= 0 {
		targets = append(targets, leakCheckTarget{label: labelViolationParams, expr: args[spec.paramsIdx]})
	}
	var causeIdent string
	if spec.causeIdx >= 0 {
		causeIdent = extractCauseIdent(args[spec.causeIdx])
	}
	return targets, causeIdent
}

func extractAppErrMethodLeakTargets(
	sel *ast.SelectorExpr,
	args []ast.Expr,
	ctx errorRuleContext,
	validatorVars map[string]bool,
) []leakCheckTarget {
	if targets := extractValidatorMethodLeakTargets(sel, args, validatorVars); targets != nil {
		return targets
	}
	if !ctx.hasAppErrImport() {
		return nil
	}
	switch sel.Sel.Name {
	case fnWithField:
		if len(args) == 2 {
			return []leakCheckTarget{{label: labelFieldValue, expr: args[1], checkErrorValue: true}}
		}
	case fnWithViolation:
		if len(args) == 3 {
			return []leakCheckTarget{{label: labelViolationDesc, expr: args[2]}}
		}
	case fnWithViolationParams:
		if len(args) == 4 {
			return []leakCheckTarget{
				{label: labelViolationDesc, expr: args[2]},
				{label: labelViolationParams, expr: args[3]},
			}
		}
	}
	return nil
}

func extractValidatorMethodLeakTargets(
	sel *ast.SelectorExpr,
	args []ast.Expr,
	validatorVars map[string]bool,
) []leakCheckTarget {
	if !isValidatorExpr(sel.X, validatorVars) {
		return nil
	}
	switch sel.Sel.Name {
	case fnAdd:
		if len(args) == 3 {
			return []leakCheckTarget{{label: labelViolationDesc, expr: args[2]}}
		}
	case fnAddWithParams:
		if len(args) == 4 {
			return []leakCheckTarget{
				{label: labelViolationDesc, expr: args[2]},
				{label: labelViolationParams, expr: args[3]},
			}
		}
	}
	return nil
}

func checkCallInvalidInputRule(
	call *ast.CallExpr,
	ctx errorRuleContext,
	validatorVars map[string]bool,
) []Violation {
	if fnName, ok := resolveAppErrFuncName(call, ctx); ok {
		return checkConstructorInvalidInputRule(call, fnName, ctx)
	}
	sel, isSel := call.Fun.(*ast.SelectorExpr)
	if !isSel {
		return nil
	}
	return checkMethodInvalidInputRule(call, sel, ctx, validatorVars)
}

func checkConstructorInvalidInputRule(call *ast.CallExpr, fnName string, ctx errorRuleContext) []Violation {
	switch fnName {
	case "New":
		if len(call.Args) == 3 && isKindInvalidInputExpr(call.Args[0], ctx) && !isChainedWithViolation(call, ctx.parents) {
			return []Violation{newInvalidInputViolation(ctx.pf, call.Pos(), "apperr.New(apperr.KindInvalidInput, ...) must attach at least one FieldViolation (use apperr.FieldError, FieldErrorWithParams, InvalidInput, or NewValidator)")}
		}
	case "Wrap":
		if len(call.Args) == 4 && isKindInvalidInputExpr(call.Args[1], ctx) && !isChainedWithViolation(call, ctx.parents) {
			return []Violation{newInvalidInputViolation(ctx.pf, call.Pos(), "apperr.Wrap(..., apperr.KindInvalidInput, ...) must attach at least one FieldViolation (use apperr.WrapFieldError or WrapInvalidInput)")}
		}
	case "FieldError":
		if len(call.Args) == 5 {
			return checkFieldAndCodeArgs(ctx.pf, call.Pos(), "apperr.FieldError", call.Args[2], call.Args[3])
		}
	case "FieldErrorWithParams":
		if len(call.Args) == 6 {
			return checkFieldAndCodeArgs(ctx.pf, call.Pos(), "apperr.FieldErrorWithParams", call.Args[2], call.Args[3])
		}
	case fnWrapFieldError:
		if len(call.Args) == 6 {
			return checkFieldAndCodeArgs(ctx.pf, call.Pos(), "apperr.WrapFieldError", call.Args[3], call.Args[4])
		}
	}
	return nil
}

func checkMethodInvalidInputRule(
	call *ast.CallExpr,
	sel *ast.SelectorExpr,
	ctx errorRuleContext,
	validatorVars map[string]bool,
) []Violation {
	switch sel.Sel.Name {
	case fnWithViolation:
		if ctx.hasAppErrImport() && len(call.Args) == 3 {
			return checkFieldAndCodeArgs(ctx.pf, call.Pos(), fnWithViolation, call.Args[0], call.Args[1])
		}
	case fnWithViolationParams:
		if ctx.hasAppErrImport() && len(call.Args) == 4 {
			return checkFieldAndCodeArgs(ctx.pf, call.Pos(), fnWithViolationParams, call.Args[0], call.Args[1])
		}
	case fnAdd:
		if len(call.Args) == 3 && isValidatorExpr(sel.X, validatorVars) {
			return checkFieldAndCodeArgs(ctx.pf, call.Pos(), "Validator.Add", call.Args[0], call.Args[1])
		}
	case fnAddWithParams:
		if len(call.Args) == 4 && isValidatorExpr(sel.X, validatorVars) {
			return checkFieldAndCodeArgs(ctx.pf, call.Pos(), "Validator.AddWithParams", call.Args[0], call.Args[1])
		}
	}
	return nil
}

func checkFieldAndCodeArgs(pf parsedGoFile, pos token.Pos, label string, fieldArg, codeArg ast.Expr) []Violation {
	var out []Violation
	if isEmptyStringLiteral(fieldArg) {
		out = append(out, newInvalidInputViolation(pf, pos, label+" field must not be an empty string literal"))
	}
	if isEmptyStringLiteral(codeArg) {
		out = append(out, newInvalidInputViolation(pf, pos, label+" violationCode must not be an empty string literal"))
	}
	return out
}

func isKindInvalidInputExpr(expr ast.Expr, ctx errorRuleContext) bool {
	expr = unwrapParens(expr)
	switch node := expr.(type) {
	case *ast.SelectorExpr:
		pkgIdent, ok := node.X.(*ast.Ident)
		return ok && ctx.apperrAliases[pkgIdent.Name] && node.Sel.Name == "KindInvalidInput"
	case *ast.Ident:
		return ctx.inAppErrPkg && node.Name == "KindInvalidInput"
	default:
		return false
	}
}

func isChainedWithViolation(call *ast.CallExpr, parents map[ast.Node]ast.Node) bool {
	var cur ast.Node = call
	for {
		parent := parents[cur]
		if paren, ok := parent.(*ast.ParenExpr); ok {
			cur = paren
			continue
		}
		sel, ok := parent.(*ast.SelectorExpr)
		if !ok || sel.X != cur {
			return false
		}
		outerCall, ok := parents[sel].(*ast.CallExpr)
		if !ok || outerCall.Fun != sel {
			return false
		}
		switch sel.Sel.Name {
		case fnWithViolation, fnWithViolationParams:
			return true
		case "WithViolations":
			return hasNonEmptyViolationsArgs(outerCall.Args)
		case fnWithField, "WithRetryable", "WithRetryAfter":
			cur = outerCall
		default:
			return false
		}
	}
}

func hasNonEmptyViolationsArgs(args []ast.Expr) bool {
	if len(args) == 0 {
		return false
	}
	for _, arg := range args {
		if !isEmptyViolationsExpr(arg) {
			return true
		}
	}
	return false
}

func isAppErrFieldViolationLit(lit *ast.CompositeLit, ctx errorRuleContext) bool {
	if lit.Type != nil {
		return isAppErrNamedType(lit.Type, "FieldViolation", ctx)
	}
	parent, ok := ctx.parents[lit].(*ast.CompositeLit)
	if !ok || parent.Type == nil {
		return false
	}
	arr, ok := parent.Type.(*ast.ArrayType)
	return ok && isAppErrNamedType(arr.Elt, "FieldViolation", ctx)
}

func isAppErrErrorLit(lit *ast.CompositeLit, ctx errorRuleContext) bool {
	return lit.Type != nil && isAppErrNamedType(lit.Type, "Error", ctx)
}

func isAppErrNamedType(expr ast.Expr, typeName string, ctx errorRuleContext) bool {
	if expr == nil {
		return false
	}
	switch t := expr.(type) {
	case *ast.SelectorExpr:
		pkgIdent, ok := t.X.(*ast.Ident)
		return ok && ctx.apperrAliases[pkgIdent.Name] && t.Sel.Name == typeName
	case *ast.Ident:
		return ctx.inAppErrPkg && t.Name == typeName
	default:
		return false
	}
}

func enclosingWrapCauseIdent(node ast.Node, ctx errorRuleContext) string {
	for cur := ctx.parents[node]; cur != nil; cur = ctx.parents[cur] {
		call, ok := cur.(*ast.CallExpr)
		if !ok {
			continue
		}
		fnName, isAppErr := resolveAppErrFuncName(call, ctx)
		if isAppErr && (fnName == fnWrapInvalidInput || fnName == fnWrapFieldError) && len(call.Args) >= 1 {
			return extractCauseIdent(call.Args[0])
		}
	}
	return ""
}

func checkFieldViolationLitLeaks(
	lit *ast.CompositeLit,
	causeIdent string,
	ctx errorRuleContext,
	errorVars map[string]bool,
	localExprs map[string]ast.Expr,
) []Violation {
	descExpr, paramsExpr := extractFieldViolationContentExprs(lit)
	var out []Violation
	for _, target := range []leakCheckTarget{
		{label: "FieldViolation.Description", expr: descExpr},
		{label: "FieldViolation.Params", expr: paramsExpr},
	} {
		if target.expr == nil {
			continue
		}
		if reason, leaked := exprLeaksErrorDetail(target.expr, causeIdent, errorVars, localExprs, ctx.fmtAliases, 0); leaked {
			out = append(out, Violation{
				Rule:    ruleNoErrorLeakInAppErr,
				File:    ctx.pf.relPath,
				Line:    ctx.pf.fset.Position(lit.Pos()).Line,
				Message: fmt.Sprintf("apperr %s must not include internal error text (%s)", target.label, reason),
			})
		}
	}
	return out
}

func extractFieldViolationContentExprs(lit *ast.CompositeLit) (ast.Expr, ast.Expr) {
	if len(lit.Elts) == 0 {
		return nil, nil
	}
	var descExpr, paramsExpr ast.Expr
	if _, isKeyed := lit.Elts[0].(*ast.KeyValueExpr); isKeyed {
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			switch key.Name {
			case "Description":
				descExpr = kv.Value
			case "Params":
				paramsExpr = kv.Value
			}
		}
		return descExpr, paramsExpr
	}
	if len(lit.Elts) > 2 {
		descExpr = lit.Elts[2]
	}
	if len(lit.Elts) > 3 {
		paramsExpr = lit.Elts[3]
	}
	return descExpr, paramsExpr
}

func checkFieldViolationLitRequired(lit *ast.CompositeLit, ctx errorRuleContext) []Violation {
	fieldExpr, codeExpr := extractFieldViolationIdentityExprs(lit)
	var out []Violation
	if fieldExpr == nil || isEmptyStringLiteral(fieldExpr) {
		out = append(out, newInvalidInputViolation(ctx.pf, lit.Pos(), "apperr.FieldViolation must specify a non-empty Field"))
	}
	if codeExpr == nil || isEmptyStringLiteral(codeExpr) {
		out = append(out, newInvalidInputViolation(ctx.pf, lit.Pos(), "apperr.FieldViolation must specify a non-empty Code"))
	}
	return out
}

func extractFieldViolationIdentityExprs(lit *ast.CompositeLit) (ast.Expr, ast.Expr) {
	if len(lit.Elts) == 0 {
		return nil, nil
	}
	var fieldExpr, codeExpr ast.Expr
	if _, isKeyed := lit.Elts[0].(*ast.KeyValueExpr); isKeyed {
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			switch key.Name {
			case "Field":
				fieldExpr = kv.Value
			case "Code":
				codeExpr = kv.Value
			}
		}
		return fieldExpr, codeExpr
	}
	fieldExpr = lit.Elts[0]
	if len(lit.Elts) > 1 {
		codeExpr = lit.Elts[1]
	}
	return fieldExpr, codeExpr
}

func checkErrorLitInvalidInput(lit *ast.CompositeLit, ctx errorRuleContext) []Violation {
	var isInvalid bool
	var violationsExpr ast.Expr
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Kind":
			isInvalid = isKindInvalidInputExpr(kv.Value, ctx)
		case "Violations":
			violationsExpr = kv.Value
		}
	}
	if !isInvalid {
		return nil
	}
	if isEmptyViolationsExpr(violationsExpr) {
		return []Violation{newInvalidInputViolation(ctx.pf, lit.Pos(), "apperr.Error with KindInvalidInput must populate non-empty Violations")}
	}
	return nil
}

func isEmptyViolationsExpr(expr ast.Expr) bool {
	if expr == nil {
		return true
	}
	switch node := unwrapParens(expr).(type) {
	case *ast.Ident:
		return node.Name == "nil"
	case *ast.CompositeLit:
		return len(node.Elts) == 0
	default:
		return false
	}
}

func isEmptyStringLiteral(expr ast.Expr) bool {
	lit, ok := unwrapParens(expr).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	s, err := strconv.Unquote(lit.Value)
	return err == nil && strings.TrimSpace(s) == ""
}

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

func newInvalidInputViolation(pf parsedGoFile, pos token.Pos, msg string) Violation {
	return Violation{
		Rule:    ruleInvalidInputRequiresViolation,
		File:    pf.relPath,
		Line:    pf.fset.Position(pos).Line,
		Message: msg,
	}
}

func targetLeaksErrorDetail(
	target leakCheckTarget,
	causeIdent string,
	errorVars map[string]bool,
	localExprs map[string]ast.Expr,
	fmtAliases map[string]bool,
) (string, bool) {
	if reason, leaked := exprLeaksErrorDetail(target.expr, causeIdent, errorVars, localExprs, fmtAliases, 0); leaked {
		return reason, true
	}
	if target.checkErrorValue {
		if errName, isErr := exprReferencesError(target.expr, causeIdent, errorVars); isErr {
			return fmt.Sprintf("error value %q", errName), true
		}
	}
	return "", false
}

func exprLeaksErrorDetail(
	expr ast.Expr,
	causeIdent string,
	errorVars map[string]bool,
	localExprs map[string]ast.Expr,
	fmtAliases map[string]bool,
	depth int,
) (string, bool) {
	if expr == nil || depth > 4 {
		return "", false
	}

	var reason string
	var leaked bool

	ast.Inspect(expr, func(n ast.Node) bool {
		if leaked || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			if subReason, subLeaked := callExprLeaksError(node, causeIdent, errorVars, fmtAliases); subLeaked {
				reason = subReason
				leaked = true
				return false
			}
		case *ast.Ident:
			if rhs, hasRHS := localExprs[node.Name]; hasRHS && rhs != expr {
				if subReason, subLeaked := exprLeaksErrorDetail(rhs, causeIdent, errorVars, localExprs, fmtAliases, depth+1); subLeaked {
					reason = fmt.Sprintf("via %q: %s", node.Name, subReason)
					leaked = true
					return false
				}
			}
		}
		return true
	})

	return reason, leaked
}

func callExprLeaksError(
	node *ast.CallExpr,
	causeIdent string,
	errorVars, fmtAliases map[string]bool,
) (string, bool) {
	sel, isSel := node.Fun.(*ast.SelectorExpr)
	if !isSel {
		return "", false
	}
	if sel.Sel.Name == "Error" && len(node.Args) == 0 {
		return ".Error() call", true
	}
	pkgIdent, isID := sel.X.(*ast.Ident)
	if !isID || !fmtAliases[pkgIdent.Name] {
		return "", false
	}
	var startIdx int
	switch sel.Sel.Name {
	case "Sprintf", "Append", "Appendln":
		startIdx = 1
	case "Appendf":
		startIdx = 2
	case "Sprint", "Sprintln":
		startIdx = 0
	default:
		return "", false
	}
	for i := startIdx; i < len(node.Args); i++ {
		if errName, isErrArg := exprReferencesError(node.Args[i], causeIdent, errorVars); isErrArg {
			return fmt.Sprintf("%s.%s formatting error %q", pkgIdent.Name, sel.Sel.Name, errName), true
		}
	}
	return "", false
}

func exprReferencesError(expr ast.Expr, causeIdent string, errorVars map[string]bool) (string, bool) {
	var found string
	ast.Inspect(expr, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" && len(node.Args) == 0 {
				found = ".Error()"
				return false
			}
			// Do not flag scalar helper calls like strconv.Itoa(...) unless an identifier inside is only checked directly;
			// skip inspecting arguments of non-Error calls such as len(errs).
			return false
		case *ast.SelectorExpr:
			// e.g. myStruct.err is flagged, whereas err.Code is a string field.
			if isErrorIdentName(node.Sel.Name) {
				found = node.Sel.Name
			}
			return false
		case *ast.Ident:
			if (causeIdent != "" && node.Name == causeIdent) || errorVars[node.Name] || isErrorIdentName(node.Name) {
				found = node.Name
				return false
			}
		}
		return true
	})
	return found, found != ""
}

func isErrorIdentName(name string) bool {
	tokens := SplitIdentifierTokens(name)
	return slices.Contains(tokens, "err") || slices.Contains(tokens, "error") || slices.Contains(tokens, "cause")
}
