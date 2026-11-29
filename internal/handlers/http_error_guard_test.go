package handlers

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	echoImportPath        = "github.com/labstack/echo/v4"
	apperrorImportPath    = "github.com/felinics/memoh/internal/apperror"
	httpImportPath        = "net/http"
	maxLegacyNewHTTPError = 123 // unidirectional ceiling; deleting/splitting files never fails
)

// Extensible hooks for companion *_cloud_test.go init() functions during sync.
var (
	extraAllowedConflictHTTPErrors = map[string]int{}
	extraAllowedConflictCodes      = map[string]int{}
	extraAllowedDirectErrorWrites  = map[string]int{}
	extraLegacyNewHTTPErrorBudget  int
)

var (
	httpErrorGuardDirs       = []string{filepath.Join("internal", "handlers"), filepath.Join("internal", "apps")}
	echoResponseWriteMethods = map[string]bool{
		"JSON": true, "JSONPretty": true, "JSONBlob": true, "JSONP": true, "JSONPBlob": true,
		"XML": true, "XMLPretty": true, "XMLBlob": true,
		"String": true, "HTML": true, "HTMLBlob": true, "Blob": true, "Stream": true, "NoContent": true,
	}
	nonErrorHTTPStatusConsts = map[string]bool{
		"StatusContinue": true, "StatusSwitchingProtocols": true, "StatusProcessing": true, "StatusEarlyHints": true,
		"StatusOK": true, "StatusCreated": true, "StatusAccepted": true, "StatusNonAuthoritativeInfo": true,
		"StatusNoContent": true, "StatusResetContent": true, "StatusPartialContent": true, "StatusMultiStatus": true,
		"StatusAlreadyReported": true, "StatusIMUsed": true, "StatusMultipleChoices": true, "StatusMovedPermanently": true,
		"StatusFound": true, "StatusSeeOther": true, "StatusNotModified": true, "StatusUseProxy": true,
		"StatusTemporaryRedirect": true, "StatusPermanentRedirect": true,
	}
)

type httpErrorScanReport struct {
	totalNewHTTPError                               int
	conflictHTTPErrors, conflictCodes, directWrites map[string]int
	violations                                      []string
}

func newHTTPErrorScanReport() *httpErrorScanReport {
	return &httpErrorScanReport{
		conflictHTTPErrors: map[string]int{},
		conflictCodes:      map[string]int{},
		directWrites:       map[string]int{},
	}
}

func scanFileForHTTPErrors(fset *token.FileSet, rel string, file *ast.File, report *httpErrorScanReport) {
	echoAliases, apperrorAliases, httpAliases := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		alias := filepath.Base(path)
		if imp.Name != nil {
			alias = imp.Name.Name
		} else if path == echoImportPath {
			alias = "echo"
		}
		if alias == "_" || alias == "." {
			continue
		}
		switch path {
		case echoImportPath:
			echoAliases[alias] = true
		case apperrorImportPath:
			apperrorAliases[alias] = true
		case httpImportPath:
			httpAliases[alias] = true
		}
	}

	var walk func(ast.Node, map[string]bool)
	walk = func(node ast.Node, ctxVars map[string]bool) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.BlockStmt:
				scoped := cloneBoolMap(ctxVars)
				for _, stmt := range v.List {
					walk(stmt, scoped)
					dropShadowedVars(stmt, scoped)
				}
				return false
			case *ast.FuncLit:
				walk(v.Body, mergeEchoContextVars(ctxVars, v.Type, echoAliases))
				return false
			case *ast.CallExpr:
				if id, ok := v.Fun.(*ast.Ident); ok && id.Name == "new" && len(v.Args) == 1 && isEchoType(v.Args[0], "HTTPError", echoAliases) {
					report.violations = append(report.violations, fmt.Sprintf("%s:%d: new(echo.HTTPError)", rel, fset.Position(v.Pos()).Line))
				} else if sel, ok := v.Fun.(*ast.SelectorExpr); ok && len(v.Args) > 0 {
					if recv, ok := sel.X.(*ast.Ident); ok {
						if echoAliases[recv.Name] && sel.Sel.Name == "NewHTTPError" {
							report.totalNewHTTPError++
							isConst, _, isConflict := classifyHTTPStatusConst(v.Args[0], httpAliases)
							if !isConst {
								report.violations = append(report.violations, fmt.Sprintf("%s:%d: dynamic echo.NewHTTPError", rel, fset.Position(v.Pos()).Line))
							} else if isConflict {
								report.conflictHTTPErrors[rel]++
							}
						} else if ctxVars[recv.Name] && echoResponseWriteMethods[sel.Sel.Name] {
							if isConst, isErr, _ := classifyHTTPStatusConst(v.Args[0], httpAliases); isConst && isErr {
								report.directWrites[rel]++
							}
						}
					}
				}
			case *ast.CompositeLit:
				if isEchoType(v.Type, "HTTPError", echoAliases) {
					report.violations = append(report.violations, fmt.Sprintf("%s:%d: echo.HTTPError literal", rel, fset.Position(v.Pos()).Line))
				}
			case *ast.SelectorExpr:
				if pkg, ok := v.X.(*ast.Ident); ok {
					if echoAliases[pkg.Name] && v.Sel.Name == "ErrConflict" {
						report.violations = append(report.violations, fmt.Sprintf("%s:%d: echo.ErrConflict", rel, fset.Position(v.Pos()).Line))
					}
					if apperrorAliases[pkg.Name] && v.Sel.Name == "CodeHTTPConflict" {
						report.conflictCodes[rel]++
					}
				}
			}
			return true
		})
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			walk(fn.Body, mergeEchoContextVars(nil, fn.Type, echoAliases))
		} else {
			walk(decl, nil)
		}
	}
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	dst := make(map[string]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func dropShadowedVars(stmt ast.Stmt, ctxVars map[string]bool) {
	if assign, ok := stmt.(*ast.AssignStmt); ok && assign.Tok == token.DEFINE {
		for _, lhs := range assign.Lhs {
			if id, ok := lhs.(*ast.Ident); ok {
				delete(ctxVars, id.Name)
			}
		}
	} else if decl, ok := stmt.(*ast.DeclStmt); ok {
		if gd, ok := decl.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, name := range vs.Names {
						delete(ctxVars, name.Name)
					}
				}
			}
		}
	}
}

func mergeEchoContextVars(parent map[string]bool, fnType *ast.FuncType, echoAliases map[string]bool) map[string]bool {
	vars := cloneBoolMap(parent)
	if fnType == nil || fnType.Params == nil {
		return vars
	}
	for _, field := range fnType.Params.List {
		isCtx := isEchoType(field.Type, "Context", echoAliases)
		for _, name := range field.Names {
			if isCtx {
				vars[name.Name] = true
			} else {
				delete(vars, name.Name)
			}
		}
	}
	return vars
}

func isEchoType(expr ast.Expr, name string, echoAliases map[string]bool) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && echoAliases[pkg.Name]
}

func classifyHTTPStatusConst(expr ast.Expr, httpAliases map[string]bool) (isConst, isError, isConflict bool) {
	switch v := expr.(type) {
	case *ast.SelectorExpr:
		if pkg, ok := v.X.(*ast.Ident); ok && httpAliases[pkg.Name] && strings.HasPrefix(v.Sel.Name, "Status") {
			return true, !nonErrorHTTPStatusConsts[v.Sel.Name], v.Sel.Name == "StatusConflict"
		}
	case *ast.BasicLit:
		if v.Kind == token.INT {
			if code, err := strconv.Atoi(v.Value); err == nil {
				return true, code >= http.StatusBadRequest, code == http.StatusConflict
			}
		}
	}
	return false, false, false
}

func TestHTTPErrorExitGuard(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	report := newHTTPErrorScanReport()
	for _, dir := range httpErrorGuardDirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, parseErr := parser.ParseFile(fset, path, nil, 0)
			if parseErr != nil {
				return parseErr
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			scanFileForHTTPErrors(fset, filepath.ToSlash(rel), file, report)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	for file, got := range report.conflictHTTPErrors {
		if allow := extraAllowedConflictHTTPErrors[file]; got > allow {
			t.Errorf("bare echo.NewHTTPError(409) in %s: got %d, allowed %d", file, got, allow)
		}
	}
	for file, got := range report.conflictCodes {
		if allow := extraAllowedConflictCodes[file]; got > allow {
			t.Errorf("apperror.CodeHTTPConflict in %s: got %d, allowed %d", file, got, allow)
		}
	}
	for file, got := range report.directWrites {
		if allow := extraAllowedDirectErrorWrites[file]; got > allow {
			t.Errorf("direct >=400 Echo write in %s: got %d, allowed %d", file, got, allow)
		}
	}
	for _, v := range report.violations {
		t.Errorf("forbidden %s", v)
	}
	if ceiling := maxLegacyNewHTTPError + extraLegacyNewHTTPErrorBudget; report.totalNewHTTPError > ceiling {
		t.Errorf("total echo.NewHTTPError calls = %d, exceeds ceiling %d", report.totalNewHTTPError, ceiling)
	}
}

func TestHTTPErrorExitGuardCatchesBypasses(t *testing.T) {
	t.Parallel()
	const synthetic = `package sample
import (h "net/http"; e "github.com/labstack/echo/v4"; ae "github.com/felinics/memoh/internal/apperror")
type fakeWriter struct{}
func (fakeWriter) JSON(int, any) error { return nil }
func bypass(c e.Context, status int) error {
	_ = e.NewHTTPError(h.StatusConflict); _ = e.NewHTTPError(409); _ = e.NewHTTPError(status)
	_ = e.ErrConflict; _ = &e.HTTPError{Code: h.StatusConflict}; _ = e.HTTPError{Code: 400}; _ = new(e.HTTPError)
	_ = c.JSON(h.StatusConflict, nil); _ = c.String(400, "bad"); _ = c.NoContent(500)
	_ = c.JSON(h.StatusOK, nil); _ = c.JSON(status, nil)
	_ = func(inner e.Context) error { return inner.Blob(h.StatusForbidden, "text/plain", nil) }
	{ c := fakeWriter{}; _ = c.JSON(h.StatusInternalServerError, nil) }
	_ = ae.CodeHTTPConflict
	return nil
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "synthetic.go", synthetic, 0)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	report := newHTTPErrorScanReport()
	scanFileForHTTPErrors(fset, "synthetic.go", file, report)
	if report.conflictHTTPErrors["synthetic.go"] != 2 || report.conflictCodes["synthetic.go"] != 1 || report.directWrites["synthetic.go"] != 4 || len(report.violations) != 5 {
		t.Fatalf("unexpected bypass scan: conflictHTTP=%v conflictCodes=%v direct=%v violations=%v",
			report.conflictHTTPErrors, report.conflictCodes, report.directWrites, report.violations)
	}
}
