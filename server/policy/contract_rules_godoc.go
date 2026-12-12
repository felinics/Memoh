package policy

import (
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

const rulePublicGoDoc = "rule7_public_godoc"

// CheckGoDocCoverage verifies that every exported type, field, function, and
// method in server/kernel/* and cli/clikit (when includeKernel is true),
// server/domains/*/public, and server/domains/*/spi packages has a GoDoc comment.
func CheckGoDocCoverage(moduleDir, module string, includeKernel bool) ([]Violation, error) {
	root, err := os.OpenRoot(moduleDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	dirs, err := findContractPackageDirs(root, includeKernel)
	if err != nil {
		return nil, err
	}

	var violations []Violation
	for _, relDir := range dirs {
		dirViolations, err := checkDirGoDoc(root, module, relDir)
		if err != nil {
			return nil, err
		}
		violations = append(violations, dirViolations...)
	}
	return violations, nil
}

// CheckPackageSourcesGoDoc checks GoDoc coverage across the given in-memory Go
// source files of a single package.
func CheckPackageSourcesGoDoc(relDir, pkgImportPath string, files map[string]string) ([]Violation, error) {
	fset := token.NewFileSet()
	parsed := make([]*ast.File, 0, len(files))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, name, files[name], parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		parsed = append(parsed, af)
	}

	docPkg, err := doc.NewFromFiles(fset, parsed, pkgImportPath)
	if err != nil {
		return nil, fmt.Errorf("doc %s: %w", relDir, err)
	}

	var violations []Violation
	for _, fn := range docPkg.Funcs {
		if ast.IsExported(fn.Name) && strings.TrimSpace(fn.Doc) == "" {
			violations = append(violations, newDocViolation(fset, relDir, fn.Decl.Pos(), "func "+fn.Name))
		}
	}
	for _, typ := range docPkg.Types {
		violations = append(violations, checkDocType(fset, relDir, typ)...)
	}
	return violations, nil
}

func findContractPackageDirs(root *os.Root, includeKernel bool) ([]string, error) {
	var dirs []string
	seen := make(map[string]bool)
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || name == "." {
			return walkErr
		}
		if entry.IsDir() {
			if isSkippedWalkDir(entry.Name()) {
				return fs.SkipDir
			}
			if _, statErr := root.Stat(path.Join(name, "go.mod")); statErr == nil {
				return fs.SkipDir
			} else if !os.IsNotExist(statErr) {
				return statErr
			}
			return nil
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		relDir := path.Dir(name)
		if !seen[relDir] && isContractRelDir(relDir, includeKernel) {
			seen[relDir] = true
			dirs = append(dirs, relDir)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(dirs)
	return dirs, nil
}

func isContractRelDir(relDir string, includeKernel bool) bool {
	if includeKernel && (relDir == "server/kernel" || strings.HasPrefix(relDir, "server/kernel/") ||
		relDir == "cli/clikit" || strings.HasPrefix(relDir, "cli/clikit/")) {
		return true
	}
	rest, ok := strings.CutPrefix(relDir, "server/domains/")
	if !ok || rest == "" {
		return false
	}
	_, sub, hasSlash := strings.Cut(rest, "/")
	return hasSlash && isDomainContractSubpkg(sub)
}

func checkDirGoDoc(root *os.Root, module, relDir string) ([]Violation, error) {
	entries, err := fs.ReadDir(root.FS(), relDir)
	if err != nil {
		return nil, fmt.Errorf("read dir %s: %w", relDir, err)
	}

	files := make(map[string]string)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		relFile := path.Join(relDir, entry.Name())
		data, readErr := root.ReadFile(relFile)
		if readErr != nil {
			return nil, fmt.Errorf("read %s: %w", relFile, readErr)
		}
		files[relFile] = string(data)
	}
	if len(files) == 0 {
		return nil, nil
	}
	return CheckPackageSourcesGoDoc(relDir, path.Join(module, relDir), files)
}

func checkDocType(fset *token.FileSet, relDir string, typ *doc.Type) []Violation {
	var out []Violation
	if ast.IsExported(typ.Name) && strings.TrimSpace(typ.Doc) == "" {
		out = append(out, newDocViolation(fset, relDir, typ.Decl.Pos(), "type "+typ.Name))
	}
	for _, spec := range typ.Decl.Specs {
		typeSpec, ok := spec.(*ast.TypeSpec)
		if !ok {
			continue
		}
		switch def := typeSpec.Type.(type) {
		case *ast.StructType:
			out = append(out, checkDocFields(fset, relDir, typ.Name, def.Fields)...)
		case *ast.InterfaceType:
			out = append(out, checkDocFields(fset, relDir, typ.Name, def.Methods)...)
		}
	}
	for _, fn := range typ.Funcs {
		if ast.IsExported(fn.Name) && strings.TrimSpace(fn.Doc) == "" {
			out = append(out, newDocViolation(fset, relDir, fn.Decl.Pos(), "func "+fn.Name))
		}
	}
	for _, method := range typ.Methods {
		if ast.IsExported(method.Name) && strings.TrimSpace(method.Doc) == "" {
			out = append(out, newDocViolation(fset, relDir, method.Decl.Pos(), "method "+typ.Name+"."+method.Name))
		}
	}
	return out
}

func checkDocFields(fset *token.FileSet, relDir, typeName string, fields *ast.FieldList) []Violation {
	if fields == nil {
		return nil
	}
	var out []Violation
	for _, field := range fields.List {
		if len(field.Names) == 0 || hasDocText(field.Doc) || hasDocText(field.Comment) {
			continue
		}
		for _, name := range field.Names {
			if name.IsExported() {
				out = append(out, newDocViolation(fset, relDir, name.Pos(), typeName+"."+name.Name))
			}
		}
	}
	return out
}

func hasDocText(cg *ast.CommentGroup) bool {
	return cg != nil && strings.TrimSpace(cg.Text()) != ""
}

func newDocViolation(fset *token.FileSet, relDir string, pos token.Pos, symbol string) Violation {
	p := fset.Position(pos)
	file := p.Filename
	if file == "" {
		file = relDir
	}
	return Violation{
		Rule:    rulePublicGoDoc,
		File:    file,
		Line:    p.Line,
		Message: symbol + " has no GoDoc comment",
	}
}
