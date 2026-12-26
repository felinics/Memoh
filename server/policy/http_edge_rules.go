package policy

import (
	"fmt"
	"go/ast"
	"strconv"
	"strings"
)

const (
	netHTTPImportPath     = "net/http"
	netHTTPPprofPath      = "net/http/pprof"
	connectHTTPImportPath = "connectrpc.com/connect/v2/connecthttp"

	ruleNoRawHTTPMux      = "rule_no_raw_http_mux"
	ruleNoRawPprofImport  = "rule_no_raw_pprof_import"
	ruleNoRawConnectMount = "rule_no_raw_connect_mount"
)

var forbiddenHTTPMuxSymbols = map[string]bool{
	"ServeMux":          true,
	"NewServeMux":       true,
	"DefaultServeMux":   true,
	"Handle":            true,
	"HandleFunc":        true,
	"ListenAndServe":    true,
	"ListenAndServeTLS": true,
}

type httpEdgeImportBindings struct {
	httpAliases            map[string]bool
	httpDotImported        bool
	connectHTTPAliases     map[string]bool
	connectHTTPDotImported bool
	checkMux               bool
	checkConnectMount      bool
}

func checkRuleHTTPEdgeBoundaries(pf parsedGoFile, rules Rules) []Violation {
	if !isEdgeRuntimeGoFile(pf.relPath) {
		return nil
	}
	bindings, out := collectHTTPEdgeImports(pf, rules)
	if !bindings.checkMux && !bindings.checkConnectMount {
		return out
	}
	return append(out, inspectHTTPEdgeReferences(pf, bindings)...)
}

func collectHTTPEdgeImports(pf parsedGoFile, rules Rules) (httpEdgeImportBindings, []Violation) {
	bindings := httpEdgeImportBindings{
		httpAliases:        make(map[string]bool),
		connectHTTPAliases: make(map[string]bool),
	}
	var out []Violation

	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		switch pkgPath {
		case netHTTPPprofPath:
			if !isAllowedPprofImporter(pf.relDir, rules.Module) {
				out = append(out, Violation{
					Rule:    ruleNoRawPprofImport,
					File:    pf.relPath,
					Line:    pf.fset.Position(imp.Pos()).Line,
					Message: fmt.Sprintf("runtime package %q must not import %q directly (use server/kernel/httpkit pprof server instead)", pf.relDir, pkgPath),
				})
			}
		case netHTTPImportPath:
			recordEdgeImportAlias(imp, "http", bindings.httpAliases, &bindings.httpDotImported)
		case connectHTTPImportPath:
			recordEdgeImportAlias(imp, "connecthttp", bindings.connectHTTPAliases, &bindings.connectHTTPDotImported)
		}
	}

	bindings.checkMux = !isAllowedRawHTTPMuxImporter(pf.relDir, rules.Module) && (len(bindings.httpAliases) > 0 || bindings.httpDotImported)
	bindings.checkConnectMount = !isAllowedConnectMountImporter(pf.relDir, rules.Module) && (len(bindings.connectHTTPAliases) > 0 || bindings.connectHTTPDotImported)
	return bindings, out
}

func inspectHTTPEdgeReferences(pf parsedGoFile, b httpEdgeImportBindings) []Violation {
	var nonDotIdents map[*ast.Ident]bool
	if (b.checkMux && b.httpDotImported) || (b.checkConnectMount && b.connectHTTPDotImported) {
		nonDotIdents = collectNonDotReferenceIdents(pf.astFile)
	}

	var out []Violation
	ast.Inspect(pf.astFile, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			out = append(out, checkEdgeSelectorExpr(pf, b, node)...)
		case *ast.Ident:
			if nonDotIdents != nil && !nonDotIdents[node] {
				out = append(out, checkEdgeDotIdent(pf, b, node)...)
			}
		}
		return true
	})
	return out
}

func checkEdgeSelectorExpr(pf parsedGoFile, b httpEdgeImportBindings, node *ast.SelectorExpr) []Violation {
	id, ok := node.X.(*ast.Ident)
	if !ok {
		return nil
	}
	var out []Violation
	if b.checkMux && b.httpAliases[id.Name] && forbiddenHTTPMuxSymbols[node.Sel.Name] {
		out = append(out, Violation{
			Rule:    ruleNoRawHTTPMux,
			File:    pf.relPath,
			Line:    pf.fset.Position(node.Pos()).Line,
			Message: fmt.Sprintf("runtime package %q must not reference net/http.%s directly (mount routes through server/kernel/httpkit or server/kernel/rpckit)", pf.relDir, node.Sel.Name),
		})
	}
	if b.checkConnectMount && b.connectHTTPAliases[id.Name] && node.Sel.Name == "Mount" {
		out = append(out, Violation{
			Rule:    ruleNoRawConnectMount,
			File:    pf.relPath,
			Line:    pf.fset.Position(node.Pos()).Line,
			Message: fmt.Sprintf("runtime package %q must not call connecthttp.Mount directly (use rpckit.ServiceRegistrar.MountRouter instead)", pf.relDir),
		})
	}
	return out
}

func checkEdgeDotIdent(pf parsedGoFile, b httpEdgeImportBindings, node *ast.Ident) []Violation {
	var out []Violation
	if b.checkMux && b.httpDotImported && forbiddenHTTPMuxSymbols[node.Name] {
		out = append(out, Violation{
			Rule:    ruleNoRawHTTPMux,
			File:    pf.relPath,
			Line:    pf.fset.Position(node.Pos()).Line,
			Message: fmt.Sprintf("runtime package %q must not reference dot-imported net/http.%s directly (mount routes through server/kernel/httpkit or server/kernel/rpckit)", pf.relDir, node.Name),
		})
	}
	if b.checkConnectMount && b.connectHTTPDotImported && node.Name == "Mount" {
		out = append(out, Violation{
			Rule:    ruleNoRawConnectMount,
			File:    pf.relPath,
			Line:    pf.fset.Position(node.Pos()).Line,
			Message: fmt.Sprintf("runtime package %q must not call dot-imported connecthttp.Mount directly (use rpckit.ServiceRegistrar.MountRouter instead)", pf.relDir),
		})
	}
	return out
}

func recordEdgeImportAlias(imp *ast.ImportSpec, defaultAlias string, aliases map[string]bool, dotImported *bool) {
	if imp.Name == nil {
		aliases[defaultAlias] = true
		return
	}
	switch imp.Name.Name {
	case "_":
		return
	case ".":
		*dotImported = true
	default:
		aliases[imp.Name.Name] = true
	}
}

func collectNonDotReferenceIdents(file *ast.File) map[*ast.Ident]bool {
	skip := make(map[*ast.Ident]bool)
	markIdentIfNonNil(skip, file.Name)
	ast.Inspect(file, func(n ast.Node) bool {
		recordNonDotIdent(skip, n)
		return true
	})
	return skip
}

func recordNonDotIdent(skip map[*ast.Ident]bool, n ast.Node) {
	switch node := n.(type) {
	case *ast.ImportSpec:
		markIdentIfNonNil(skip, node.Name)
	case *ast.SelectorExpr:
		markIdentIfNonNil(skip, node.Sel)
	case *ast.FuncDecl:
		markIdentIfNonNil(skip, node.Name)
	case *ast.TypeSpec:
		markIdentIfNonNil(skip, node.Name)
	case *ast.Field:
		for _, name := range node.Names {
			markIdentIfNonNil(skip, name)
		}
	case *ast.LabeledStmt:
		markIdentIfNonNil(skip, node.Label)
	case *ast.BranchStmt:
		markIdentIfNonNil(skip, node.Label)
	}
}

func markIdentIfNonNil(skip map[*ast.Ident]bool, id *ast.Ident) {
	if id != nil {
		skip[id] = true
	}
}

func isEdgeRuntimeGoFile(relPath string) bool {
	if !strings.HasSuffix(relPath, ".go") || strings.HasSuffix(relPath, "_test.go") {
		return false
	}
	if strings.HasPrefix(relPath, "server/cmd/seed/") {
		return false
	}
	for _, prefix := range []string{"server/domains/", "server/bootstrap/", "cli/", "daemon/", "server/cmd/", "server/kernel/"} {
		if strings.HasPrefix(relPath, prefix) {
			return true
		}
	}
	return false
}

func isAllowedRawHTTPMuxImporter(relDir, module string) bool {
	if module != modulePath {
		return false
	}
	return isDirOrSubdir(relDir, "server/kernel/httpkit") || isDirOrSubdir(relDir, "server/kernel/rpckit")
}

func isAllowedPprofImporter(relDir, module string) bool {
	if module != modulePath {
		return false
	}
	return isDirOrSubdir(relDir, "server/kernel/httpkit")
}

func isAllowedConnectMountImporter(relDir, module string) bool {
	if module != modulePath {
		return false
	}
	return isDirOrSubdir(relDir, "server/kernel/rpckit")
}

func isDirOrSubdir(relDir, target string) bool {
	return relDir == target || strings.HasPrefix(relDir, target+"/")
}
