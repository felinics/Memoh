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

	dbTypeTx           = "Tx"
	dbTypeGlobalTx     = "GlobalTx"
	dbTypeWriteTx      = "WriteTx"
	dbTypeReader       = "Reader"
	dbTypeScopedReader = "ScopedReader"
)

var forbiddenCrossDomainDBTypes = map[string]bool{
	dbTypeTx:            true,
	dbTypeGlobalTx:      true,
	dbTypeWriteTx:       true,
	dbTypeReader:        true,
	"GlobalReader":      true,
	"GlobalExec":        true,
	dbTypeScopedReader:  true,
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

var forbiddenDependencyTxTypes = map[string]bool{
	dbTypeTx:           true,
	dbTypeGlobalTx:     true,
	dbTypeWriteTx:      true,
	dbTypeReader:       true,
	dbTypeScopedReader: true,
}

type pkgDBTypeIndex struct {
	decls   map[string]pkgTypeDecl
	methods map[string][]pkgMethodDecl
}

type pkgTypeDecl struct {
	spec      *ast.TypeSpec
	dbAliases map[string]bool
	dbDot     bool
}

type pkgMethodDecl struct {
	fn        *ast.FuncDecl
	dbAliases map[string]bool
	dbDot     bool
}

type dbTypeHit struct {
	pos token.Pos
	ref string
	via []string
}

type dbTypeWalker struct {
	idx       *pkgDBTypeIndex
	forbidden map[string]bool
	seenHits  map[string]bool
	hits      []dbTypeHit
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

// --- Rule 5: No cross-domain DB transactions in public/ or exported domain root APIs ---

func resolveImportAliases(f *ast.File, targetImportPath, defaultAlias string) map[string]bool {
	aliases, _ := resolveImportBindings(f, targetImportPath, defaultAlias)
	return aliases
}

func resolveImportBindings(f *ast.File, targetImportPath, defaultAlias string) (map[string]bool, bool) {
	aliases := map[string]bool{}
	imported := false
	hasDot := false
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != targetImportPath {
			continue
		}
		imported = true
		if imp.Name == nil {
			aliases[defaultAlias] = true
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
	if !imported && len(f.Imports) == 0 {
		// Fallback for minimal AST snippets that omit explicit import declarations.
		aliases[defaultAlias] = true
	}
	return aliases, hasDot
}

func collectPackageDBTypes(pf parsedGoFile, rules Rules, out map[string]*pkgDBTypeIndex) {
	if strings.HasSuffix(pf.relPath, "_test.go") {
		return
	}
	_, rel, isDomain := domainRelPathFromFile(pf.relPath, rules.Module)
	isPublic := isDomain && strings.HasPrefix(rel, "public/") && strings.HasSuffix(rel, ".go")
	isModuleFile := isDomainModuleGoFile(pf.relPath, rules.Module)
	if !isPublic && !isModuleFile {
		return
	}

	idx := out[pf.relDir]
	if idx == nil {
		idx = &pkgDBTypeIndex{
			decls:   make(map[string]pkgTypeDecl),
			methods: make(map[string][]pkgMethodDecl),
		}
		out[pf.relDir] = idx
	}
	dbAliases, dbDot := resolveImportBindings(pf.astFile, dbImportPath, "db")
	for _, decl := range pf.astFile.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			collectGenDeclDBTypes(d, dbAliases, dbDot, idx)
		case *ast.FuncDecl:
			collectMethodDeclDBTypes(d, dbAliases, dbDot, idx)
		}
	}
}

func collectGenDeclDBTypes(decl *ast.GenDecl, dbAliases map[string]bool, dbDot bool, idx *pkgDBTypeIndex) {
	if decl.Tok != token.TYPE {
		return
	}
	for _, spec := range decl.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Name == nil {
			continue
		}
		idx.decls[ts.Name.Name] = pkgTypeDecl{
			spec:      ts,
			dbAliases: dbAliases,
			dbDot:     dbDot,
		}
	}
}

func collectMethodDeclDBTypes(fn *ast.FuncDecl, dbAliases map[string]bool, dbDot bool, idx *pkgDBTypeIndex) {
	if fn.Recv == nil || fn.Name == nil || !fn.Name.IsExported() || fn.Type == nil {
		return
	}
	recv := receiverStructName(fn.Recv)
	if recv == "" {
		return
	}
	idx.methods[recv] = append(idx.methods[recv], pkgMethodDecl{
		fn:        fn,
		dbAliases: dbAliases,
		dbDot:     dbDot,
	})
}

func checkRule5NoCrossDomainDBTx(pf parsedGoFile, rules Rules, dbTypes *pkgDBTypeIndex) []Violation {
	_, rel, isDomain := domainRelPathFromFile(pf.relPath, rules.Module)
	isPublic := isDomain && strings.HasPrefix(rel, "public/") && strings.HasSuffix(rel, ".go")
	isModuleFile := isDomainModuleGoFile(pf.relPath, rules.Module)
	if !isPublic && !isModuleFile {
		return nil
	}

	dbAliases, dbDot := resolveImportBindings(pf.astFile, dbImportPath, "db")
	var out []Violation
	if isPublic {
		out = append(out, checkPublicCrossDomainDBTx(pf, dbAliases, dbDot, dbTypes)...)
	}
	if isModuleFile {
		out = append(out, checkModuleCrossDomainDBTx(pf, dbAliases, dbDot, dbTypes)...)
	}
	return out
}

func checkPublicCrossDomainDBTx(pf parsedGoFile, dbAliases map[string]bool, dbDot bool, dbTypes *pkgDBTypeIndex) []Violation {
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
	for _, decl := range pf.astFile.Decls {
		out = append(out, checkPublicDeclCrossDomainDBTx(pf, decl, dbAliases, dbDot, dbTypes)...)
	}
	return out
}

func checkPublicDeclCrossDomainDBTx(
	pf parsedGoFile,
	decl ast.Decl,
	dbAliases map[string]bool,
	dbDot bool,
	dbTypes *pkgDBTypeIndex,
) []Violation {
	switch d := decl.(type) {
	case *ast.GenDecl:
		return checkGenDeclDBTx(pf, d, dbAliases, dbDot, dbTypes, false)
	case *ast.FuncDecl:
		if d.Name == nil || d.Type == nil {
			return nil
		}
		label := "public contract " + pf.relPath
		return hitsToDBTxViolations(pf, label, findDBHitsInFuncType(d.Type, dbAliases, dbDot, dbTypes, forbiddenCrossDomainDBTypes))
	default:
		return nil
	}
}

func checkModuleCrossDomainDBTx(pf parsedGoFile, dbAliases map[string]bool, dbDot bool, dbTypes *pkgDBTypeIndex) []Violation {
	var out []Violation
	for _, decl := range pf.astFile.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			out = append(out, checkModuleFuncDBTx(pf, d, dbAliases, dbDot, dbTypes)...)
		case *ast.GenDecl:
			out = append(out, checkGenDeclDBTx(pf, d, dbAliases, dbDot, dbTypes, true)...)
		}
	}
	return out
}

func checkModuleFuncDBTx(
	pf parsedGoFile,
	fn *ast.FuncDecl,
	dbAliases map[string]bool,
	dbDot bool,
	dbTypes *pkgDBTypeIndex,
) []Violation {
	if fn.Name == nil || !fn.Name.IsExported() || fn.Type == nil {
		return nil
	}
	if fn.Recv != nil {
		recvName := receiverStructName(fn.Recv)
		if recvName == "" || !ast.IsExported(recvName) {
			return nil
		}
		label := "exported method " + recvName + "." + fn.Name.Name
		if recvName == "Module" {
			label = "exported Module method " + fn.Name.Name
		}
		hits := findDBHitsInFuncType(fn.Type, dbAliases, dbDot, dbTypes, forbiddenCrossDomainDBTypes)
		return hitsToDBTxViolations(pf, label, hits)
	}
	if strings.HasPrefix(fn.Name.Name, "New") {
		hits := findDBHitsInFieldLists(dbAliases, dbDot, dbTypes, forbiddenDependencyTxTypes, fn.Type.TypeParams, fn.Type.Params)
		hits = append(hits, findDBHitsInFieldLists(dbAliases, dbDot, dbTypes, forbiddenCrossDomainDBTypes, fn.Type.Results)...)
		return hitsToDBTxViolations(pf, "exported domain root func "+fn.Name.Name, hits)
	}
	hits := findDBHitsInFuncType(fn.Type, dbAliases, dbDot, dbTypes, forbiddenCrossDomainDBTypes)
	return hitsToDBTxViolations(pf, "exported domain root func "+fn.Name.Name, hits)
}

func checkGenDeclDBTx(
	pf parsedGoFile,
	decl *ast.GenDecl,
	dbAliases map[string]bool,
	dbDot bool,
	dbTypes *pkgDBTypeIndex,
	moduleRoot bool,
) []Violation {
	var out []Violation
	for _, spec := range decl.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if s.Name == nil || (moduleRoot && !s.Name.IsExported()) {
				continue
			}
			out = append(out, checkTypeSpecDBTx(pf, s, dbAliases, dbDot, dbTypes, moduleRoot)...)
		case *ast.ValueSpec:
			out = append(out, checkValueSpecDBTx(pf, s, dbAliases, dbDot, dbTypes, moduleRoot)...)
		}
	}
	return out
}

func checkTypeSpecDBTx(
	pf parsedGoFile,
	ts *ast.TypeSpec,
	dbAliases map[string]bool,
	dbDot bool,
	dbTypes *pkgDBTypeIndex,
	moduleRoot bool,
) []Violation {
	forbidden := forbiddenCrossDomainDBTypes
	if moduleRoot && ts.Name.Name == "Dependencies" {
		forbidden = forbiddenDependencyTxTypes
	}
	w := newDBTypeWalker(dbTypes, forbidden)
	visited := map[string]bool{ts.Name.Name: true}
	w.walkFieldList(ts.TypeParams, dbAliases, dbDot, token.NoPos, visited, nil)
	w.walkTypeDef(ts.Type, dbAliases, dbDot, token.NoPos, visited, nil)
	label := "exported domain root type " + ts.Name.Name
	if !moduleRoot {
		label = "public contract " + pf.relPath
	}
	return hitsToDBTxViolations(pf, label, w.hits)
}

func checkValueSpecDBTx(
	pf parsedGoFile,
	vs *ast.ValueSpec,
	dbAliases map[string]bool,
	dbDot bool,
	dbTypes *pkgDBTypeIndex,
	moduleRoot bool,
) []Violation {
	labelPrefix := "exported domain root value "
	if !moduleRoot {
		labelPrefix = "public contract "
	}
	var out []Violation
	firstExported := ""
	for i, name := range vs.Names {
		if moduleRoot && !name.IsExported() {
			continue
		}
		if firstExported == "" {
			firstExported = name.Name
		}
		if i < len(vs.Values) {
			w := newDBTypeWalker(dbTypes, forbiddenCrossDomainDBTypes)
			w.walkValueExpr(vs.Values[i], dbAliases, dbDot, token.NoPos, map[string]bool{}, nil)
			label := labelPrefix + name.Name
			if !moduleRoot {
				label = labelPrefix + pf.relPath
			}
			out = append(out, hitsToDBTxViolations(pf, label, w.hits)...)
		}
	}
	if firstExported != "" && vs.Type != nil {
		w := newDBTypeWalker(dbTypes, forbiddenCrossDomainDBTypes)
		w.walkExpr(vs.Type, dbAliases, dbDot, token.NoPos, map[string]bool{}, nil)
		label := labelPrefix + firstExported
		if !moduleRoot {
			label = labelPrefix + pf.relPath
		}
		out = append(out, hitsToDBTxViolations(pf, label, w.hits)...)
	}
	return out
}

func findDBHitsInFuncType(
	ft *ast.FuncType,
	dbAliases map[string]bool,
	dbDot bool,
	dbTypes *pkgDBTypeIndex,
	forbidden map[string]bool,
) []dbTypeHit {
	return findDBHitsInFieldLists(dbAliases, dbDot, dbTypes, forbidden, ft.TypeParams, ft.Params, ft.Results)
}

func findDBHitsInFieldLists(
	dbAliases map[string]bool,
	dbDot bool,
	dbTypes *pkgDBTypeIndex,
	forbidden map[string]bool,
	lists ...*ast.FieldList,
) []dbTypeHit {
	w := newDBTypeWalker(dbTypes, forbidden)
	visited := make(map[string]bool)
	for _, fl := range lists {
		w.walkFieldList(fl, dbAliases, dbDot, token.NoPos, visited, nil)
	}
	return w.hits
}

func hitsToDBTxViolations(pf parsedGoFile, label string, hits []dbTypeHit) []Violation {
	if len(hits) == 0 {
		return nil
	}
	out := make([]Violation, 0, len(hits))
	for _, h := range hits {
		msg := fmt.Sprintf("%s must not expose %s", label, h.ref)
		if len(h.via) > 0 {
			msg = fmt.Sprintf("%s must not expose %s (via %s)", label, h.ref, strings.Join(h.via, " -> "))
		}
		out = append(out, Violation{
			Rule:    ruleCrossDomainDBTx,
			File:    pf.relPath,
			Line:    pf.fset.Position(h.pos).Line,
			Message: msg,
		})
	}
	return out
}

func newDBTypeWalker(idx *pkgDBTypeIndex, forbidden map[string]bool) *dbTypeWalker {
	return &dbTypeWalker{
		idx:       idx,
		forbidden: forbidden,
		seenHits:  make(map[string]bool),
	}
}

func (w *dbTypeWalker) recordHit(pos token.Pos, ref string, via []string) {
	key := fmt.Sprintf("%d|%s|%s", pos, ref, strings.Join(via, "->"))
	if w.seenHits[key] {
		return
	}
	w.seenHits[key] = true
	w.hits = append(w.hits, dbTypeHit{
		pos: pos,
		ref: ref,
		via: append([]string(nil), via...),
	})
}

func (w *dbTypeWalker) walkFieldList(
	fl *ast.FieldList,
	aliases map[string]bool,
	dot bool,
	anchorPos token.Pos,
	visited map[string]bool,
	via []string,
) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		w.walkExpr(field.Type, aliases, dot, anchorPos, visited, via)
	}
}

func (w *dbTypeWalker) walkTypeDef(
	expr ast.Expr,
	aliases map[string]bool,
	dot bool,
	anchorPos token.Pos,
	visited map[string]bool,
	via []string,
) {
	switch t := expr.(type) {
	case *ast.StructType:
		w.walkStructFields(t.Fields, aliases, dot, anchorPos, visited, via)
	case *ast.InterfaceType:
		w.walkFieldList(t.Methods, aliases, dot, anchorPos, visited, via)
	default:
		w.walkExpr(expr, aliases, dot, anchorPos, visited, via)
	}
}

func (w *dbTypeWalker) walkStructFields(
	fl *ast.FieldList,
	aliases map[string]bool,
	dot bool,
	anchorPos token.Pos,
	visited map[string]bool,
	via []string,
) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		if len(field.Names) == 0 {
			w.walkExpr(field.Type, aliases, dot, anchorPos, visited, via)
			continue
		}
		for _, name := range field.Names {
			if name.IsExported() {
				w.walkExpr(field.Type, aliases, dot, anchorPos, visited, via)
				break
			}
		}
	}
}

func (w *dbTypeWalker) walkExpr(
	expr ast.Expr,
	aliases map[string]bool,
	dot bool,
	anchorPos token.Pos,
	visited map[string]bool,
	via []string,
) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		w.walkSelector(e, aliases, anchorPos, via)
	case *ast.Ident:
		w.walkIdent(e, dot, anchorPos, visited, via)
	case *ast.StarExpr:
		w.walkExpr(e.X, aliases, dot, anchorPos, visited, via)
	case *ast.ArrayType:
		w.walkExpr(e.Elt, aliases, dot, anchorPos, visited, via)
	case *ast.Ellipsis:
		w.walkExpr(e.Elt, aliases, dot, anchorPos, visited, via)
	case *ast.ChanType:
		w.walkExpr(e.Value, aliases, dot, anchorPos, visited, via)
	case *ast.ParenExpr:
		w.walkExpr(e.X, aliases, dot, anchorPos, visited, via)
	case *ast.MapType:
		w.walkExpr(e.Key, aliases, dot, anchorPos, visited, via)
		w.walkExpr(e.Value, aliases, dot, anchorPos, visited, via)
	case *ast.FuncType:
		w.walkFieldList(e.TypeParams, aliases, dot, anchorPos, visited, via)
		w.walkFieldList(e.Params, aliases, dot, anchorPos, visited, via)
		w.walkFieldList(e.Results, aliases, dot, anchorPos, visited, via)
	default:
		w.walkCompositeExpr(expr, aliases, dot, anchorPos, visited, via)
	}
}

func (w *dbTypeWalker) walkCompositeExpr(
	expr ast.Expr,
	aliases map[string]bool,
	dot bool,
	anchorPos token.Pos,
	visited map[string]bool,
	via []string,
) {
	switch e := expr.(type) {
	case *ast.StructType:
		w.walkStructFields(e.Fields, aliases, dot, anchorPos, visited, via)
	case *ast.InterfaceType:
		w.walkFieldList(e.Methods, aliases, dot, anchorPos, visited, via)
	case *ast.IndexExpr:
		w.walkExpr(e.X, aliases, dot, anchorPos, visited, via)
		w.walkExpr(e.Index, aliases, dot, anchorPos, visited, via)
	case *ast.IndexListExpr:
		w.walkExpr(e.X, aliases, dot, anchorPos, visited, via)
		for _, idxExpr := range e.Indices {
			w.walkExpr(idxExpr, aliases, dot, anchorPos, visited, via)
		}
	case *ast.BinaryExpr:
		w.walkExpr(e.X, aliases, dot, anchorPos, visited, via)
		w.walkExpr(e.Y, aliases, dot, anchorPos, visited, via)
	case *ast.UnaryExpr:
		w.walkExpr(e.X, aliases, dot, anchorPos, visited, via)
	}
}

func (w *dbTypeWalker) walkValueExpr(
	expr ast.Expr,
	aliases map[string]bool,
	dot bool,
	anchorPos token.Pos,
	visited map[string]bool,
	via []string,
) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.FuncLit:
		w.walkExpr(e.Type, aliases, dot, anchorPos, visited, via)
	case *ast.CompositeLit:
		w.walkExpr(e.Type, aliases, dot, anchorPos, visited, via)
	case *ast.UnaryExpr:
		w.walkValueExpr(e.X, aliases, dot, anchorPos, visited, via)
	case *ast.ParenExpr:
		w.walkValueExpr(e.X, aliases, dot, anchorPos, visited, via)
	case *ast.CallExpr:
		w.walkExpr(e.Fun, aliases, dot, anchorPos, visited, via)
		for _, arg := range e.Args {
			w.walkValueExpr(arg, aliases, dot, anchorPos, visited, via)
		}
	default:
		w.walkExpr(expr, aliases, dot, anchorPos, visited, via)
	}
}

func (w *dbTypeWalker) walkSelector(e *ast.SelectorExpr, aliases map[string]bool, anchorPos token.Pos, via []string) {
	id, ok := e.X.(*ast.Ident)
	if !ok || !aliases[id.Name] || !w.forbidden[e.Sel.Name] {
		return
	}
	pos := anchorPos
	if pos == token.NoPos {
		pos = e.Pos()
	}
	w.recordHit(pos, id.Name+"."+e.Sel.Name, via)
}

func (w *dbTypeWalker) walkIdent(e *ast.Ident, dot bool, anchorPos token.Pos, visited map[string]bool, via []string) {
	pos := anchorPos
	if pos == token.NoPos {
		pos = e.Pos()
	}
	if dot && w.forbidden[e.Name] {
		w.recordHit(pos, e.Name, via)
		return
	}
	if w.idx == nil || visited[e.Name] {
		return
	}
	decl, ok := w.idx.decls[e.Name]
	if !ok {
		return
	}
	visited[e.Name] = true
	defer delete(visited, e.Name)

	nextVia := append(append([]string(nil), via...), e.Name)
	w.walkFieldList(decl.spec.TypeParams, decl.dbAliases, decl.dbDot, pos, visited, nextVia)
	w.walkTypeDef(decl.spec.Type, decl.dbAliases, decl.dbDot, pos, visited, nextVia)
	if e.Name == "Module" {
		return
	}
	for _, m := range w.idx.methods[e.Name] {
		methodVia := append(append([]string(nil), nextVia...), e.Name+"."+m.fn.Name.Name)
		w.walkFieldList(m.fn.Type.TypeParams, m.dbAliases, m.dbDot, pos, visited, methodVia)
		w.walkFieldList(m.fn.Type.Params, m.dbAliases, m.dbDot, pos, visited, methodVia)
		w.walkFieldList(m.fn.Type.Results, m.dbAliases, m.dbDot, pos, visited, methodVia)
	}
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
	for {
		switch expr := t.(type) {
		case *ast.StarExpr:
			t = expr.X
		case *ast.ParenExpr:
			t = expr.X
		case *ast.IndexExpr:
			t = expr.X
		case *ast.IndexListExpr:
			t = expr.X
		case *ast.Ident:
			return expr.Name
		default:
			return ""
		}
	}
}
