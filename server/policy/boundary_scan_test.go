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
	ruleAgentCLIImports          = "rule_agentcli_imports"
)

type parsedGoFile struct {
	relPath string
	fset    *token.FileSet
	astFile *ast.File
}

func loadLiveRepo(rootDir string) (map[string]string, error) {
	return policy.LoadModule(rootDir)
}

func evaluateBoundaries(files map[string]string) ([]policy.Violation, error) {
	violations, err := policy.Check(files, policy.Rules{
		Module:      ossModulePath,
		ContextDirs: []string{"server/domains", "server/bootstrap"},
		ErrorDirs:   []string{"server/domains", "server/kernel", "server/bootstrap", "cli/clikit"},
		AllowedServiceInternalPackages: map[string][]string{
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

	runtimeViolations, err := evaluateRuntimeImports(files)
	if err != nil {
		return nil, err
	}
	violations = append(violations, runtimeViolations...)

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
			if isKernelForbiddenImportPath(relPath, pkgPath) {
				violations = append(violations, policy.Violation{
					Rule:    ruleKernelNoDomainImports,
					File:    relPath,
					Line:    fset.Position(imp.Pos()).Line,
					Message: fmt.Sprintf("kernel package %q must not import disallowed package %q", relPath, pkgPath),
				})
			}
		}
	}
	return violations, nil
}

func isKernelForbiddenImportPath(relPath, pkgPath string) bool {
	for _, prefix := range []string{
		ossModulePath + "/server/domains",
		ossModulePath + "/server/bootstrap",
		ossModulePath + "/server/cmd",
		ossModulePath + "/daemon",
	} {
		if matchesPackagePrefix(pkgPath, prefix) {
			return true
		}
	}

	isTest := strings.HasSuffix(relPath, "_test.go")
	isServerKernel := relPath == "server/kernel" || strings.HasPrefix(relPath, "server/kernel/")

	if matchesPackagePrefix(pkgPath, ossModulePath+"/cli") {
		if isServerKernel || !matchesPackagePrefix(pkgPath, ossModulePath+"/cli/clikit") {
			return true
		}
	}

	if matchesPackagePrefix(pkgPath, ossModulePath+"/server/db") {
		if isServerKernel && isTest && matchesPackagePrefix(pkgPath, ossModulePath+"/server/db/migrations") {
			return false
		}
		return true
	}

	if !isTest && matchesPackagePrefix(pkgPath, ossModulePath+"/api/gen/go/memoh") {
		if matchesPackagePrefix(pkgPath, ossModulePath+"/api/gen/go/memoh/common") {
			return false
		}
		if strings.HasPrefix(relPath, "server/kernel/events/") && matchesPackagePrefix(pkgPath, ossModulePath+"/api/gen/go/memoh/events") {
			return false
		}
		return true
	}

	return false
}

func matchesPackagePrefix(pkgPath, prefix string) bool {
	return pkgPath == prefix || strings.HasPrefix(pkgPath, prefix+"/")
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

func evaluateRuntimeImports(files map[string]string) ([]policy.Violation, error) {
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
			if unqErr != nil {
				continue
			}
			var rule, message string
			switch {
			case isDevToolImportPath(pkgPath):
				rule = ruleNoDevToolImports
				message = fmt.Sprintf("production package %q must not import dev/tooling package %q", relPath, pkgPath)
			case strings.HasPrefix(relPath, "cli/agentcli/") && isAgentCLIForbiddenImport(pkgPath):
				rule = ruleAgentCLIImports
				message = fmt.Sprintf("agent CLI package %q must not import %q", relPath, pkgPath)
			default:
				continue
			}
			violations = append(violations, policy.Violation{
				Rule:    rule,
				File:    relPath,
				Line:    fset.Position(imp.Pos()).Line,
				Message: message,
			})
		}
	}
	return violations, nil
}

func isAgentCLIForbiddenImport(pkgPath string) bool {
	lower := strings.ToLower(pkgPath)
	if strings.Contains(lower, "/admin/") || strings.HasSuffix(lower, "/admin") || strings.Contains(lower, "adminv1") {
		return true
	}
	if !matchesPackagePrefix(pkgPath, ossModulePath) {
		first, _, _ := strings.Cut(pkgPath, "/")
		if !strings.Contains(first, ".") {
			return matchesPackagePrefix(pkgPath, "database")
		}
		return !matchesPackagePrefix(pkgPath, "connectrpc.com/connect/v2") &&
			!matchesPackagePrefix(pkgPath, "google.golang.org/protobuf")
	}
	if pkgPath == ossModulePath+"/server/kernel/httpclient" {
		return false
	}
	for _, prefix := range []string{
		"api/gen/go/memoh/agentsession/v1",
		"api/gen/go/memoh/common/v1",
		"api/gen/go/memoh/iam/v1",
		"api/gen/go/memoh/llmrequests/v1",
		"cli/agentcli",
		"cli/clikit",
		"server/kernel/httpkit",
		"server/kernel/typeid",
	} {
		if matchesPackagePrefix(pkgPath, ossModulePath+"/"+prefix) {
			return false
		}
	}
	return true
}

func isProdRuntimePath(relPath string) bool {
	if strings.HasPrefix(relPath, "server/cmd/seed/") {
		return false
	}
	for _, prefix := range []string{"server/kernel/", "server/domains/", "server/bootstrap/", "cli/", "daemon/", "server/cmd/"} {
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
		if !isKernelPath(name) || strings.HasSuffix(name, "_test.go") {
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
