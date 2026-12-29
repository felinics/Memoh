package policy

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	googleUUIDImportPath      = "github.com/google/uuid"
	structPBImportPath        = "google.golang.org/protobuf/types/known/structpb"
	legacyJSONImportPath      = "encoding/json"
	pgxImportPath             = "github.com/jackc/pgx/v5"
	connectImportPath         = "connectrpc.com/connect" // matches both v1 and connectrpc.com/connect/v2/* via packageWithin
	connectV2ImportPath       = "connectrpc.com/connect/v2"
	protobufImportPath        = "google.golang.org/protobuf"
	dbImportPath              = modulePath + "/server/kernel/db"
	httpkitImportPath         = modulePath + "/server/kernel/httpkit"
	rpckitImportPath          = modulePath + "/server/kernel/rpckit"
	webauthnImportPath        = "github.com/go-webauthn/webauthn"
	riverImportPath           = "github.com/riverqueue/river"
	sentryImportPath          = "github.com/getsentry/sentry-go"
	goMailImportPath          = "github.com/wneessen/go-mail"
	goldmarkImportPath        = "github.com/yuin/goldmark"
	htmlTemplateImportPath    = "html/template"
	netSMTPImportPath         = "net/smtp"
	ruleNoRawRiver            = "rule_no_raw_river"
	ruleNoRawSentry           = "rule_no_raw_sentry"
	ruleOSSNotifNoEmailDriver = "rule_oss_notifications_no_email_driver"
	ruleBannedImport          = "rule4_banned_import"
	ruleSPIImport             = "rule4_spi_import"
	ruleDomainTopLevelSubdir  = "rule4_domain_top_level_subdir"
	internalSubpkgName        = "internal"
)

// --- Rule 4: server/kernel/db/raw strict import allowlist, SPI imports & banned imports ---

func checkRule4BannedImports(pf parsedGoFile) []Violation {
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		switch {
		case forbiddenCLIImport(pf.relPath, pkgPath):
			out = append(out, Violation{
				Rule:    ruleBannedImport,
				File:    pf.relPath,
				Line:    pf.fset.Position(imp.Pos()).Line,
				Message: fmt.Sprintf("CLI entry or command package must not import %q", pkgPath),
			})
		case packageWithin(pkgPath, googleUUIDImportPath):
			out = append(out, Violation{
				Rule:    ruleBannedImport,
				File:    pf.relPath,
				Line:    pf.fset.Position(imp.Pos()).Line,
				Message: fmt.Sprintf("package must not import %q (use Go 1.27 stdlib uuid or server/kernel/typeid)", pkgPath),
			})
		case packageWithin(pkgPath, structPBImportPath):
			out = append(out, Violation{
				Rule:    ruleBannedImport,
				File:    pf.relPath,
				Line:    pf.fset.Position(imp.Pos()).Line,
				Message: fmt.Sprintf("package must not import %q (use typed Protobuf oneof or bytes)", pkgPath),
			})
		case pkgPath == legacyJSONImportPath:
			out = append(out, Violation{
				Rule:    ruleBannedImport,
				File:    pf.relPath,
				Line:    pf.fset.Position(imp.Pos()).Line,
				Message: fmt.Sprintf("package must not import v1 %q (use Go 1.27 encoding/json/v2 and encoding/json/jsontext)", pkgPath),
			})
		}
	}
	return out
}

func checkRule4RawImportAllowlist(pf parsedGoFile) []Violation {
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || pkgPath != rawImportPath {
			continue
		}
		if !isAllowedRawImporter(pf.relDir) {
			pos := pf.fset.Position(imp.Pos())
			out = append(out, Violation{
				Rule:    "rule4_db_raw_allowlist",
				File:    pf.relPath,
				Line:    pos.Line,
				Message: fmt.Sprintf("package dir %q is not allowed to import %q", pf.relDir, rawImportPath),
			})
		}
	}
	return out
}

func isAllowedRawImporter(relDir string) bool {
	switch relDir {
	case "server/kernel/db", "server/kernel/db/raw", "server/kernel/db/dbtest", "server/kernel/jobs", "server/kernel/events":
		return true
	}
	parts := strings.Split(relDir, "/")
	return len(parts) == 5 && parts[0] == "server" && parts[1] == "domains" && parts[2] != "" && parts[3] == internalSubpkgName && parts[4] == "store"
}

func checkRuleNoRawRiver(pf parsedGoFile, rules Rules) []Violation {
	if isAllowedRiverImporter(pf.relDir, rules.Module) {
		return nil
	}
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !packageWithin(pkgPath, riverImportPath) {
			continue
		}
		out = append(out, Violation{
			Rule:    ruleNoRawRiver,
			File:    pf.relPath,
			Line:    pf.fset.Position(imp.Pos()).Line,
			Message: fmt.Sprintf("package %q must not import %q directly (use server/kernel/jobs facade instead)", pf.relDir, pkgPath),
		})
	}
	return out
}

func isAllowedRiverImporter(relDir, module string) bool {
	if module != modulePath {
		return false
	}
	return relDir == "server/kernel/jobs" || strings.HasPrefix(relDir, "server/kernel/jobs/")
}

func checkRuleNoRawSentry(pf parsedGoFile, rules Rules) []Violation {
	if isAllowedSentryImporter(pf.relDir, rules.Module) {
		return nil
	}
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !packageWithin(pkgPath, sentryImportPath) {
			continue
		}
		out = append(out, Violation{
			Rule:    ruleNoRawSentry,
			File:    pf.relPath,
			Line:    pf.fset.Position(imp.Pos()).Line,
			Message: fmt.Sprintf("package %q must not import %q directly (use server/kernel/telemetry error tracking instead)", pf.relDir, pkgPath),
		})
	}
	return out
}

func isAllowedSentryImporter(relDir, module string) bool {
	if module != modulePath {
		return false
	}
	return relDir == "server/kernel/telemetry" || strings.HasPrefix(relDir, "server/kernel/telemetry/")
}

func checkRuleOSSNotificationsNoEmailDriver(pf parsedGoFile, rules Rules) []Violation {
	if rules.Module != modulePath || !strings.HasPrefix(pf.relPath, "server/domains/notifications/") {
		return nil
	}
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !isForbiddenOSSNotificationImport(pkgPath) {
			continue
		}
		out = append(out, Violation{
			Rule:    ruleOSSNotifNoEmailDriver,
			File:    pf.relPath,
			Line:    pf.fset.Position(imp.Pos()).Line,
			Message: fmt.Sprintf("package %q must not import email/HTML package %q (OSS notifications is scoped to plain-text inbox and preferences)", pf.relDir, pkgPath),
		})
	}
	return out
}

func isForbiddenOSSNotificationImport(pkgPath string) bool {
	for _, forbidden := range []string{
		goMailImportPath,
		goldmarkImportPath,
		htmlTemplateImportPath,
		netSMTPImportPath,
	} {
		if packageWithin(pkgPath, forbidden) {
			return true
		}
	}
	return false
}

func checkRule4SPIImports(pf parsedGoFile, rules Rules) []Violation {
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		targetOwner, subPkg, isDomainPkg := domainTargetFromImportPath(pkgPath, rules)
		if !isDomainPkg || !isSPISubpkg(subPkg) {
			continue
		}
		if isAllowedSPIImporter(pf, targetOwner, rules) {
			continue
		}
		out = append(out, Violation{
			Rule:    ruleSPIImport,
			File:    pf.relPath,
			Line:    pf.fset.Position(imp.Pos()).Line,
			Message: fmt.Sprintf("package %q is not allowed to import domain SPI %q", pf.relDir, pkgPath),
		})
	}
	return out
}

func isAllowedSPIImporter(pf parsedGoFile, targetOwner string, rules Rules) bool {
	if owner, _, isDomain := domainRelPathFromFile(pf.relPath, rules.Module); isDomain && owner == targetOwner {
		return true
	}
	if isBootstrapDir(pf.relDir) {
		if rules.isHostModule() {
			return true
		}
		return strings.HasPrefix(targetOwner, modulePath+"/server/domains/")
	}
	if pf.relDir == "server/e2e/harness" && !rules.isHostModule() {
		return strings.HasPrefix(targetOwner, modulePath+"/server/domains/")
	}
	if rules.isHostModule() && strings.HasPrefix(targetOwner, modulePath+"/server/domains/") {
		return strings.HasPrefix(pf.relPath, "server/domains/")
	}
	return false
}

func isBootstrapDir(relDir string) bool {
	return relDir == "server/bootstrap" || strings.HasPrefix(relDir, "server/bootstrap/")
}

func checkRule4CrossDomainImports(pf parsedGoFile, rules Rules) []Violation {
	ownerKey, _, ok := domainRelPathFromFile(pf.relPath, rules.Module)
	if !ok {
		return nil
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
		targetOwner, subPkg, isDomainPkg := domainTargetFromImportPath(pkgPath, rules)
		if !isDomainPkg || targetOwner == ownerKey {
			continue
		}
		if subPkg == publicSubpkgName || strings.HasPrefix(subPkg, publicSubpkgName+"/") || isSPISubpkg(subPkg) {
			continue
		}
		pos := pf.fset.Position(imp.Pos())
		out = append(out, Violation{
			Rule:    "rule4_cross_domain_import",
			File:    pf.relPath,
			Line:    pos.Line,
			Message: fmt.Sprintf("domain %q must only import peer domain %q via its public/ package, got %q", ownerKey, targetOwner, pkgPath),
		})
	}
	return out
}

func domainRelPathFromFile(relPath, module string) (string, string, bool) {
	rest, found := strings.CutPrefix(relPath, "server/domains/")
	domain, rel, hasSlash := strings.Cut(rest, "/")
	if !found || !hasSlash || domain == "" || rel == "" {
		return "", "", false
	}
	return module + "/server/domains/" + domain, rel, true
}

func domainTargetFromImportPath(pkgPath string, rules Rules) (string, string, bool) {
	for _, mod := range rules.domainModulePrefixes() {
		prefix := mod + "/server/domains/"
		if rest, found := strings.CutPrefix(pkgPath, prefix); found && rest != "" {
			domain, subPkg, _ := strings.Cut(rest, "/")
			return prefix + domain, subPkg, true
		}
	}
	return "", "", false
}

func isSPISubpkg(subPkg string) bool {
	return subPkg == spiSubpkgName || strings.HasPrefix(subPkg, spiSubpkgName+"/")
}

func isAnyDomainSPIImport(pkgPath string, rules Rules) bool {
	_, subPkg, isDomainPkg := domainTargetFromImportPath(pkgPath, rules)
	return isDomainPkg && isSPISubpkg(subPkg)
}

func checkRule4DomainTopLevelSubdir(pf parsedGoFile, rules Rules) []Violation {
	owner, rel, ok := domainRelPathFromFile(pf.relPath, rules.Module)
	if !ok {
		return nil
	}
	topDir, _, hasSlash := strings.Cut(rel, "/")
	if !hasSlash || isAllowedDomainTopLevelSubdir(topDir) {
		return nil
	}
	return []Violation{{
		Rule:    ruleDomainTopLevelSubdir,
		File:    pf.relPath,
		Line:    1,
		Message: fmt.Sprintf("domain %q top-level subdirectory %q is not allowed (only public/, spi/, and internal/ are permitted)", owner, topDir),
	}}
}

func isAllowedDomainTopLevelSubdir(dir string) bool {
	return dir == publicSubpkgName || dir == spiSubpkgName || dir == internalSubpkgName
}

func checkDomainLayers(pf parsedGoFile, rules Rules) []Violation {
	owner, rel, ok := domainRelPathFromFile(pf.relPath, rules.Module)
	if !ok {
		return nil
	}
	if topDir, _, hasSlash := strings.Cut(rel, "/"); hasSlash && !isAllowedDomainTopLevelSubdir(topDir) {
		return nil
	}
	isTestFile := strings.HasSuffix(pf.relPath, "_test.go")
	var out []Violation
	for _, imp := range pf.astFile.Imports {
		pkg, err := strconv.Unquote(imp.Path.Value)
		if err != nil || permittedLayerImport(rel, pkg, owner, isTestFile, rules) {
			continue
		}
		out = append(out, Violation{
			Rule:    "rule4_domain_layer_import",
			File:    pf.relPath,
			Line:    pf.fset.Position(imp.Pos()).Line,
			Message: fmt.Sprintf("domain layer may not import %q", pkg),
		})
	}
	return out
}

func permittedLayerImport(rel, pkg, owner string, isTestFile bool, rules Rules) bool {
	if !isStorePackageFile(rel) && packageWithin(pkg, owner+"/internal/store/sqlcgen") {
		return false
	}
	switch {
	case strings.HasPrefix(rel, "public/"):
		return permittedPublicImport(pkg, owner, rules)
	case strings.HasPrefix(rel, "spi/"):
		return permittedSPIImport(pkg, owner, rules)
	case strings.HasPrefix(rel, "internal/"):
		return permittedInternalLayerImport(rel, pkg, owner, isTestFile, rules)
	case !strings.Contains(rel, "/"):
		return permittedDomainRootImport(pkg, isTestFile, rules)
	}
	return false
}

func permittedDomainRootImport(pkg string, isTestFile bool, rules Rules) bool {
	if isTestFile {
		return true
	}
	for _, forbidden := range []string{
		connectImportPath,
		pgxImportPath,
		protobufImportPath,
		rpckitImportPath + "/rpckittest",
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	return !isGeneratedProtoImport(pkg, rules)
}

func permittedInternalLayerImport(rel, pkg, owner string, isTestFile bool, rules Rules) bool {
	switch {
	case strings.HasPrefix(rel, "internal/domain/"):
		return permittedDomainImport(pkg, owner, rules)
	case strings.HasPrefix(rel, "internal/metrics/"):
		return permittedMetricsImport(pkg, owner, rules)
	case strings.HasPrefix(rel, "internal/service/"):
		return permittedServiceImport(pkg, owner, isTestFile, rules)
	case strings.HasPrefix(rel, "internal/wiring/"):
		return permittedWiringImport(pkg, owner, rules)
	case strings.HasPrefix(rel, "internal/jobs/"), strings.HasPrefix(rel, "internal/consumer/"):
		return permittedAsyncAdapterImport(pkg, owner, rules)
	case strings.HasPrefix(rel, "internal/transport/"):
		return permittedTransportImport(pkg, owner)
	case strings.HasPrefix(rel, "internal/store/"):
		return permittedStoreImport(pkg, owner, isTestFile, rules)
	case strings.HasPrefix(rel, "internal/integration/"):
		return !packageWithin(pkg, rawImportPath) && !isBootstrapImport(pkg, rules)
	default:
		return permittedInternalHelperImport(pkg, owner, rules)
	}
}

func permittedInternalHelperImport(pkg, owner string, rules Rules) bool {
	for _, forbidden := range []string{
		owner + "/internal/store",
		owner + "/internal/transport",
		pgxImportPath,
		rawImportPath,
		connectImportPath,
		rpckitImportPath,
		protobufImportPath,
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	return !isGeneratedProtoImport(pkg, rules)
}

func permittedWiringImport(pkg, owner string, rules Rules) bool {
	for _, forbidden := range []string{
		owner + "/internal/store/sqlcgen",
		owner + "/internal/transport",
		pgxImportPath,
		rawImportPath,
		connectImportPath,
		rpckitImportPath,
		protobufImportPath,
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	return !strings.HasPrefix(pkg, owner+"/internal/store/") && !isGeneratedProtoImport(pkg, rules)
}

func isStorePackageFile(rel string) bool {
	return path.Dir(rel) == "internal/store" || strings.HasPrefix(rel, "internal/store/sqlcgen/")
}

func permittedStoreImport(pkg, owner string, isTestFile bool, rules Rules) bool {
	for _, forbidden := range []string{
		owner + "/internal/transport",
		connectImportPath,
		rpckitImportPath,
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	if isTestFile {
		return true
	}
	for _, forbidden := range []string{
		owner + "/internal/service",
		owner + "/internal/jobs",
		protobufImportPath,
		httpkitImportPath,
		riverImportPath,
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	return !isGeneratedProtoImport(pkg, rules)
}

func permittedTransportImport(pkg, owner string) bool {
	return !packageWithin(pkg, owner+"/internal/store") &&
		!packageWithin(pkg, pgxImportPath) &&
		!packageWithin(pkg, rawImportPath)
}

func permittedAsyncAdapterImport(pkg, owner string, rules Rules) bool {
	for _, forbidden := range []string{
		owner + "/internal/store",
		owner + "/internal/transport",
		pgxImportPath,
		connectImportPath,
		connectV2ImportPath,
		rpckitImportPath,
		rawImportPath,
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	return !isGeneratedProtoImport(pkg, rules)
}

func permittedPublicImport(pkg, owner string, rules Rules) bool {
	if packageWithin(pkg, owner+"/internal") || pkg == owner || isAnyDomainSPIImport(pkg, rules) || !isPureDomainImport(pkg, rules) {
		return false
	}
	return !packageWithin(pkg, dbImportPath)
}

// permittedSPIImport allows kernel/db (for same-transaction db.ScopedReader / db.Reader / db.Tx SPI hooks)
// while forbidding internal domain packages, root cycles, and transport/driver leaks.
func permittedSPIImport(pkg, owner string, rules Rules) bool {
	return !packageWithin(pkg, owner+"/internal") && pkg != owner && isPureDomainImport(pkg, rules)
}

func permittedDomainImport(pkg, owner string, rules Rules) bool {
	if !isPureDomainImport(pkg, rules) {
		return false
	}
	for _, forbidden := range []string{
		"database/sql",
		"net/http",
		dbImportPath,
		owner + "/internal/service",
		owner + "/internal/store",
		owner + "/internal/transport",
		owner + "/internal/jobs",
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	return true
}

func permittedMetricsImport(pkg, owner string, rules Rules) bool {
	for _, forbidden := range []string{
		owner + "/internal/store",
		owner + "/internal/transport",
		owner + "/internal/service",
		owner + "/internal/jobs",
		connectImportPath,
		connectV2ImportPath,
		rpckitImportPath,
		protobufImportPath,
		pgxImportPath,
		rawImportPath,
		httpkitImportPath,
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	return !isGeneratedProtoImport(pkg, rules)
}

func permittedServiceImport(pkg, owner string, isTestFile bool, rules Rules) bool {
	if !isPureDomainImport(pkg, rules) {
		return false
	}
	for _, forbidden := range []string{
		httpkitImportPath,
		webauthnImportPath,
	} {
		if packageWithin(pkg, forbidden) {
			return false
		}
	}
	if pkg == owner+"/internal" {
		return false
	}
	if subPkg, isOwnInternal := strings.CutPrefix(pkg, owner+"/internal/"); isOwnInternal {
		return permittedServiceOwnInternalImport(subPkg, owner, isTestFile, rules)
	}
	return true
}

func permittedServiceOwnInternalImport(subPkg, owner string, isTestFile bool, rules Rules) bool {
	switch subPkg {
	case "domain", "metrics", "store":
		return true
	}
	if subPkg == "service" || strings.HasPrefix(subPkg, "service/") {
		return true
	}
	domainName := path.Base(owner)
	if slices.Contains(rules.AllowedServiceInternalPackages[domainName], subPkg) {
		return true
	}
	if isTestFile && !strings.Contains(subPkg, "/") && strings.HasSuffix(subPkg, "test") {
		return true
	}
	return false
}

func isPureDomainImport(pkg string, rules Rules) bool {
	for _, prefix := range []string{
		pgxImportPath,
		riverImportPath,
		connectImportPath,
		connectV2ImportPath,
		rpckitImportPath,
		protobufImportPath,
		rawImportPath,
	} {
		if packageWithin(pkg, prefix) {
			return false
		}
	}
	return !isGeneratedProtoImport(pkg, rules)
}

func isGeneratedProtoImport(pkg string, rules Rules) bool {
	for _, mod := range rules.domainModulePrefixes() {
		if packageWithin(pkg, mod+"/api/gen") {
			return true
		}
	}
	return false
}

func isBootstrapImport(pkg string, rules Rules) bool {
	for _, mod := range rules.domainModulePrefixes() {
		if packageWithin(pkg, mod+"/server/bootstrap") {
			return true
		}
	}
	return false
}

func packageWithin(pkg, prefix string) bool {
	return pkg == prefix || strings.HasPrefix(pkg, prefix+"/")
}
