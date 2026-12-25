// Package policy evaluates Go architecture boundaries shared by the modules in this repository.
package policy

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

const (
	modulePath     = "github.com/felinics/memoh/v2"
	rawImportPath  = modulePath + "/server/kernel/db/raw"
	apperrImport   = modulePath + "/server/kernel/apperr"
	vendorDir      = "vendor"
	nodeModulesDir = "node_modules"
)

// Rules specifies the module, optional external host module prefixes, and
// directory scopes for shared architecture boundary checks.
type Rules struct {
	// Module is the Go module path being checked.
	Module string
	// HostModulePrefixes lists optional host module path prefixes for cross-module domain rules.
	HostModulePrefixes []string
	// ContextDirs lists root-relative directories checked for database handles in context.WithValue.
	ContextDirs []string
	// ErrorDirs lists root-relative directories checked for unsafe error-message propagation.
	ErrorDirs []string
	// NoDockerDirs lists optional extra root-relative directories where invoking the docker CLI via os/exec is forbidden.
	NoDockerDirs []string
	// AllowedServiceInternalPackages maps a domain name to exact internal/<subpkg> paths
	// (relative to server/domains/<domain>/internal/) that its internal/service/** packages may import.
	AllowedServiceInternalPackages map[string][]string
}

// Violation identifies a failed architecture check.
type Violation struct {
	Rule    string
	File    string
	Line    int
	Message string
}

type parsedGoFile struct {
	relPath string
	relDir  string
	fset    *token.FileSet
	astFile *ast.File
}

func (r Rules) domainModulePrefixes() []string {
	seen := make(map[string]bool, 2+len(r.HostModulePrefixes))
	out := make([]string, 0, 2+len(r.HostModulePrefixes))
	add := func(mod string) {
		mod = strings.TrimRight(mod, "/")
		if mod == "" || seen[mod] {
			return
		}
		seen[mod] = true
		out = append(out, mod)
	}
	add(r.Module)
	for _, host := range r.HostModulePrefixes {
		add(host)
	}
	add(modulePath)
	return out
}

func (r Rules) isHostModule() bool {
	if r.Module == "" || r.Module == modulePath {
		return false
	}
	if len(r.HostModulePrefixes) == 0 {
		return true
	}
	for _, host := range r.HostModulePrefixes {
		host = strings.TrimRight(host, "/")
		if host != "" && (r.Module == host || strings.HasPrefix(r.Module, host+"/")) {
			return true
		}
	}
	return false
}

func (v Violation) String() string {
	if v.Line > 0 {
		return fmt.Sprintf("[%s] %s:%d: %s", v.Rule, v.File, v.Line, v.Message)
	}
	return fmt.Sprintf("[%s] %s: %s", v.Rule, v.File, v.Message)
}

// LoadModule reads Go sources within one module, excluding nested modules,
// vendor, hidden directories, and frontend dependencies.
func LoadModule(dir string) (map[string]string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	files := make(map[string]string)
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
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
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".go") {
			return nil
		}
		data, readErr := root.ReadFile(name)
		if readErr != nil {
			return readErr
		}
		files[name] = string(data)
		return nil
	})
	return files, err
}

// Check applies shared import, context, and safe error-message rules to a module.
func Check(files map[string]string, rules Rules) ([]Violation, error) {
	var violations []Violation
	parsed := make([]parsedGoFile, 0, len(files))
	pkgStructFields := make(map[string]map[string]map[string]string)
	pkgVarTypes := make(map[string]map[string]string)
	pkgDBTypes := make(map[string]*pkgDBTypeIndex)

	for _, name := range slices.Sorted(maps.Keys(files)) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		dir := path.Dir(name)
		pf := parsedGoFile{relPath: name, relDir: dir, fset: fset, astFile: file}
		parsed = append(parsed, pf)
		collectPackageDeclarations(file, dir, pkgStructFields, pkgVarTypes)
		collectPackageDBTypes(pf, rules, pkgDBTypes)
	}

	for _, pf := range parsed {
		violations = append(violations, checkParsedGoFile(pf, rules, pkgStructFields[pf.relDir], pkgVarTypes[pf.relDir], pkgDBTypes[pf.relDir])...)
	}
	return violations, nil
}

func checkParsedGoFile(
	pf parsedGoFile,
	rules Rules,
	structFields map[string]map[string]string,
	varTypes map[string]string,
	dbTypes *pkgDBTypeIndex,
) []Violation {
	var violations []Violation
	if inAnyDir(pf.relPath, rules.ContextDirs) {
		violations = append(violations, checkRule2NoTxInContext(pf, structFields, varTypes)...)
	}
	if inAnyDir(pf.relPath, rules.ErrorDirs) {
		violations = append(violations, checkRule3NoAppErrMessageLeak(pf)...)
	}
	violations = append(violations, checkRule4RawImportAllowlist(pf)...)
	violations = append(violations, checkRule4BannedImports(pf)...)
	violations = append(violations, checkRuleNoRawRiver(pf, rules)...)
	violations = append(violations, checkRuleNoRawSentry(pf, rules)...)
	violations = append(violations, checkRuleOSSNotificationsNoEmailDriver(pf, rules)...)
	violations = append(violations, checkRuleHTTPEdgeBoundaries(pf, rules)...)
	violations = append(violations, checkRule4SPIImports(pf, rules)...)
	violations = append(violations, checkRule4CrossDomainImports(pf, rules)...)
	violations = append(violations, checkRule4DomainTopLevelSubdir(pf, rules)...)
	violations = append(violations, checkDomainLayers(pf, rules)...)
	violations = append(violations, checkRuleIntegrationTestOnly(pf, rules)...)
	violations = append(violations, checkRuleNoDockerInTests(pf, rules)...)
	violations = append(violations, checkRuleGDomainRootNoInternalExports(pf, rules)...)
	violations = append(violations, checkRule5NoCrossDomainDBTx(pf, rules, dbTypes)...)
	return violations
}

func isSkippedWalkDir(base string) bool {
	return strings.HasPrefix(base, ".") || base == vendorDir || base == nodeModulesDir
}

func inAnyDir(name string, dirs []string) bool {
	for _, dir := range dirs {
		if strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}
