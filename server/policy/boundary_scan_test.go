package policy_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/felinics/memoh/v2/server/policy"
)

const (
	ossModulePath                = "github.com/felinics/memoh/v2"
	ruleNoDevToolImports         = "rule_no_dev_tool_imports"
	ruleIAMNoNotificationsImport = "rule_iam_no_notifications_import"
	ruleKernelNoDomainImports    = "rule_kernel_no_domain_imports"
)

type parsedGoFile struct {
	relPath string
	fset    *token.FileSet
	astFile *ast.File
}

func loadLiveRepo(rootDir string) (map[string]string, error) {
	files, _, err := policy.LoadModule(rootDir)
	return files, err
}

func evaluateBoundaries(files map[string]string) ([]policy.Violation, error) {
	violations, err := policy.Check(files, policy.Rules{
		Module:      ossModulePath,
		ContextDirs: []string{"server/domains", "server/bootstrap"},
		ErrorDirs:   []string{"server/domains", "server/kernel", "server/bootstrap", "cli/clikit"},
		AllowedServiceTestInternalPackages: map[string][]string{
			"notifications": {"templates"},
		},
	})
	if err != nil {
		return nil, err
	}

	kernelViolations, err := evaluateKernelRule1(files)
	if err != nil {
		return nil, err
	}
	violations = append(violations, kernelViolations...)

	kernelImportViolations, err := evaluateRuleKernelNoDomainImports(files)
	if err != nil {
		return nil, err
	}
	violations = append(violations, kernelImportViolations...)

	devToolViolations, err := evaluateRuleNoDevToolImports(files)
	if err != nil {
		return nil, err
	}
	violations = append(violations, devToolViolations...)

	iamCouplingViolations, err := evaluateRuleIAMNoNotificationsImport(files)
	if err != nil {
		return nil, err
	}
	violations = append(violations, iamCouplingViolations...)
	return violations, nil
}

func evaluateRuleKernelNoDomainImports(files map[string]string) ([]policy.Violation, error) {
	var violations []policy.Violation
	for _, relPath := range slices.Sorted(maps.Keys(files)) {
		if !isKernelPath(relPath) {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, relPath, files[relPath], parser.ImportsOnly)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", relPath, err)
		}
		for _, imp := range file.Imports {
			if imp.Path == nil {
				continue
			}
			pkgPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			if isKernelForbiddenImportPath(pkgPath) {
				violations = append(violations, policy.Violation{
					Rule:    ruleKernelNoDomainImports,
					File:    relPath,
					Line:    fset.Position(imp.Pos()).Line,
					Message: fmt.Sprintf("kernel package %q must not import higher-level package %q", relPath, pkgPath),
				})
			}
		}
	}
	return violations, nil
}

func isKernelForbiddenImportPath(pkgPath string) bool {
	for _, prefix := range []string{
		ossModulePath + "/server/domains",
		ossModulePath + "/server/bootstrap",
		ossModulePath + "/server/cmd",
		ossModulePath + "/cli/memoh",
		ossModulePath + "/cli/memohcli",
	} {
		if pkgPath == prefix || strings.HasPrefix(pkgPath, prefix+"/") {
			return true
		}
	}
	return false
}

func evaluateRuleIAMNoNotificationsImport(files map[string]string) ([]policy.Violation, error) {
	const forbiddenPrefix = ossModulePath + "/server/domains/notifications"
	var violations []policy.Violation
	for _, relPath := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasPrefix(relPath, "server/domains/iam/") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, relPath, files[relPath], parser.ImportsOnly)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", relPath, err)
		}
		for _, imp := range file.Imports {
			if imp.Path == nil {
				continue
			}
			pkgPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			if pkgPath == forbiddenPrefix || strings.HasPrefix(pkgPath, forbiddenPrefix+"/") {
				violations = append(violations, policy.Violation{
					Rule:    ruleIAMNoNotificationsImport,
					File:    relPath,
					Line:    fset.Position(imp.Pos()).Line,
					Message: fmt.Sprintf("server/domains/iam package %q must not import %q (use server/domains/iam/spi.OutboundMailer or domain events instead)", relPath, pkgPath),
				})
			}
		}
	}
	return violations, nil
}

func evaluateRuleNoDevToolImports(files map[string]string) ([]policy.Violation, error) {
	var violations []policy.Violation
	for _, relPath := range slices.Sorted(maps.Keys(files)) {
		if !isProdRuntimePath(relPath) {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, relPath, files[relPath], parser.ImportsOnly)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", relPath, err)
		}
		for _, imp := range file.Imports {
			if imp.Path == nil {
				continue
			}
			pkgPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil || !isDevToolImportPath(pkgPath) {
				continue
			}
			violations = append(violations, policy.Violation{
				Rule:    ruleNoDevToolImports,
				File:    relPath,
				Line:    fset.Position(imp.Pos()).Line,
				Message: fmt.Sprintf("production package %q must not import dev/tooling package %q", relPath, pkgPath),
			})
		}
	}
	return violations, nil
}

func isProdRuntimePath(relPath string) bool {
	for _, prefix := range []string{"server/kernel/", "server/domains/", "server/bootstrap/", "cli/", "server/cmd/memoh-oss/"} {
		if strings.HasPrefix(relPath, prefix) {
			return true
		}
	}
	return false
}

func isDevToolImportPath(pkgPath string) bool {
	for _, forbidden := range []string{ossModulePath + "/server/tools", ossModulePath + "/server/cmd/seed", ossModulePath + "/server/policy", ossModulePath + "/server/e2e"} {
		if pkgPath == forbidden || strings.HasPrefix(pkgPath, forbidden+"/") {
			return true
		}
	}
	return false
}

func evaluateKernelRule1(files map[string]string) ([]policy.Violation, error) {
	var violations []policy.Violation
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !isKernelPath(name) {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		violations = append(violations, checkRule1KernelAST(parsedGoFile{name, fset, file})...)
	}
	return violations, nil
}

func isKernelPath(name string) bool {
	return name == "server/kernel" || strings.HasPrefix(name, "server/kernel/") ||
		name == "cli/clikit" || strings.HasPrefix(name, "cli/clikit/")
}
