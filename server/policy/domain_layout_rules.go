package policy

import (
	"fmt"
	"go/ast"
	"go/token"
	"path"
	"strconv"
	"strings"
)

const (
	osExecImportPath       = "os/exec"
	execCommandFunc        = "Command"
	execCommandContextFunc = "CommandContext"
	execLookPathFunc       = "LookPath"

	ruleIntegrationTestOnly         = "rule_integration_test_only"
	ruleNoDockerInTests             = "rule_no_docker_in_tests"
	ruleDomainRootNoInternalExports = "rule_g_domain_root_no_internal_exports"
	ruleCrossDomainDBTx             = "rule5_no_cross_domain_db_tx"
)

var forbiddenCrossDomainDBTypes = map[string]bool{
	"Tx":                true,
	"GlobalTx":          true,
	"WriteTx":           true,
	"Reader":            true,
	"GlobalReader":      true,
	"GlobalExec":        true,
	"ScopedReader":      true,
	"GlobalHandle":      true,
	"Pool":              true,
	"TenantTransactor":  true,
	"GlobalTransactor":  true,
	"GlobalReadRunner":  true,
	"GlobalReadPool":    true,
	"ActorReadRunner":   true,
	"Transactor":        true,
	"SystemReadRunner":  true,
	"CrossTenantReader": true,
}

// --- Domain Layout Guardrails ---

func checkRuleIntegrationTestOnly(pf parsedGoFile, rules Rules) []Violation {
	_, rel, ok := domainRelPathFromFile(pf.relPath, rules.Module)
	if !ok || !strings.HasPrefix(rel, "internal/integration/") || strings.HasSuffix(pf.relPath, "_test.go") {
		return nil
	}
	return []Violation{{
		Rule:    ruleIntegrationTestOnly,
		File:    pf.relPath,
		Line:    1,
		Message: "server/domains/<domain>/internal/integration/ may contain only *_test.go files",
	}}
}

func checkRuleNoDockerInTests(pf parsedGoFile, rules Rules) []Violation {
	if !isDockerForbiddenFile(pf.relPath, rules) {
		return nil
	}

	aliases, hasDot := collectOSExecImportBindings(pf.astFile)
	if len(aliases) == 0 && !hasDot {
		return nil
	}

	var nonDotIdents map[*ast.Ident]bool
	if hasDot {
		nonDotIdents = collectNonDotReferenceIdents(pf.astFile)
	}
	constStrings := collectFileStringConstants(pf.astFile)

	var out []Violation
	ast.Inspect(pf.astFile, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fnName, matched := matchOSExecCommandCall(call.Fun, aliases, hasDot, nonDotIdents)
		if !matched {
			return true
		}
		argIdx := 0
		if fnName == execCommandContextFunc {
			argIdx = 1
		}
		if len(call.Args) <= argIdx {
			return true
		}
		cmdName, ok := resolveStringExpr(call.Args[argIdx], constStrings)
		if !ok || !isDockerBinaryName(cmdName) {
			return true
		}
		out = append(out, Violation{
			Rule:    ruleNoDockerInTests,
			File:    pf.relPath,
			Line:    pf.fset.Position(call.Pos()).Line,
			Message: fmt.Sprintf("test/runtime file %q must not invoke docker via os/exec.%s (use external MEMOH_TEST_* infrastructure via dbtest/redistest instead)", pf.relPath, fnName),
		})
		return true
	})
	return out
}

func isDockerForbiddenFile(relPath string, rules Rules) bool {
	if strings.HasSuffix(relPath, "_test.go") {
		return true
	}
	if strings.HasPrefix(relPath, "server/domains/") ||
		strings.HasPrefix(relPath, "server/kernel/") ||
		strings.HasPrefix(relPath, "server/bootstrap/") ||
		strings.HasPrefix(relPath, "server/e2e/") {
		return true
	}
	return inAnyDir(relPath, rules.NoDockerDirs)
}

func collectOSExecImportBindings(file *ast.File) (map[string]bool, bool) {
	aliases := make(map[string]bool)
	hasDot := false
	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || pkgPath != osExecImportPath {
			continue
		}
		if imp.Name == nil {
			aliases["exec"] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
			continue
		case ".":
			hasDot = true
		default:
			aliases[imp.Name.Name] = true
		}
	}
	return aliases, hasDot
}

func isOSExecDockerFuncName(name string) bool {
	return name == execCommandFunc || name == execCommandContextFunc || name == execLookPathFunc
}

func matchOSExecCommandCall(
	fun ast.Expr,
	aliases map[string]bool,
	hasDot bool,
	nonDotIdents map[*ast.Ident]bool,
) (string, bool) {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		id, ok := f.X.(*ast.Ident)
		if !ok || !aliases[id.Name] {
			return "", false
		}
		if isOSExecDockerFuncName(f.Sel.Name) {
			return f.Sel.Name, true
		}
	case *ast.Ident:
		if hasDot && !nonDotIdents[f] && isOSExecDockerFuncName(f.Name) {
			return f.Name, true
		}
	}
	return "", false
}

func collectFileStringConstants(file *ast.File) map[string]string {
	consts := make(map[string]string)
	ast.Inspect(file, func(n ast.Node) bool {
		gd, ok := n.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			return true
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					break
				}
				if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if unq, err := strconv.Unquote(lit.Value); err == nil {
						consts[name.Name] = unq
					}
				}
			}
		}
		return true
	})
	return consts
}

func resolveStringExpr(expr ast.Expr, constStrings map[string]string) (string, bool) {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		unq, err := strconv.Unquote(e.Value)
		if err != nil {
			return "", false
		}
		return unq, true
	case *ast.Ident:
		val, ok := constStrings[e.Name]
		return val, ok
	default:
		return "", false
	}
}

func isDockerBinaryName(raw string) bool {
	normalized := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/")))
	if normalized == "" {
		return false
	}
	base := path.Base(normalized)
	return base == "docker" || base == "docker.exe" || base == "docker-compose" || base == "docker-compose.exe"
}

func checkRuleGDomainRootNoInternalExports(pf parsedGoFile, rules Rules) []Violation {
	if !isDomainModuleGoFile(pf.relPath, rules.Module) {
		return nil
	}
	internalAliases, dotViolations := collectInternalImportAliases(pf)
	out := dotViolations
	if len(internalAliases) == 0 {
		return out
	}

	for _, decl := range pf.astFile.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			out = append(out, checkGenDeclInternalExports(pf, d, internalAliases)...)
		case *ast.FuncDecl:
			out = append(out, checkFuncDeclInternalExports(pf, d, internalAliases)...)
		}
	}
	return out
}

func collectInternalImportAliases(pf parsedGoFile) (map[string]string, []Violation) {
	aliases := make(map[string]string)
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !isInternalImportPath(pkgPath) {
			continue
		}
		if imp.Name != nil {
			switch imp.Name.Name {
			case "_":
				continue
			case ".":
				out = append(out, Violation{
					Rule:    ruleDomainRootNoInternalExports,
					File:    pf.relPath,
					Line:    pf.fset.Position(imp.Pos()).Line,
					Message: fmt.Sprintf("domain root must not dot-import internal package %q", pkgPath),
				})
				continue
			default:
				aliases[imp.Name.Name] = pkgPath
				continue
			}
		}
		aliases[path.Base(pkgPath)] = pkgPath
	}
	return aliases, out
}

func checkGenDeclInternalExports(pf parsedGoFile, decl *ast.GenDecl, internalAliases map[string]string) []Violation {
	var out []Violation
	for _, spec := range decl.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if !s.Name.IsExported() {
				continue
			}
			out = append(out, checkTypeSpecInternalExports(pf, s, internalAliases)...)
		case *ast.ValueSpec:
			out = append(out, checkValueSpecInternalExports(pf, s, internalAliases)...)
		}
	}
	return out
}

func checkTypeSpecInternalExports(pf parsedGoFile, ts *ast.TypeSpec, internalAliases map[string]string) []Violation {
	var out []Violation
	if ts.TypeParams != nil {
		out = append(out, findInternalSelectorRefs(pf, ts.TypeParams, internalAliases, "type "+ts.Name.Name)...)
	}
	switch def := ts.Type.(type) {
	case *ast.StructType:
		out = append(out, checkExportedFieldListInternalRefs(pf, def.Fields, internalAliases, "field "+ts.Name.Name)...)
	case *ast.InterfaceType:
		out = append(out, checkExportedFieldListInternalRefs(pf, def.Methods, internalAliases, "interface "+ts.Name.Name)...)
	default:
		out = append(out, findInternalSelectorRefs(pf, ts.Type, internalAliases, "type "+ts.Name.Name)...)
	}
	return out
}

func checkExportedFieldListInternalRefs(pf parsedGoFile, fl *ast.FieldList, internalAliases map[string]string, prefix string) []Violation {
	if fl == nil {
		return nil
	}
	var out []Violation
	for _, field := range fl.List {
		if len(field.Names) == 0 {
			out = append(out, findInternalSelectorRefs(pf, field.Type, internalAliases, prefix)...)
			continue
		}
		for _, name := range field.Names {
			if name.IsExported() {
				out = append(out, findInternalSelectorRefs(pf, field.Type, internalAliases, prefix+"."+name.Name)...)
			}
		}
	}
	return out
}

func checkValueSpecInternalExports(pf parsedGoFile, vs *ast.ValueSpec, internalAliases map[string]string) []Violation {
	var out []Violation
	anyExported := false
	for i, name := range vs.Names {
		if !name.IsExported() {
			continue
		}
		anyExported = true
		if i < len(vs.Values) {
			out = append(out, findInternalSelectorRefs(pf, vs.Values[i], internalAliases, "value "+name.Name)...)
		}
	}
	if anyExported && vs.Type != nil {
		out = append(out, findInternalSelectorRefs(pf, vs.Type, internalAliases, "value "+vs.Names[0].Name)...)
	}
	return out
}

func checkFuncDeclInternalExports(pf parsedGoFile, fn *ast.FuncDecl, internalAliases map[string]string) []Violation {
	if fn.Name == nil || !fn.Name.IsExported() || fn.Type == nil {
		return nil
	}
	label := "func " + fn.Name.Name
	if fn.Recv != nil {
		recvName := receiverStructName(fn.Recv)
		if recvName == "" || !ast.IsExported(recvName) {
			return nil
		}
		label = "method " + recvName + "." + fn.Name.Name
	}
	return findInternalSelectorRefs(pf, fn.Type, internalAliases, label)
}

func findInternalSelectorRefs(pf parsedGoFile, node ast.Node, internalAliases map[string]string, label string) []Violation {
	if node == nil {
		return nil
	}
	var out []Violation
	ast.Inspect(node, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		pkgPath, isInternal := internalAliases[id.Name]
		if !isInternal {
			return true
		}
		out = append(out, Violation{
			Rule:    ruleDomainRootNoInternalExports,
			File:    pf.relPath,
			Line:    pf.fset.Position(sel.Pos()).Line,
			Message: fmt.Sprintf("exported %s in domain root must not reference internal package %q (%s.%s)", label, pkgPath, id.Name, sel.Sel.Name),
		})
		return true
	})
	return out
}

// --- Rule 5: No cross-domain DB transactions in public/ or exported Module methods ---

func resolveImportAliases(f *ast.File, targetImportPath, defaultAlias string) map[string]bool {
	aliases := map[string]bool{}
	imported := false
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != targetImportPath {
			continue
		}
		imported = true
		if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
			aliases[imp.Name.Name] = true
		} else {
			aliases[defaultAlias] = true
		}
	}
	if !imported {
		// Fallback for minimal AST snippets that omit explicit import declarations.
		aliases[defaultAlias] = true
	}
	return aliases
}

func checkRule5NoCrossDomainDBTx(pf parsedGoFile, rules Rules) []Violation {
	_, rel, isDomain := domainRelPathFromFile(pf.relPath, rules.Module)
	isPublic := isDomain && strings.HasPrefix(rel, "public/") && strings.HasSuffix(rel, ".go")
	isModuleFile := isDomainModuleGoFile(pf.relPath, rules.Module)
	if !isPublic && !isModuleFile {
		return nil
	}

	dbAliases := resolveImportAliases(pf.astFile, dbImportPath, "db")
	var out []Violation
	if isPublic {
		out = append(out, checkPublicCrossDomainDBTx(pf, dbAliases)...)
	}
	if isModuleFile {
		out = append(out, checkModuleCrossDomainDBTx(pf, dbAliases)...)
	}
	return out
}

func checkPublicCrossDomainDBTx(pf parsedGoFile, dbAliases map[string]bool) []Violation {
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !packageWithin(pkgPath, dbImportPath) {
			continue
		}
		out = append(out, Violation{
			Rule:    ruleCrossDomainDBTx,
			File:    pf.relPath,
			Line:    pf.fset.Position(imp.Pos()).Line,
			Message: fmt.Sprintf("public contract %q must not import %q", pf.relPath, pkgPath),
		})
	}
	ast.Inspect(pf.astFile, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && dbAliases[id.Name] && forbiddenCrossDomainDBTypes[sel.Sel.Name] {
			out = append(out, Violation{
				Rule:    ruleCrossDomainDBTx,
				File:    pf.relPath,
				Line:    pf.fset.Position(sel.Pos()).Line,
				Message: fmt.Sprintf("public contract %q must not reference %s.%s", pf.relPath, id.Name, sel.Sel.Name),
			})
		}
		return true
	})
	return out
}

func checkModuleCrossDomainDBTx(pf parsedGoFile, dbAliases map[string]bool) []Violation {
	var out []Violation
	for _, decl := range pf.astFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Name == nil || !fn.Name.IsExported() || receiverStructName(fn.Recv) != "Module" {
			continue
		}
		for _, fl := range []*ast.FieldList{fn.Type.Params, fn.Type.Results} {
			if fl == nil {
				continue
			}
			ast.Inspect(fl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && dbAliases[id.Name] && forbiddenCrossDomainDBTypes[sel.Sel.Name] {
					out = append(out, Violation{
						Rule:    ruleCrossDomainDBTx,
						File:    pf.relPath,
						Line:    pf.fset.Position(sel.Pos()).Line,
						Message: fmt.Sprintf("exported Module method %s must not accept/return %s.%s", fn.Name.Name, id.Name, sel.Sel.Name),
					})
				}
				return true
			})
		}
	}
	return out
}

func isDomainModuleGoFile(relPath, module string) bool {
	_, rel, ok := domainRelPathFromFile(relPath, module)
	if !ok || strings.Contains(rel, "/") {
		return false
	}
	return strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go")
}

func receiverStructName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	t := recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}
