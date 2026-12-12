package policy

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strings"
)

var txTypeNames = []string{
	"Tx",
	"GlobalTx",
	"WriteTx",
	"GlobalHandle",
	"Reader",
	"GlobalReader",
	"GlobalExec",
	"ScopedReader",
	"DBTX",
	"Pool",
	"pgx.Tx",
	"pgxpool.Pool",
	"sql.Tx",
	"sql.DB",
}

// --- Rule 2: No transaction/pool handles smuggled in context.WithValue ---

func collectPackageDeclarations(
	f *ast.File,
	relDir string,
	structFields map[string]map[string]map[string]string,
	varTypes map[string]map[string]string,
) {
	if structFields[relDir] == nil {
		structFields[relDir] = make(map[string]map[string]string)
	}
	if varTypes[relDir] == nil {
		varTypes[relDir] = make(map[string]string)
	}

	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				collectStructFieldTypes(s, structFields[relDir])
			case *ast.ValueSpec:
				collectValueSpecTypes(s, varTypes[relDir])
			}
		}
	}
}

func collectStructFieldTypes(s *ast.TypeSpec, dst map[string]map[string]string) {
	st, ok := s.Type.(*ast.StructType)
	if !ok || st.Fields == nil {
		return
	}
	if dst[s.Name.Name] == nil {
		dst[s.Name.Name] = make(map[string]string)
	}
	for _, field := range st.Fields.List {
		tStr := exprTypeString(field.Type)
		for _, name := range field.Names {
			dst[s.Name.Name][name.Name] = tStr
		}
	}
}

func collectValueSpecTypes(s *ast.ValueSpec, dst map[string]string) {
	tStr := exprTypeString(s.Type)
	if tStr == "" {
		return
	}
	for _, name := range s.Names {
		dst[name.Name] = tStr
	}
}

func checkRule2NoTxInContext(pf parsedGoFile, structFields map[string]map[string]string, pkgVars map[string]string) []Violation {
	ctxAliases := resolveImportAliases(pf.astFile, "context", "context")
	var out []Violation

	for _, decl := range pf.astFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		out = append(out, inspectContextFunc(pf, fn, ctxAliases, structFields, pkgVars)...)
	}
	return out
}

func inspectContextFunc(
	pf parsedGoFile,
	fn *ast.FuncDecl,
	ctxAliases map[string]bool,
	structFields map[string]map[string]string,
	pkgVars map[string]string,
) []Violation {
	localTypes := maps.Clone(pkgVars)
	if localTypes == nil {
		localTypes = make(map[string]string)
	}
	recordFieldListTypes(fn.Recv, localTypes)
	if fn.Type != nil {
		recordFieldListTypes(fn.Type.Params, localTypes)
		recordFieldListTypes(fn.Type.Results, localTypes)
	}

	var out []Violation
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.FuncLit:
			recordFieldListTypes(stmt.Type.Params, localTypes)
			recordFieldListTypes(stmt.Type.Results, localTypes)
		case *ast.ValueSpec:
			recordContextValueSpec(stmt, localTypes, structFields)
		case *ast.AssignStmt:
			recordContextAssignStmt(stmt, localTypes, structFields)
		case *ast.CallExpr:
			if v, ok := checkContextWithValueCall(pf, stmt, ctxAliases, localTypes, structFields); ok {
				out = append(out, v)
			}
		}
		return true
	})
	return out
}

func recordContextValueSpec(stmt *ast.ValueSpec, localTypes map[string]string, structFields map[string]map[string]string) {
	tStr := exprTypeString(stmt.Type)
	for i, name := range stmt.Names {
		if tStr != "" {
			localTypes[name.Name] = tStr
		} else if i < len(stmt.Values) {
			if inferred := inferExprTxType(stmt.Values[i], localTypes, structFields); inferred != "" {
				localTypes[name.Name] = inferred
			}
		}
	}
}

func recordContextAssignStmt(stmt *ast.AssignStmt, localTypes map[string]string, structFields map[string]map[string]string) {
	if len(stmt.Rhs) != 1 || (len(stmt.Lhs) != 1 && len(stmt.Lhs) != 2) {
		return
	}
	if id, ok := stmt.Lhs[0].(*ast.Ident); ok {
		if inferred := inferExprTxType(stmt.Rhs[0], localTypes, structFields); inferred != "" {
			localTypes[id.Name] = inferred
		}
	}
}

func checkContextWithValueCall(
	pf parsedGoFile,
	call *ast.CallExpr,
	ctxAliases map[string]bool,
	localTypes map[string]string,
	structFields map[string]map[string]string,
) (Violation, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "WithValue" || len(call.Args) != 3 {
		return Violation{}, false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok || !ctxAliases[pkgIdent.Name] {
		return Violation{}, false
	}
	reason, bad := isTxOrPoolValueExpr(call.Args[2], localTypes, structFields)
	if !bad {
		return Violation{}, false
	}
	return Violation{
		Rule:    "rule2_no_ctx_tx",
		File:    pf.relPath,
		Line:    pf.fset.Position(call.Pos()).Line,
		Message: fmt.Sprintf("context.WithValue must not store transaction or pool handle (%s)", reason),
	}, true
}

func recordFieldListTypes(fl *ast.FieldList, dst map[string]string) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		tStr := exprTypeString(field.Type)
		for _, name := range field.Names {
			dst[name.Name] = tStr
		}
	}
}

func isTxOrPoolValueExpr(expr ast.Expr, localTypes map[string]string, structFields map[string]map[string]string) (string, bool) {
	if inferred := inferExprTxType(expr, localTypes, structFields); inferred != "" && isForbiddenTxType(inferred) {
		return inferred, true
	}
	switch e := unwrapParensAndAddr(expr).(type) {
	case *ast.Ident:
		if isTxOrPoolIdentName(e.Name) {
			return e.Name, true
		}
	case *ast.SelectorExpr:
		if isTxOrPoolIdentName(e.Sel.Name) {
			return e.Sel.Name, true
		}
	}
	return "", false
}

func inferExprTxType(expr ast.Expr, localTypes map[string]string, structFields map[string]map[string]string) string {
	switch e := unwrapParensAndAddr(expr).(type) {
	case *ast.Ident:
		return localTypes[e.Name]
	case *ast.SelectorExpr:
		if recvType := inferExprTxType(e.X, localTypes, structFields); recvType != "" {
			if _, after, ok := strings.Cut(recvType, "."); ok {
				recvType = after
			}
			if fields := structFields[recvType]; fields != nil {
				if ft := fields[e.Sel.Name]; ft != "" {
					return ft
				}
			}
		}
		return ""
	case *ast.CompositeLit:
		return exprTypeString(e.Type)
	case *ast.TypeAssertExpr:
		return exprTypeString(e.Type)
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
			switch sel.Sel.Name {
			case "Begin", "BeginTx", "UnwrapTx", "UnwrapGlobalTx", "UnwrapWriteTx", "UnwrapWriteTxOrFake", "UnwrapScopedReaderTx":
				return "pgx.Tx"
			case "UnwrapReader", "UnwrapGlobalReader", "UnwrapActiveGlobalTx", "UnwrapGlobalExec":
				return "DBTX"
			case "RawPool":
				return "pgxpool.Pool"
			}
		}
	}
	return ""
}

func unwrapParensAndAddr(expr ast.Expr) ast.Expr {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.UnaryExpr:
			if e.Op == token.AND || e.Op == token.MUL {
				expr = e.X
				continue
			}
			return expr
		default:
			return expr
		}
	}
}

func exprTypeString(expr ast.Expr) string {
	if expr == nil {
		return ""
	}
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return exprTypeString(e.X)
	case *ast.SelectorExpr:
		if x := exprTypeString(e.X); x != "" {
			return x + "." + e.Sel.Name
		}
		return e.Sel.Name
	case *ast.IndexExpr:
		return exprTypeString(e.X)
	case *ast.IndexListExpr:
		return exprTypeString(e.X)
	default:
		return ""
	}
}

func isForbiddenTxType(typeStr string) bool {
	if slices.Contains(txTypeNames, typeStr) {
		return true
	}
	base := typeStr
	if _, after, ok := strings.Cut(typeStr, "."); ok {
		base = after
	}
	return slices.Contains(txTypeNames, base)
}

func isTxOrPoolIdentName(name string) bool {
	tokens := SplitIdentifierTokens(name)
	return slices.Contains(tokens, "tx") || slices.Contains(tokens, "pool")
}
