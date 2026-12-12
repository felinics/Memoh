package policy

import (
	"fmt"
	"go/ast"
	"path"
	"strconv"
	"strings"
)

const (
	ruleServiceRootNoFiles          = "rule_a_service_root_no_files"
	ruleServiceNoConfig             = "rule_b_service_no_config"
	ruleIntegrationTestOnly         = "rule_integration_test_only"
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
	"TeamTransactor":    true,
	"GlobalTransactor":  true,
	"GlobalReadRunner":  true,
	"GlobalReadPool":    true,
	"ActorReadRunner":   true,
	"Transactor":        true,
	"SystemReadRunner":  true,
	"CrossTenantReader": true,
}

// --- Rule A / B / G: Uniform Orthogonal Domain Layout Guardrails ---

func checkRuleAServiceRootNoFiles(pf parsedGoFile, rules Rules) []Violation {
	_, rel, ok := domainRelPathFromFile(pf.relPath, rules.Module)
	if !ok || strings.HasSuffix(pf.relPath, "_test.go") {
		return nil
	}
	rest, found := strings.CutPrefix(rel, "internal/service/")
	if !found || rest == "" || strings.Contains(rest, "/") {
		return nil
	}
	return []Violation{{
		Rule:    ruleServiceRootNoFiles,
		File:    pf.relPath,
		Line:    1,
		Message: "non-test Go files must not live directly in internal/service/ root; place services in subpackages under internal/service/<feature>/",
	}}
}

func checkRuleBServiceNoConfigFile(pf parsedGoFile, rules Rules) []Violation {
	_, rel, ok := domainRelPathFromFile(pf.relPath, rules.Module)
	if !ok || !strings.HasPrefix(rel, "internal/service/") || path.Base(rel) != "config.go" {
		return nil
	}
	return []Violation{{
		Rule:    ruleServiceNoConfig,
		File:    pf.relPath,
		Line:    1,
		Message: "internal/service/ packages must not define config.go; keep configuration in domain root config.go",
	}}
}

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
