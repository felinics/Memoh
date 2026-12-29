package main

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	pg_query "github.com/pganalyze/pg_query_go/v18"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const maxMigrationLockTimeout = 2 * time.Second

type timeoutSetting struct {
	raw       string
	isLiteral bool
	isLocal   bool
	isReset   bool
}

type withClauseStmt interface {
	GetWithClause() *pg_query.WithClause
}

type dmlRelationStmt interface {
	withClauseStmt
	GetRelation() *pg_query.RangeVar
}

type publicMigrationContext struct {
	createdTables            map[string]bool
	createdIndexes           map[string]bool
	createdOwners            map[string]string
	mutatedPreexistingOwners map[string]string
}

type publicDDLTarget struct {
	op          string
	ref         sqllex.TableRef
	isIndex     bool
	isCreate    bool
	ifNotExists bool
}

func checkMigrationSectionTimeouts(stmts []parsedMigrationStmt, displayPath, sectionLabel string, noTx bool) []Violation {
	lockViols := validateLockTimeoutSettings(
		collectTimeoutSettingsAST(stmts, "lock_timeout"), displayPath, sectionLabel, noTx,
	)
	stmtViols := validateStatementTimeoutSettings(
		collectTimeoutSettingsAST(stmts, "statement_timeout"), displayPath, sectionLabel, noTx,
	)
	violations := make([]Violation, 0, len(lockViols)+len(stmtViols))
	violations = append(violations, lockViols...)
	return append(violations, stmtViols...)
}

func validateLockTimeoutSettings(settings []timeoutSetting, displayPath, sectionLabel string, noTx bool) []Violation {
	if !hasActiveTimeoutSetting(settings) {
		return []Violation{{
			Check:   checkMigrationTimeouts,
			File:    displayPath,
			Message: fmt.Sprintf("missing lock_timeout in %q section", sectionLabel),
		}}
	}
	var violations []Violation
	for _, setting := range settings {
		if msg := validateLockTimeoutSetting(setting, sectionLabel, noTx); msg != "" {
			violations = append(violations, Violation{
				Check:   checkMigrationTimeouts,
				File:    displayPath,
				Message: msg,
			})
		}
	}
	return violations
}

func validateStatementTimeoutSettings(settings []timeoutSetting, displayPath, sectionLabel string, noTx bool) []Violation {
	if !hasActiveTimeoutSetting(settings) {
		return []Violation{{
			Check:   checkMigrationTimeouts,
			File:    displayPath,
			Message: fmt.Sprintf("missing statement_timeout in %q section", sectionLabel),
		}}
	}
	var violations []Violation
	for _, setting := range settings {
		if msg := validateStatementTimeoutSetting(setting, sectionLabel, noTx); msg != "" {
			violations = append(violations, Violation{
				Check:   checkMigrationTimeouts,
				File:    displayPath,
				Message: msg,
			})
		}
	}
	return violations
}

func hasActiveTimeoutSetting(settings []timeoutSetting) bool {
	for _, s := range settings {
		if !s.isReset {
			return true
		}
	}
	return false
}

func collectTimeoutSettingsAST(stmts []parsedMigrationStmt, param string) []timeoutSetting {
	var out []timeoutSetting
	for _, s := range stmts {
		if s.inFunction || s.node == nil {
			continue
		}
		if vs := s.node.GetVariableSetStmt(); vs != nil {
			if setting, ok := extractVariableSetTimeout(vs, param); ok {
				out = append(out, setting)
			}
			continue
		}
		if s.node.GetCreateFunctionStmt() != nil || s.node.GetDoStmt() != nil {
			continue
		}
		walkAST(s.node, func(n any) bool {
			fc, ok := n.(*pg_query.FuncCall)
			if !ok {
				return true
			}
			if setting, matched := extractSetConfigTimeout(fc, param); matched {
				out = append(out, setting)
			}
			return true
		})
	}
	return out
}

func extractVariableSetTimeout(vs *pg_query.VariableSetStmt, param string) (timeoutSetting, bool) {
	if vs.GetKind() == pg_query.VariableSetKind_VAR_RESET_ALL {
		return timeoutSetting{raw: "RESET ALL", isLiteral: true, isLocal: vs.GetIsLocal(), isReset: true}, true
	}
	if !strings.EqualFold(vs.GetName(), param) {
		return timeoutSetting{}, false
	}
	switch vs.GetKind() {
	case pg_query.VariableSetKind_VAR_SET_VALUE:
		if len(vs.GetArgs()) == 0 {
			return timeoutSetting{isLocal: vs.GetIsLocal()}, true
		}
		setting := extractTimeoutLiteralNode(vs.GetArgs()[0])
		setting.isLocal = vs.GetIsLocal()
		return setting, true
	case pg_query.VariableSetKind_VAR_SET_DEFAULT:
		return timeoutSetting{raw: "DEFAULT", isLiteral: true, isLocal: vs.GetIsLocal(), isReset: true}, true
	case pg_query.VariableSetKind_VAR_RESET:
		return timeoutSetting{raw: "RESET " + param, isLiteral: true, isLocal: vs.GetIsLocal(), isReset: true}, true
	default:
		return timeoutSetting{}, false
	}
}

func extractSetConfigTimeout(fc *pg_query.FuncCall, param string) (timeoutSetting, bool) {
	schema, name := funcCallParts(fc)
	if (schema != "" && schema != schemaPGCatalog) || name != "set_config" {
		return timeoutSetting{}, false
	}
	args := fc.GetArgs()
	if len(args) < 2 {
		return timeoutSetting{}, false
	}
	first := unwrapTypeCast(args[0]).GetAConst()
	if first == nil || first.GetSval() == nil || !strings.EqualFold(first.GetSval().GetSval(), param) {
		return timeoutSetting{}, false
	}
	setting := extractTimeoutLiteralNode(args[1])
	if len(args) >= 3 {
		setting.isLocal = isSetConfigLocalArg(args[2])
	}
	return setting, true
}

func isSetConfigLocalArg(node *pg_query.Node) bool {
	base := unwrapTypeCast(node)
	if base == nil {
		return true
	}
	if ac := base.GetAConst(); ac != nil && ac.GetBoolval() != nil {
		return ac.GetBoolval().GetBoolval()
	}
	// Treat non-literal is_local conservatively as potentially transaction-local.
	return true
}

func extractTimeoutLiteralNode(node *pg_query.Node) timeoutSetting {
	base := unwrapTypeCast(node)
	if base == nil {
		return timeoutSetting{}
	}
	if ac := base.GetAConst(); ac != nil {
		switch {
		case ac.GetSval() != nil:
			return timeoutSetting{raw: ac.GetSval().GetSval(), isLiteral: true}
		case ac.GetIval() != nil:
			return timeoutSetting{raw: strconv.FormatInt(int64(ac.GetIval().GetIval()), 10), isLiteral: true}
		case ac.GetFval() != nil:
			return timeoutSetting{raw: ac.GetFval().GetFval(), isLiteral: true}
		}
	}
	if ae := base.GetAExpr(); ae != nil && ae.GetKind() == pg_query.A_Expr_Kind_AEXPR_OP && ae.GetLexpr() == nil {
		if ops := nodeStringList(ae.GetName()); len(ops) == 1 && (ops[0] == "-" || ops[0] == "+") {
			inner := extractTimeoutLiteralNode(ae.GetRexpr())
			if inner.isLiteral {
				return timeoutSetting{raw: ops[0] + inner.raw, isLiteral: true}
			}
		}
	}
	return timeoutSetting{}
}

func validateLockTimeoutSetting(setting timeoutSetting, sectionLabel string, noTx bool) string {
	if setting.isReset {
		return fmt.Sprintf("must not reset lock_timeout (%q) in %q section", setting.raw, sectionLabel)
	}
	if noTx && setting.isLocal {
		return fmt.Sprintf(`transaction-local lock_timeout is ignored in "-- +goose NO TRANSACTION" %q section; use session-level SET`, sectionLabel)
	}
	if !setting.isLiteral {
		return fmt.Sprintf("lock_timeout in %q section must be a static literal duration <= %s", sectionLabel, maxMigrationLockTimeout)
	}
	dur, ok := parsePGLockTimeout(setting.raw)
	if !ok || dur < time.Millisecond || dur > maxMigrationLockTimeout {
		return fmt.Sprintf(
			"lock_timeout %q in %q section must be a positive duration in [1ms, %s]",
			setting.raw, sectionLabel, maxMigrationLockTimeout,
		)
	}
	return ""
}

func validateStatementTimeoutSetting(setting timeoutSetting, sectionLabel string, noTx bool) string {
	if setting.isReset {
		return fmt.Sprintf("must not reset statement_timeout (%q) in %q section", setting.raw, sectionLabel)
	}
	if noTx && setting.isLocal {
		return fmt.Sprintf(`transaction-local statement_timeout is ignored in "-- +goose NO TRANSACTION" %q section; use session-level SET`, sectionLabel)
	}
	if !setting.isLiteral {
		return fmt.Sprintf("statement_timeout in %q section must be a static literal duration", sectionLabel)
	}
	return ""
}

func parsePGLockTimeout(raw string) (time.Duration, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "default" {
		return 0, false
	}
	numEnd := scanPGDurationNumber(s)
	if numEnd == 0 {
		return 0, false
	}
	mult, ok := pgDurationUnitMultiplier(strings.TrimSpace(s[numEnd:]))
	if !ok {
		return 0, false
	}
	val, err := strconv.ParseFloat(s[:numEnd], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	if val <= 0 {
		return 0, true
	}
	nanos := val * float64(mult)
	if nanos > float64(maxMigrationLockTimeout) {
		return maxMigrationLockTimeout + time.Nanosecond, true
	}
	return time.Duration(nanos), true
}

func scanPGDurationNumber(s string) int {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	seenDot := false
	for i < len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
			i++
			continue
		}
		if c == '.' && !seenDot {
			seenDot = true
			i++
			continue
		}
		break
	}
	if digits == 0 {
		return 0
	}
	return i
}

func pgDurationUnitMultiplier(unit string) (time.Duration, bool) {
	switch unit {
	case "", "ms":
		return time.Millisecond, true
	case "us":
		return time.Microsecond, true
	case "s":
		return time.Second, true
	case "min":
		return time.Minute, true
	case "h":
		return time.Hour, true
	case "d":
		return 24 * time.Hour, true
	default:
		return 0, false
	}
}

func checkConcurrentIndexRulesAST(fullContent string, stmts []parsedMigrationStmt, displayPath, expectedSchema string) []Violation {
	noTx := hasGooseNoTransaction(fullContent)
	droppedConcurrently := make(map[string]bool)
	var violations []Violation

	for _, s := range stmts {
		if ds := s.node.GetDropStmt(); ds != nil {
			recordDroppedConcurrentIndexesAST(ds, expectedSchema, droppedConcurrently)
			continue
		}
		if idx := s.node.GetIndexStmt(); idx != nil && idx.GetConcurrent() {
			if v, ok := checkCreateConcurrentIndexAST(idx, noTx, displayPath, expectedSchema, droppedConcurrently); ok {
				violations = append(violations, v)
			}
		}
	}
	return violations
}

func qualifiedIndexKey(schema, name, defaultSchema string) string {
	resolved := strings.ToLower(strings.TrimSpace(schema))
	if resolved == "" {
		resolved = strings.ToLower(strings.TrimSpace(defaultSchema))
	}
	return resolved + "." + strings.ToLower(strings.TrimSpace(name))
}

func recordDroppedConcurrentIndexesAST(ds *pg_query.DropStmt, expectedSchema string, dropped map[string]bool) {
	if ds.GetRemoveType() != pg_query.ObjectType_OBJECT_INDEX || !ds.GetConcurrent() || !ds.GetMissingOk() {
		return
	}
	for _, obj := range ds.GetObjects() {
		list := obj.GetList()
		if list == nil {
			continue
		}
		ref, ok := listToTableRef(list.GetItems())
		if !ok {
			continue
		}
		if ref.Schema == "" ||
			strings.EqualFold(ref.Schema, expectedSchema) ||
			(expectedSchema != schemaPublic && strings.EqualFold(ref.Schema, schemaPublic)) {
			dropped[qualifiedIndexKey(ref.Schema, ref.Table, expectedSchema)] = true
		}
	}
}

func checkCreateConcurrentIndexAST(
	idx *pg_query.IndexStmt,
	noTx bool,
	displayPath, expectedSchema string,
	droppedConcurrently map[string]bool,
) (Violation, bool) {
	uniquePrefix := ""
	if idx.GetUnique() {
		uniquePrefix = "UNIQUE "
	}
	idxName := strings.ToLower(idx.GetIdxname())
	idxLabel := "<unnamed>"
	if idxName != "" {
		idxLabel = idxName
	}
	if !noTx {
		return Violation{
			Check:   checkConcurrentIndexIdempotency,
			File:    displayPath,
			Message: fmt.Sprintf("CREATE %sINDEX CONCURRENTLY %q requires \"-- +goose NO TRANSACTION\"", uniquePrefix, idxLabel),
		}, true
	}
	if idxName == "" {
		return Violation{
			Check: checkConcurrentIndexIdempotency,
			File:  displayPath,
			Message: fmt.Sprintf(
				"CREATE %sINDEX CONCURRENTLY in \"-- +goose NO TRANSACTION\" migration must specify an explicit index name and be preceded by DROP INDEX CONCURRENTLY IF EXISTS",
				uniquePrefix,
			),
		}, true
	}
	relSchema := rangeVarRef(idx.GetRelation()).Schema
	if !droppedConcurrently[qualifiedIndexKey(relSchema, idxName, expectedSchema)] {
		return Violation{
			Check: checkConcurrentIndexIdempotency,
			File:  displayPath,
			Message: fmt.Sprintf(
				"CREATE %sINDEX CONCURRENTLY %q in \"-- +goose NO TRANSACTION\" migration must be preceded by DROP INDEX CONCURRENTLY IF EXISTS (IF NOT EXISTS alone silently skips INVALID indexes)",
				uniquePrefix, idxLabel,
			),
		}, true
	}
	return Violation{}, false
}

func checkAuditGrantsAST(stmts []parsedMigrationStmt, displayPath string) []Violation {
	var violations []Violation
	for _, s := range stmts {
		gs := s.node.GetGrantStmt()
		if gs == nil || !gs.GetIsGrant() || gs.GetObjtype() != pg_query.ObjectType_OBJECT_TABLE {
			continue
		}
		badPriv, privDesc := findForbiddenGrantMutationPriv(gs.GetPrivileges())
		if badPriv == "" {
			continue
		}
		if gs.GetTargtype() == pg_query.GrantTargetType_ACL_TARGET_ALL_IN_SCHEMA {
			violations = append(violations, Violation{
				Check: "check1_immutable_audit_grants",
				File:  displayPath,
				Message: fmt.Sprintf(
					"GRANT %s ON ALL TABLES IN SCHEMA is forbidden (would grant mutation privileges on immutable audit_* and kernel sys_* tables; got privileges %q)",
					badPriv, privDesc,
				),
			})
			continue
		}
		for _, obj := range gs.GetObjects() {
			ref := rangeVarRef(obj.GetRangeVar())
			if !strings.HasPrefix(ref.Table, "audit_") {
				continue
			}
			violations = append(violations, Violation{
				Check:   "check1_immutable_audit_grants",
				File:    displayPath,
				Message: fmt.Sprintf("GRANT on immutable audit table %q must not include %s (got privileges %q)", ref.Canonical(), badPriv, privDesc),
			})
		}
	}
	return violations
}

func findForbiddenGrantMutationPriv(privs []*pg_query.Node) (string, string) {
	if len(privs) == 0 {
		return privAll, privAll
	}
	names := make([]string, 0, len(privs))
	bad := ""
	for _, p := range privs {
		ap := p.GetAccessPriv()
		if ap == nil {
			continue
		}
		name := strings.ToUpper(ap.GetPrivName())
		if name == "" {
			name = privAll
		}
		names = append(names, name)
		if bad == "" && isForbiddenMutationPrivName(name) {
			bad = name
		}
	}
	return bad, strings.Join(names, ", ")
}

func isForbiddenMutationPrivName(upper string) bool {
	switch upper {
	case "UPDATE", "DELETE", "TRUNCATE", privAll:
		return true
	default:
		return false
	}
}

func checkKernelTableOwnershipAST(stmts []parsedMigrationStmt, migrationBaseName, displayPath string) []Violation {
	if strings.HasSuffix(migrationBaseName, "_sys_core.sql") {
		return nil
	}
	var violations []Violation
	for _, s := range stmts {
		violations = append(violations, checkKernelOwnershipNodeTreeAST(s.node, migrationBaseName, displayPath)...)
	}
	return violations
}

func checkKernelOwnershipNodeTreeAST(root *pg_query.Node, migrationBaseName, displayPath string) []Violation {
	if root == nil {
		return nil
	}
	var violations []Violation
	walkAST(root, func(n any) bool {
		violations = append(violations, checkKernelDDLNodeAST(n, migrationBaseName, displayPath)...)
		violations = append(violations, checkKernelDMLNodeAST(n, migrationBaseName, displayPath)...)
		return true
	})
	return violations
}

func checkKernelDDLNodeAST(n any, migrationBaseName, displayPath string) []Violation {
	switch v := n.(type) {
	case *pg_query.AlterTableStmt:
		return checkKernelWriteTargetAST(v.GetRelation(), "ALTER", migrationBaseName, displayPath)
	case *pg_query.IndexStmt:
		return checkKernelWriteTargetAST(v.GetRelation(), "CREATE INDEX on", migrationBaseName, displayPath)
	case *pg_query.CreatePolicyStmt:
		return checkKernelWriteTargetAST(v.GetTable(), "CREATE POLICY on", migrationBaseName, displayPath)
	case *pg_query.AlterPolicyStmt:
		return checkKernelWriteTargetAST(v.GetTable(), "ALTER POLICY on", migrationBaseName, displayPath)
	case *pg_query.CreateTrigStmt:
		return checkKernelWriteTargetAST(v.GetRelation(), "CREATE TRIGGER on", migrationBaseName, displayPath)
	case *pg_query.RenameStmt:
		return checkKernelRenameTargetAST(v, migrationBaseName, displayPath)
	case *pg_query.DropStmt:
		return checkDropKernelOwnershipAST(v, migrationBaseName, displayPath)
	case *pg_query.GrantStmt:
		return checkGrantKernelOwnershipAST(v, migrationBaseName, displayPath)
	default:
		return nil
	}
}

func checkKernelRenameTargetAST(rs *pg_query.RenameStmt, migrationBaseName, displayPath string) []Violation {
	if rs.GetRelation() == nil {
		return nil
	}
	ref := rangeVarRef(rs.GetRelation())
	if !isKernelTableName(ref.Table) && !isKernelIndexName(ref.Table) {
		return nil
	}
	return []Violation{{
		Check:   checkCodeKernelOwnership,
		File:    displayPath,
		Message: fmt.Sprintf("migration %q must not RENAME kernel object %q outside *_sys_core.sql", migrationBaseName, ref.Canonical()),
	}}
}

func checkKernelDMLNodeAST(n any, migrationBaseName, displayPath string) []Violation {
	switch v := n.(type) {
	case *pg_query.InsertStmt:
		return checkKernelWriteTargetAST(v.GetRelation(), "INSERT into", migrationBaseName, displayPath)
	case *pg_query.UpdateStmt:
		return checkKernelWriteTargetAST(v.GetRelation(), "UPDATE", migrationBaseName, displayPath)
	case *pg_query.DeleteStmt:
		return checkKernelWriteTargetAST(v.GetRelation(), "DELETE from", migrationBaseName, displayPath)
	case *pg_query.MergeStmt:
		return checkKernelWriteTargetAST(v.GetRelation(), "MERGE into", migrationBaseName, displayPath)
	case *pg_query.TruncateStmt:
		var violations []Violation
		for _, rel := range v.GetRelations() {
			violations = append(violations, checkKernelWriteTargetAST(rel.GetRangeVar(), "TRUNCATE", migrationBaseName, displayPath)...)
		}
		return violations
	default:
		return nil
	}
}

func checkKernelWriteTargetAST(rv *pg_query.RangeVar, op, migrationBaseName, displayPath string) []Violation {
	if rv == nil {
		return nil
	}
	ref := rangeVarRef(rv)
	if !isKernelTableName(ref.Table) {
		return nil
	}
	return []Violation{{
		Check:   checkCodeKernelOwnership,
		File:    displayPath,
		Message: fmt.Sprintf("migration %q must not %s kernel table %q outside *_sys_core.sql", migrationBaseName, op, ref.Canonical()),
	}}
}

func checkDropKernelOwnershipAST(ds *pg_query.DropStmt, migrationBaseName, displayPath string) []Violation {
	kind, memberDrop, isIndexDrop := dropStmtTargetKind(ds.GetRemoveType())
	if kind == "" {
		return nil
	}
	var violations []Violation
	for _, obj := range ds.GetObjects() {
		ref, ok := extractDropTargetRef(obj, memberDrop)
		if !ok {
			continue
		}
		isKernel := isKernelTableName(ref.Table)
		if isIndexDrop {
			isKernel = isKernelIndexName(ref.Table)
		}
		if isKernel {
			violations = append(violations, Violation{
				Check:   checkCodeKernelOwnership,
				File:    displayPath,
				Message: fmt.Sprintf("migration %q must not %s kernel object %q outside *_sys_core.sql", migrationBaseName, kind, ref.Canonical()),
			})
		}
	}
	return violations
}

func checkGrantKernelOwnershipAST(gs *pg_query.GrantStmt, migrationBaseName, displayPath string) []Violation {
	if gs.GetObjtype() != pg_query.ObjectType_OBJECT_TABLE {
		return nil
	}
	op := "REVOKE"
	if gs.GetIsGrant() {
		op = "GRANT"
	}
	var violations []Violation
	if gs.GetTargtype() == pg_query.GrantTargetType_ACL_TARGET_ALL_IN_SCHEMA {
		if !gs.GetIsGrant() {
			return []Violation{{
				Check:   checkCodeKernelOwnership,
				File:    displayPath,
				Message: fmt.Sprintf("migration %q must not REVOKE ON ALL TABLES IN SCHEMA outside *_sys_core.sql (would mutate kernel sys_* tables)", migrationBaseName),
			}}
		}
		if badPriv, _ := findForbiddenGrantMutationPriv(gs.GetPrivileges()); badPriv != "" {
			violations = append(violations, Violation{
				Check: checkCodeKernelOwnership,
				File:  displayPath,
				Message: fmt.Sprintf(
					"migration %q must not GRANT %s ON ALL TABLES IN SCHEMA outside *_sys_core.sql (would mutate kernel sys_* tables)",
					migrationBaseName, badPriv,
				),
			})
		}
		return violations
	}
	for _, obj := range gs.GetObjects() {
		ref := rangeVarRef(obj.GetRangeVar())
		if isKernelTableName(ref.Table) {
			violations = append(violations, Violation{
				Check:   checkCodeKernelOwnership,
				File:    displayPath,
				Message: fmt.Sprintf("migration %q must not %s privileges on kernel table %q outside *_sys_core.sql", migrationBaseName, op, ref.Canonical()),
			})
		}
	}
	return violations
}

func checkCrossDomainSQLReferencesAST(
	stmts []parsedMigrationStmt,
	baseName, displayPath, expectedSchema string,
	cfg Config,
	peerCatalog peerMigrationCatalog,
	pubCtx publicMigrationContext,
) []Violation {
	tempTables := make(map[string]bool)
	triggerTransitions := collectTriggerTransitionTablesAST(stmts, expectedSchema)
	var violations []Violation
	for _, s := range stmts {
		updateSequentialTempTablesAST(s, tempTables)
		visibleTemps := tempTables
		if s.inFunction {
			visibleTemps = nil
		}
		if expectedSchema == schemaPublic {
			violations = append(violations, checkPublicStmtTableRefsAST(s, displayPath, visibleTemps, triggerTransitions, cfg)...)
			continue
		}
		violations = append(violations, checkExtensionForbiddenTableRefsAST(s, displayPath, visibleTemps, triggerTransitions, cfg)...)
		if isAllowedExtensionPublicMigrationStmt(s, expectedSchema, visibleTemps, peerCatalog) {
			continue
		}
		violations = append(violations, checkExtensionStmtTableRefsAST(s, displayPath, expectedSchema, visibleTemps, triggerTransitions)...)
	}
	if expectedSchema == schemaPublic {
		violations = append(violations, checkPublicCrossDomainDDLAST(stmts, baseName, displayPath, cfg, pubCtx)...)
	}
	return violations
}

func checkPublicStmtTableRefsAST(
	s parsedMigrationStmt,
	displayPath string,
	visibleTemps map[string]bool,
	triggerTransitions map[string]map[string]bool,
	cfg Config,
) []Violation {
	var violations []Violation
	for _, ref := range collectLexicalTableRefsAST(s.node) {
		if isPGSystemCatalogRef(ref) || (ref.Schema == "" && visibleTemps[ref.Table]) {
			continue
		}
		if isTriggerTransitionRefAST(s, ref, schemaPublic, triggerTransitions) {
			continue
		}
		if ref.Schema == "" {
			violations = append(violations, Violation{
				Check:   checkCrossDomainSQLReference,
				File:    displayPath,
				Message: fmt.Sprintf("public migration must explicitly qualify table %q with schema %q (e.g. public.%s)", ref.Table, schemaPublic, ref.Table),
			})
			continue
		}
		if !strings.EqualFold(ref.Schema, schemaPublic) {
			violations = append(violations, Violation{
				Check:   checkCrossDomainSQLReference,
				File:    displayPath,
				Message: fmt.Sprintf("public migration must not reference external schema table %q", ref.Canonical()),
			})
			continue
		}
		if cfg.isForbiddenMigrationTable(ref.Table) {
			violations = append(violations, Violation{
				Check:   checkCrossDomainSQLReference,
				File:    displayPath,
				Message: fmt.Sprintf("migration must not reference isolated database table %q", ref.Canonical()),
			})
			continue
		}
		if !cfg.isAllowedMigrationTable(ref.Table) {
			violations = append(violations, Violation{
				Check:   checkCrossDomainSQLReference,
				File:    displayPath,
				Message: fmt.Sprintf("migration must only reference allowed tables %v, got %q", normalizeTableList(cfg.AllowedMigrationTables), ref.Canonical()),
			})
		}
	}
	return violations
}

func checkExtensionForbiddenTableRefsAST(
	s parsedMigrationStmt,
	displayPath string,
	visibleTemps map[string]bool,
	triggerTransitions map[string]map[string]bool,
	cfg Config,
) []Violation {
	if len(cfg.ForbiddenMigrationTables) == 0 {
		return nil
	}
	var violations []Violation
	for _, ref := range collectLexicalTableRefsAST(s.node) {
		if isPGSystemCatalogRef(ref) || (ref.Schema == "" && visibleTemps[ref.Table]) {
			continue
		}
		if isTriggerTransitionRefAST(s, ref, schemaPublic, triggerTransitions) {
			continue
		}
		if cfg.isForbiddenMigrationTable(ref.Table) {
			violations = append(violations, Violation{
				Check:   checkCrossDomainSQLReference,
				File:    displayPath,
				Message: fmt.Sprintf("extension migration must not reference isolated database table %q", ref.Canonical()),
			})
		}
	}
	return violations
}

func isPublicInfraTable(table string) bool {
	lower := strings.ToLower(strings.TrimSpace(table))
	return strings.HasPrefix(lower, "sys_") ||
		strings.HasPrefix(lower, "river_") ||
		lower == "goose_db_version"
}

func isPublicBootstrapInitMigration(baseName string) bool {
	return migrationFilenameSlug(baseName) == "init"
}

func collectPublicMigrationContextAST(
	upStmts, downStmts []parsedMigrationStmt,
	expectedSchema string,
	cfg Config,
) publicMigrationContext {
	ctx := publicMigrationContext{
		createdTables:            make(map[string]bool),
		createdIndexes:           make(map[string]bool),
		createdOwners:            make(map[string]string),
		mutatedPreexistingOwners: make(map[string]string),
	}
	if expectedSchema != schemaPublic {
		return ctx
	}
	for _, s := range upStmts {
		recordPublicCreatedObjectAST(s, cfg, &ctx)
	}
	for _, s := range upStmts {
		recordPublicMutatedOwnersAST(s, cfg, &ctx)
	}
	for _, s := range downStmts {
		recordPublicMutatedOwnersAST(s, cfg, &ctx)
	}
	return ctx
}

func recordPublicCreatedObjectAST(s parsedMigrationStmt, cfg Config, ctx *publicMigrationContext) {
	if s.node == nil || s.inDoBlock || s.inFunction || s.dynamic {
		return
	}
	if recordPublicCreatedIndexAST(s.node, ctx) {
		return
	}
	rv, ifNotExists := extractPublicCreateTableRangeVarAST(s.node)
	if rv == nil || rv.GetRelpersistence() == "t" || ifNotExists {
		return
	}
	ref := rangeVarRef(rv)
	if ref.NormSchema() != schemaPublic || isPGSystemCatalogRef(ref) {
		return
	}
	lower := strings.ToLower(ref.Table)
	ctx.createdTables[lower] = true
	if isPublicInfraTable(lower) {
		return
	}
	if ownerKey, ownerLabel := tableFKOwner(schemaPublic, lower, cfg); ownerKey != "" {
		ctx.createdOwners[ownerKey] = ownerLabel
	}
}

func recordPublicCreatedIndexAST(node *pg_query.Node, ctx *publicMigrationContext) bool {
	idx := node.GetIndexStmt()
	if idx == nil {
		return false
	}
	if idx.GetIdxname() != "" && idx.GetRelation() != nil {
		rel := rangeVarRef(idx.GetRelation())
		if rel.NormSchema() == schemaPublic && ctx.createdTables[strings.ToLower(rel.Table)] {
			ctx.createdIndexes[strings.ToLower(idx.GetIdxname())] = true
		}
	}
	return true
}

func extractPublicCreateTableRangeVarAST(node *pg_query.Node) (*pg_query.RangeVar, bool) {
	if cs := node.GetCreateStmt(); cs != nil {
		return cs.GetRelation(), cs.GetIfNotExists()
	}
	if ctas := node.GetCreateTableAsStmt(); ctas != nil && ctas.GetInto() != nil {
		return ctas.GetInto().GetRel(), ctas.GetIfNotExists()
	}
	return nil, false
}

func recordPublicMutatedOwnersAST(s parsedMigrationStmt, cfg Config, ctx *publicMigrationContext) {
	for _, target := range extractPublicMutatingDDLTargetsAST(s.node) {
		if target.isIndex || target.isCreate || target.ref.NormSchema() != schemaPublic || isPGSystemCatalogRef(target.ref) {
			continue
		}
		lower := strings.ToLower(target.ref.Table)
		if isPublicInfraTable(lower) || ctx.createdTables[lower] {
			continue
		}
		if ownerKey, ownerLabel := tableFKOwner(schemaPublic, lower, cfg); ownerKey != "" {
			ctx.mutatedPreexistingOwners[ownerKey] = ownerLabel
		}
	}
}

func checkPublicCrossDomainDDLAST(
	stmts []parsedMigrationStmt,
	baseName, displayPath string,
	cfg Config,
	pubCtx publicMigrationContext,
) []Violation {
	var violations []Violation
	for _, s := range stmts {
		for _, target := range extractPublicMutatingDDLTargetsAST(s.node) {
			violations = append(violations, checkPublicDDLTarget(s, target, baseName, displayPath, cfg, pubCtx)...)
		}
	}
	return violations
}

func checkPublicDDLTarget(
	s parsedMigrationStmt,
	target publicDDLTarget,
	baseName, displayPath string,
	cfg Config,
	pubCtx publicMigrationContext,
) []Violation {
	if target.ref.NormSchema() != schemaPublic || isPGSystemCatalogRef(target.ref) {
		return nil
	}
	lower := strings.ToLower(target.ref.Table)
	if target.isIndex {
		return checkPublicIndexTarget(target, lower, baseName, displayPath, cfg, pubCtx)
	}
	if isPublicInfraTable(lower) {
		return nil
	}
	if target.isCreate {
		return checkPublicCreateTableTarget(s, target, lower, baseName, displayPath, cfg, pubCtx)
	}
	if pubCtx.createdTables[lower] {
		return nil
	}
	targetDomain, isKnown := cfg.knownPublicTableOwner(lower)
	targetOwnerKey, targetOwnerLabel := tableFKOwner(schemaPublic, lower, cfg)
	if otherLabel, conflict := findConflictingPublicOwner(pubCtx, targetOwnerKey); conflict {
		return []Violation{{
			Check: checkCrossDomainSQLReference,
			File:  displayPath,
			Message: fmt.Sprintf(
				"public migration %q must not %s table %q (owner %q) alongside tables owned by %q",
				baseName, target.op, target.ref.Canonical(), targetOwnerLabel, otherLabel,
			),
		}}
	}
	if isKnown && !cfg.migrationSlugMatchesDomain(baseName, targetDomain) {
		return []Violation{{
			Check: checkCrossDomainSQLReference,
			File:  displayPath,
			Message: fmt.Sprintf(
				"public migration %q must not %s table %q owned by domain %q (move DDL to a %q migration)",
				baseName, target.op, target.ref.Canonical(), targetDomain, targetDomain,
			),
		}}
	}
	return nil
}

func checkPublicCreateTableTarget(
	s parsedMigrationStmt,
	target publicDDLTarget,
	lower, baseName, displayPath string,
	cfg Config,
	pubCtx publicMigrationContext,
) []Violation {
	if isPublicBootstrapInitMigration(baseName) {
		return nil
	}
	targetDomain, isKnown := cfg.knownPublicTableOwner(lower)
	targetOwnerKey, targetOwnerLabel := tableFKOwner(schemaPublic, lower, cfg)
	if otherLabel, conflict := findConflictingPublicOwner(pubCtx, targetOwnerKey); conflict {
		return []Violation{{
			Check: checkCrossDomainSQLReference,
			File:  displayPath,
			Message: fmt.Sprintf(
				"public migration %q must not %s table %q (owner %q) alongside tables owned by %q",
				baseName, target.op, target.ref.Canonical(), targetOwnerLabel, otherLabel,
			),
		}}
	}
	if (target.ifNotExists || s.inDoBlock || s.inFunction || s.dynamic) && isKnown && !cfg.migrationSlugMatchesDomain(baseName, targetDomain) {
		return []Violation{{
			Check: checkCrossDomainSQLReference,
			File:  displayPath,
			Message: fmt.Sprintf(
				"public migration %q must not %s table %q owned by domain %q (move DDL to a %q migration)",
				baseName, target.op, target.ref.Canonical(), targetDomain, targetDomain,
			),
		}}
	}
	return nil
}

func checkPublicIndexTarget(
	target publicDDLTarget,
	lowerIndex, baseName, displayPath string,
	cfg Config,
	pubCtx publicMigrationContext,
) []Violation {
	if isKernelIndexName(lowerIndex) || pubCtx.createdIndexes[lowerIndex] {
		return nil
	}
	targetDomain, isKnown := cfg.knownPublicIndexOwner(lowerIndex)
	targetOwnerKey, targetOwnerLabel := publicIndexOwnerKey(lowerIndex, targetDomain, isKnown)
	if targetOwnerKey != "" {
		if otherLabel, conflict := findConflictingPublicOwner(pubCtx, targetOwnerKey); conflict {
			return []Violation{{
				Check: checkCrossDomainSQLReference,
				File:  displayPath,
				Message: fmt.Sprintf(
					"public migration %q must not %s index %q (owner %q) alongside tables owned by %q",
					baseName, target.op, target.ref.Canonical(), targetOwnerLabel, otherLabel,
				),
			}}
		}
	}
	if isKnown && !cfg.migrationSlugMatchesDomain(baseName, targetDomain) {
		return []Violation{{
			Check: checkCrossDomainSQLReference,
			File:  displayPath,
			Message: fmt.Sprintf(
				"public migration %q must not %s index %q owned by domain %q (move DDL to a %q migration)",
				baseName, target.op, target.ref.Canonical(), targetDomain, targetDomain,
			),
		}}
	}
	return nil
}

func publicIndexOwnerKey(lowerIndex, knownDomain string, isKnown bool) (string, string) {
	if isKnown {
		return "domain:" + knownDomain, knownDomain
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(lowerIndex, "idx_"), "uq_")
	if pfx := tableOwnerPrefix(trimmed); pfx != "" {
		return "prefix:" + pfx, pfx
	}
	return "", ""
}

func findConflictingPublicOwner(pubCtx publicMigrationContext, targetOwnerKey string) (string, bool) {
	for _, key := range slices.Sorted(maps.Keys(pubCtx.createdOwners)) {
		if key != targetOwnerKey {
			return pubCtx.createdOwners[key], true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(pubCtx.mutatedPreexistingOwners)) {
		if key != targetOwnerKey {
			return pubCtx.mutatedPreexistingOwners[key], true
		}
	}
	return "", false
}

func extractPublicMutatingDDLTargetsAST(node *pg_query.Node) []publicDDLTarget {
	if node == nil {
		return nil
	}
	if ds := node.GetDropStmt(); ds != nil {
		return extractPublicDropTargetsAST(ds)
	}
	if ts := node.GetTruncateStmt(); ts != nil {
		var out []publicDDLTarget
		for _, rel := range ts.GetRelations() {
			if rv := rel.GetRangeVar(); rv != nil {
				out = append(out, publicDDLTarget{op: "TRUNCATE", ref: rangeVarRef(rv)})
			}
		}
		return out
	}
	if gs := node.GetGrantStmt(); gs != nil {
		return extractPublicGrantTargetsAST(gs)
	}
	if target, ok := extractPublicSingleMutatingTargetAST(node); ok {
		return []publicDDLTarget{target}
	}
	return nil
}

func extractPublicGrantTargetsAST(gs *pg_query.GrantStmt) []publicDDLTarget {
	if gs.GetObjtype() != pg_query.ObjectType_OBJECT_TABLE ||
		gs.GetTargtype() != pg_query.GrantTargetType_ACL_TARGET_OBJECT {
		return nil
	}
	op := "REVOKE on"
	if gs.GetIsGrant() {
		op = "GRANT on"
	}
	var out []publicDDLTarget
	for _, obj := range gs.GetObjects() {
		if rv := obj.GetRangeVar(); rv != nil {
			out = append(out, publicDDLTarget{op: op, ref: rangeVarRef(rv)})
		}
	}
	return out
}

func extractPublicSingleMutatingTargetAST(node *pg_query.Node) (publicDDLTarget, bool) {
	if target, ok := extractPublicCreateOrViewTargetAST(node); ok {
		return target, true
	}
	if target, ok := extractPublicAlterOrOwnerTargetAST(node); ok {
		return target, true
	}
	return extractPublicTableMemberTargetAST(node)
}

func extractPublicCreateOrViewTargetAST(node *pg_query.Node) (publicDDLTarget, bool) {
	if rv, ifNotExists := extractPublicCreateTableRangeVarAST(node); rv != nil && rv.GetRelpersistence() != "t" {
		return publicDDLTarget{
			op:          "CREATE TABLE",
			ref:         rangeVarRef(rv),
			isCreate:    true,
			ifNotExists: ifNotExists,
		}, true
	}
	if vs := node.GetViewStmt(); vs != nil && vs.GetView() != nil && vs.GetView().GetRelpersistence() != "t" {
		return publicDDLTarget{op: "CREATE VIEW", ref: rangeVarRef(vs.GetView())}, true
	}
	if idx := node.GetIndexStmt(); idx != nil && idx.GetRelation() != nil {
		return publicDDLTarget{op: "CREATE INDEX on", ref: rangeVarRef(idx.GetRelation())}, true
	}
	return publicDDLTarget{}, false
}

func extractPublicAlterOrOwnerTargetAST(node *pg_query.Node) (publicDDLTarget, bool) {
	switch {
	case node.GetAlterTableStmt() != nil && node.GetAlterTableStmt().GetRelation() != nil:
		return publicDDLTarget{op: "ALTER TABLE", ref: rangeVarRef(node.GetAlterTableStmt().GetRelation())}, true
	case node.GetRenameStmt() != nil:
		return extractPublicRenameTargetAST(node.GetRenameStmt())
	case node.GetAlterOwnerStmt() != nil:
		return extractPublicAlterOwnerTargetAST(node.GetAlterOwnerStmt())
	default:
		return publicDDLTarget{}, false
	}
}

func extractPublicRenameTargetAST(rs *pg_query.RenameStmt) (publicDDLTarget, bool) {
	isIndex := rs.GetRenameType() == pg_query.ObjectType_OBJECT_INDEX
	if rs.GetRelation() != nil {
		return publicDDLTarget{op: "RENAME", ref: rangeVarRef(rs.GetRelation()), isIndex: isIndex}, true
	}
	if ref, ok := extractGenericObjectRef(rs.GetObject()); ok {
		return publicDDLTarget{op: "RENAME", ref: ref, isIndex: isIndex}, true
	}
	return publicDDLTarget{}, false
}

func extractPublicAlterOwnerTargetAST(aos *pg_query.AlterOwnerStmt) (publicDDLTarget, bool) {
	isIndex := aos.GetObjectType() == pg_query.ObjectType_OBJECT_INDEX
	if aos.GetRelation() != nil {
		return publicDDLTarget{op: "ALTER OWNER on", ref: rangeVarRef(aos.GetRelation()), isIndex: isIndex}, true
	}
	if ref, ok := extractGenericObjectRef(aos.GetObject()); ok {
		return publicDDLTarget{op: "ALTER OWNER on", ref: ref, isIndex: isIndex}, true
	}
	return publicDDLTarget{}, false
}

func extractPublicTableMemberTargetAST(node *pg_query.Node) (publicDDLTarget, bool) {
	switch {
	case node.GetCreatePolicyStmt() != nil && node.GetCreatePolicyStmt().GetTable() != nil:
		return publicDDLTarget{op: "CREATE POLICY on", ref: rangeVarRef(node.GetCreatePolicyStmt().GetTable())}, true
	case node.GetAlterPolicyStmt() != nil && node.GetAlterPolicyStmt().GetTable() != nil:
		return publicDDLTarget{op: "ALTER POLICY on", ref: rangeVarRef(node.GetAlterPolicyStmt().GetTable())}, true
	case node.GetCreateTrigStmt() != nil && node.GetCreateTrigStmt().GetRelation() != nil:
		return publicDDLTarget{op: "CREATE TRIGGER on", ref: rangeVarRef(node.GetCreateTrigStmt().GetRelation())}, true
	case node.GetRuleStmt() != nil && node.GetRuleStmt().GetRelation() != nil:
		return publicDDLTarget{op: "CREATE RULE on", ref: rangeVarRef(node.GetRuleStmt().GetRelation())}, true
	default:
		return publicDDLTarget{}, false
	}
}

func extractPublicDropTargetsAST(ds *pg_query.DropStmt) []publicDDLTarget {
	kind, memberDrop, isIndexDrop := dropStmtTargetKind(ds.GetRemoveType())
	if kind == "" {
		return nil
	}
	if !isIndexDrop && !memberDrop &&
		ds.GetRemoveType() != pg_query.ObjectType_OBJECT_TABLE &&
		ds.GetRemoveType() != pg_query.ObjectType_OBJECT_VIEW &&
		ds.GetRemoveType() != pg_query.ObjectType_OBJECT_MATVIEW {
		return nil
	}
	op := "DROP TABLE"
	if memberDrop {
		op = "DROP table member on"
	} else if isIndexDrop {
		op = "DROP INDEX"
	}
	var out []publicDDLTarget
	for _, obj := range ds.GetObjects() {
		if ref, ok := extractDropTargetRef(obj, memberDrop); ok {
			out = append(out, publicDDLTarget{op: op, ref: ref, isIndex: isIndexDrop})
		}
	}
	return out
}

func updateSequentialTempTablesAST(s parsedMigrationStmt, tempTables map[string]bool) {
	if s.node == nil || s.inFunction || s.inDoBlock {
		return
	}
	if cs := s.node.GetCreateStmt(); cs != nil && cs.GetRelation().GetRelpersistence() == "t" {
		tempTables[strings.ToLower(cs.GetRelation().GetRelname())] = true
		return
	}
	if ctas := s.node.GetCreateTableAsStmt(); ctas != nil && ctas.GetInto().GetRel().GetRelpersistence() == "t" {
		tempTables[strings.ToLower(ctas.GetInto().GetRel().GetRelname())] = true
		return
	}
	if ds := s.node.GetDropStmt(); ds != nil && ds.GetRemoveType() == pg_query.ObjectType_OBJECT_TABLE {
		for _, ref := range extractDropTableObjectRefs(ds) {
			if ref.Schema == "" || strings.EqualFold(ref.Schema, "pg_temp") {
				delete(tempTables, ref.Table)
			}
		}
	}
}

func checkExtensionStmtTableRefsAST(
	s parsedMigrationStmt,
	displayPath, expectedSchema string,
	visibleTemps map[string]bool,
	triggerTransitions map[string]map[string]bool,
) []Violation {
	var violations []Violation
	for _, ref := range collectLexicalTableRefsAST(s.node) {
		if isPGSystemCatalogRef(ref) || (ref.Schema == "" && visibleTemps[ref.Table]) {
			continue
		}
		if isTriggerTransitionRefAST(s, ref, expectedSchema, triggerTransitions) {
			continue
		}
		if !strings.EqualFold(ref.Schema, schemaPublic) && ref.Schema != "" {
			continue
		}
		violations = append(violations, Violation{
			Check:   checkCrossDomainSQLReference,
			File:    displayPath,
			Message: fmt.Sprintf("extension migration in schema %q must not reference public or unqualified table %q (only read-only SELECT GRANT/REVOKE, non-unique prefixed indexes, and top-level read-only backfills into %q are allowed)", expectedSchema, ref.Canonical(), expectedSchema),
		})
	}
	return violations
}

func collectTriggerTransitionTablesAST(stmts []parsedMigrationStmt, expectedSchema string) map[string]map[string]bool {
	out := make(map[string]map[string]bool)
	seen := make(map[string]bool)
	for _, s := range stmts {
		ct := s.node.GetCreateTrigStmt()
		if ct == nil {
			continue
		}
		fnRef, ok := listToTableRef(ct.GetFuncname())
		if !ok {
			continue
		}
		fnKey := qualifiedIndexKey(fnRef.Schema, fnRef.Table, expectedSchema)
		curr := extractTriggerTransitionSetAST(ct, expectedSchema)
		if !seen[fnKey] {
			seen[fnKey] = true
			out[fnKey] = curr
			continue
		}
		intersectStringSet(out[fnKey], curr)
	}
	return out
}

func extractTriggerTransitionSetAST(ct *pg_query.CreateTrigStmt, expectedSchema string) map[string]bool {
	set := make(map[string]bool)
	if !rangeVarInSchema(ct.GetRelation(), expectedSchema) {
		return set
	}
	for _, node := range ct.GetTransitionRels() {
		if tr := node.GetTriggerTransition(); tr != nil && tr.GetName() != "" {
			set[strings.ToLower(tr.GetName())] = true
		}
	}
	return set
}

func intersectStringSet(dst, keep map[string]bool) {
	for k := range dst {
		if !keep[k] {
			delete(dst, k)
		}
	}
}

func isTriggerTransitionRefAST(
	s parsedMigrationStmt,
	ref sqllex.TableRef,
	expectedSchema string,
	triggerTransitions map[string]map[string]bool,
) bool {
	if ref.Schema != "" || s.enclosingFunc == nil || isDMLTargetRefAST(s.node, ref) {
		return false
	}
	if !isSafeTriggerFunctionAST(s.enclosingFunc, expectedSchema) {
		return false
	}
	fnRef, ok := listToTableRef(s.enclosingFunc.GetFuncname())
	if !ok {
		return false
	}
	fnKey := qualifiedIndexKey(fnRef.Schema, fnRef.Table, expectedSchema)
	return triggerTransitions[fnKey][ref.Table]
}

func isDMLTargetRefAST(root *pg_query.Node, target sqllex.TableRef) bool {
	if root == nil {
		return false
	}
	matched := false
	walkAST(root, func(n any) bool {
		stmt, ok := n.(dmlRelationStmt)
		if !ok {
			return true
		}
		rel := rangeVarRef(stmt.GetRelation())
		if strings.EqualFold(rel.Schema, target.Schema) && strings.EqualFold(rel.Table, target.Table) {
			matched = true
			return false
		}
		return true
	})
	return matched
}

func checkSearchPathMutationAST(stmts []parsedMigrationStmt, displayPath, expectedSchema string) []Violation {
	var violations []Violation
	for _, s := range stmts {
		if s.node == nil {
			continue
		}
		violations = append(violations, checkStmtSearchPathAST(s.node, displayPath, expectedSchema)...)
	}
	return violations
}

func checkStmtSearchPathAST(node *pg_query.Node, displayPath, expectedSchema string) []Violation {
	if vs := node.GetVariableSetStmt(); vs != nil {
		return checkVariableSetSearchPathAST(vs, displayPath)
	}
	if afs := node.GetAlterFunctionStmt(); afs != nil {
		return checkFunctionOptionsSearchPathAST(afs.GetActions(), "ALTER FUNCTION", displayPath, expectedSchema, true)
	}
	if cfs := node.GetCreateFunctionStmt(); cfs != nil && expectedSchema != schemaPublic {
		return checkFunctionOptionsSearchPathAST(cfs.GetOptions(), "CREATE FUNCTION", displayPath, expectedSchema, false)
	}
	return checkSetConfigSearchPathAST(node, displayPath)
}

func checkVariableSetSearchPathAST(vs *pg_query.VariableSetStmt, displayPath string) []Violation {
	if strings.EqualFold(vs.GetName(), "search_path") || vs.GetKind() == pg_query.VariableSetKind_VAR_RESET_ALL {
		return []Violation{{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: "migration must not modify or reset search_path",
		}}
	}
	return nil
}

func checkFunctionOptionsSearchPathAST(
	options []*pg_query.Node,
	stmtKind, displayPath, expectedSchema string,
	forbidReset bool,
) []Violation {
	var violations []Violation
	for _, opt := range options {
		de := opt.GetDefElem()
		if de == nil {
			continue
		}
		defName := strings.ToLower(de.GetDefname())
		if defName != "set" && defName != "reset" {
			continue
		}
		vs := de.GetArg().GetVariableSetStmt()
		if vs == nil {
			continue
		}
		if forbidReset && vs.GetKind() == pg_query.VariableSetKind_VAR_RESET_ALL {
			violations = append(violations, Violation{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: stmtKind + " must not RESET ALL (clears search_path)",
			})
			continue
		}
		if !strings.EqualFold(vs.GetName(), "search_path") {
			continue
		}
		if !isSafeFunctionSearchPathAST(vs, expectedSchema) {
			violations = append(violations, Violation{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: fmt.Sprintf("%s search_path must not reset or include external schemas outside %q and pg_catalog", stmtKind, expectedSchema),
			})
		}
	}
	return violations
}

func checkSetConfigSearchPathAST(node *pg_query.Node, displayPath string) []Violation {
	var violations []Violation
	walkAST(node, func(n any) bool {
		fc, ok := n.(*pg_query.FuncCall)
		if !ok {
			return true
		}
		schema, name := funcCallParts(fc)
		if (schema != "" && schema != schemaPGCatalog) || name != "set_config" || len(fc.GetArgs()) < 1 {
			return true
		}
		first := unwrapTypeCast(fc.GetArgs()[0]).GetAConst()
		if first != nil && first.GetSval() != nil && strings.EqualFold(first.GetSval().GetSval(), "search_path") {
			violations = append(violations, Violation{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: "migration must not call set_config('search_path', ...)",
			})
		}
		return true
	})
	return violations
}

func isSafeTriggerFunctionAST(fn *pg_query.CreateFunctionStmt, expectedSchema string) bool {
	if !isTriggerReturnTypeAST(fn.GetReturnType()) {
		return false
	}
	hasSafeSearchPath := false
	for _, opt := range fn.GetOptions() {
		de := opt.GetDefElem()
		if de == nil || !strings.EqualFold(de.GetDefname(), "set") {
			continue
		}
		vs := de.GetArg().GetVariableSetStmt()
		if vs == nil || !strings.EqualFold(vs.GetName(), "search_path") {
			continue
		}
		hasSafeSearchPath = isSafeFunctionSearchPathAST(vs, expectedSchema)
	}
	return hasSafeSearchPath
}

func isTriggerReturnTypeAST(rt *pg_query.TypeName) bool {
	if rt == nil {
		return false
	}
	parts := nodeStringList(rt.GetNames())
	if len(parts) == 1 {
		return parts[0] == "trigger"
	}
	return len(parts) == 2 && parts[0] == schemaPGCatalog && parts[1] == "trigger"
}

func isSafeFunctionSearchPathAST(vs *pg_query.VariableSetStmt, expectedSchema string) bool {
	if vs.GetKind() != pg_query.VariableSetKind_VAR_SET_VALUE || len(vs.GetArgs()) == 0 {
		return false
	}
	for _, arg := range vs.GetArgs() {
		ac := unwrapTypeCast(arg).GetAConst()
		if ac == nil || ac.GetSval() == nil {
			return false
		}
		for part := range strings.SplitSeq(ac.GetSval().GetSval(), ",") {
			schema := strings.ToLower(strings.Trim(strings.TrimSpace(part), `"`))
			if schema != "" && schema != schemaPGCatalog && !strings.EqualFold(schema, expectedSchema) {
				return false
			}
		}
	}
	return true
}

func isAllowedExtensionPublicMigrationStmt(
	s parsedMigrationStmt,
	expectedSchema string,
	tempTables map[string]bool,
	peerCatalog peerMigrationCatalog,
) bool {
	if s.node == nil || s.inFunction || s.dynamic {
		return false
	}
	if gs := s.node.GetGrantStmt(); gs != nil {
		return isAllowedExtensionPublicGrantStmt(gs, expectedSchema, peerCatalog)
	}
	if s.inDoBlock {
		return false
	}
	if idx := s.node.GetIndexStmt(); idx != nil {
		return isOwnedExtensionPublicIndexDef(idx, expectedSchema, peerCatalog)
	}
	if s.node.GetInsertStmt() != nil || s.node.GetUpdateStmt() != nil {
		return isAllowedExtensionPublicBackfillAST(s.node, expectedSchema, tempTables, peerCatalog)
	}
	return false
}

func isAllowedExtensionPublicBackfillAST(
	stmt *pg_query.Node,
	expectedSchema string,
	tempTables map[string]bool,
	peerCatalog peerMigrationCatalog,
) bool {
	targetRef, ok := topLevelBackfillTargetAST(stmt)
	if !ok || !strings.EqualFold(targetRef.Schema, expectedSchema) {
		return false
	}
	if hasRowLockClauseAST(stmt) ||
		hasWildcardSelectProjectionAST(stmt) ||
		hasWholeRowPublicRefAST(stmt) ||
		hasSensitivePublicColumnRefAST(stmt, peerCatalog) ||
		hasNestedForeignMutationAST(stmt, expectedSchema) {
		return false
	}
	for _, ref := range collectLexicalTableRefsAST(stmt) {
		if isPGSystemCatalogRef(ref) || (ref.Schema == "" && tempTables[ref.Table]) {
			continue
		}
		if strings.EqualFold(ref.Schema, expectedSchema) || isAllowedExtensionPublicTable(ref, expectedSchema) {
			continue
		}
		return false
	}
	return true
}

func hasWholeRowPublicRefAST(stmt *pg_query.Node) bool {
	publicAliases := collectPublicTableAliasesAST(stmt)
	if len(publicAliases) == 0 {
		return false
	}
	found := false
	walkAST(stmt, func(n any) bool {
		cr, ok := n.(*pg_query.ColumnRef)
		if !ok || len(cr.GetFields()) != 1 {
			return true
		}
		if s := cr.GetFields()[0].GetString_(); s != nil && publicAliases[strings.ToLower(s.GetSval())] {
			found = true
			return false
		}
		return true
	})
	return found
}

func collectPublicTableAliasesAST(stmt *pg_query.Node) map[string]bool {
	publicAliases := make(map[string]bool)
	walkAST(stmt, func(n any) bool {
		rv, ok := n.(*pg_query.RangeVar)
		if !ok {
			return true
		}
		ref := rangeVarRef(rv)
		if !strings.EqualFold(ref.Schema, schemaPublic) {
			return true
		}
		publicAliases[strings.ToLower(ref.Table)] = true
		if alias := rv.GetAlias().GetAliasname(); alias != "" {
			publicAliases[strings.ToLower(alias)] = true
		}
		return true
	})
	return publicAliases
}

func hasSensitivePublicColumnRefAST(stmt *pg_query.Node, peerCatalog peerMigrationCatalog) bool {
	publicTables := collectPublicTablesInStmtAST(stmt)
	if len(publicTables) == 0 {
		return false
	}
	found := false
	walkAST(stmt, func(n any) bool {
		cr, ok := n.(*pg_query.ColumnRef)
		if !ok {
			return true
		}
		if isSensitivePublicColumnRef(cr, publicTables, peerCatalog) {
			found = true
			return false
		}
		return true
	})
	return found
}

func collectPublicTablesInStmtAST(stmt *pg_query.Node) map[string]bool {
	tables := make(map[string]bool)
	walkAST(stmt, func(n any) bool {
		if rv, ok := n.(*pg_query.RangeVar); ok {
			ref := rangeVarRef(rv)
			if strings.EqualFold(ref.Schema, schemaPublic) {
				tables[strings.ToLower(ref.Table)] = true
			}
		}
		return true
	})
	return tables
}

func isSensitivePublicColumnRef(cr *pg_query.ColumnRef, publicTables map[string]bool, peerCatalog peerMigrationCatalog) bool {
	parts := nodeStringList(cr.GetFields())
	if len(parts) == 0 {
		return false
	}
	col := parts[len(parts)-1]
	if isSensitiveColumnName(col) {
		return true
	}
	for tbl := range publicTables {
		if peerCatalog.sensitiveTableCols[tbl][col] {
			return true
		}
	}
	return false
}

func topLevelBackfillTargetAST(stmt *pg_query.Node) (sqllex.TableRef, bool) {
	if ins := stmt.GetInsertStmt(); ins != nil && ins.GetRelation() != nil {
		return rangeVarRef(ins.GetRelation()), true
	}
	if upd := stmt.GetUpdateStmt(); upd != nil && upd.GetRelation() != nil {
		return rangeVarRef(upd.GetRelation()), true
	}
	return sqllex.TableRef{}, false
}

func hasNestedForeignMutationAST(root *pg_query.Node, expectedSchema string) bool {
	rootIns := root.GetInsertStmt()
	rootUpd := root.GetUpdateStmt()
	forbidden := false
	walkAST(root, func(n any) bool {
		if isForeignMutationNode(n, rootIns, rootUpd, expectedSchema) {
			forbidden = true
			return false
		}
		return true
	})
	return forbidden
}

func isForeignMutationNode(n any, rootIns *pg_query.InsertStmt, rootUpd *pg_query.UpdateStmt, expectedSchema string) bool {
	switch v := n.(type) {
	case *pg_query.InsertStmt:
		return v != rootIns && !rangeVarInSchema(v.GetRelation(), expectedSchema)
	case *pg_query.UpdateStmt:
		return v != rootUpd && !rangeVarInSchema(v.GetRelation(), expectedSchema)
	case *pg_query.DeleteStmt:
		return !rangeVarInSchema(v.GetRelation(), expectedSchema)
	case *pg_query.MergeStmt:
		return !rangeVarInSchema(v.GetRelation(), expectedSchema)
	case *pg_query.TruncateStmt, *pg_query.LockStmt:
		return true
	default:
		return false
	}
}

func rangeVarInSchema(rv *pg_query.RangeVar, expectedSchema string) bool {
	return rv != nil && strings.EqualFold(rangeVarRef(rv).Schema, expectedSchema)
}

// collectLexicalTableRefsAST collects table references while honoring PostgreSQL CTE lexical
// scoping: a WITH clause binds names only for its own enclosing query body (never for outer
// statements or DML write targets), preventing subquery CTEs from shadowing outer relations.
func collectLexicalTableRefsAST(root *pg_query.Node) []sqllex.TableRef {
	var refs []sqllex.TableRef
	collectLexicalRefsWalk(root, nil, &refs)
	return refs
}

func collectLexicalRefsWalk(node any, activeCTEs map[string]bool, out *[]sqllex.TableRef) {
	if node == nil {
		return
	}
	switch v := node.(type) {
	case *pg_query.LockingClause:
		return
	case *pg_query.RangeVar:
		appendScopedRangeVar(v, activeCTEs, out)
	case *pg_query.DropStmt:
		*out = append(*out, extractDropTableObjectRefs(v)...)
	case *pg_query.IntoClause:
		appendNonCTERangeVar(v.GetRel(), out)
	case dmlRelationStmt:
		collectDMLWithClauseRefs(v, activeCTEs, out)
	case withClauseStmt:
		collectWithClauseRefs(v, activeCTEs, out)
	default:
		walkASTImmediateChildren(node, func(child any) {
			collectLexicalRefsWalk(child, activeCTEs, out)
		})
	}
}

func appendScopedRangeVar(rv *pg_query.RangeVar, activeCTEs map[string]bool, out *[]sqllex.TableRef) {
	if rv == nil || rv.GetRelpersistence() == "t" {
		return
	}
	ref := rangeVarRef(rv)
	if ref.Schema == "" && activeCTEs[ref.Table] {
		return
	}
	*out = append(*out, ref)
}

func collectDMLWithClauseRefs(v dmlRelationStmt, activeCTEs map[string]bool, out *[]sqllex.TableRef) {
	targetRel := v.GetRelation()
	appendNonCTERangeVar(targetRel, out)
	collectScopedWithStmt(v.GetWithClause(), activeCTEs, out, func(childCTEs map[string]bool) {
		walkASTImmediateChildren(v, func(child any) {
			if _, isWith := child.(*pg_query.WithClause); isWith {
				return
			}
			if rv, isRV := child.(*pg_query.RangeVar); isRV && rv == targetRel {
				return
			}
			collectLexicalRefsWalk(child, childCTEs, out)
		})
	})
}

func collectWithClauseRefs(v withClauseStmt, activeCTEs map[string]bool, out *[]sqllex.TableRef) {
	collectScopedWithStmt(v.GetWithClause(), activeCTEs, out, func(childCTEs map[string]bool) {
		walkASTImmediateChildren(v, func(child any) {
			if _, isWith := child.(*pg_query.WithClause); isWith {
				return
			}
			collectLexicalRefsWalk(child, childCTEs, out)
		})
	})
}

func appendNonCTERangeVar(rv *pg_query.RangeVar, out *[]sqllex.TableRef) {
	if rv == nil || rv.GetRelpersistence() == "t" {
		return
	}
	*out = append(*out, rangeVarRef(rv))
}

func collectScopedWithStmt(
	wc *pg_query.WithClause,
	parentCTEs map[string]bool,
	out *[]sqllex.TableRef,
	visitBody func(childCTEs map[string]bool),
) {
	if wc == nil || len(wc.GetCtes()) == 0 {
		visitBody(parentCTEs)
		return
	}
	childCTEs := cloneStringSet(parentCTEs)
	for _, cteNode := range wc.GetCtes() {
		cte := cteNode.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		name := strings.ToLower(cte.GetCtename())
		if wc.GetRecursive() {
			childCTEs[name] = true
		}
		collectLexicalRefsWalk(cte.GetCtequery(), childCTEs, out)
		childCTEs[name] = true
	}
	visitBody(childCTEs)
}

func cloneStringSet(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in)+4)
	maps.Copy(out, in)
	return out
}

func extractDropTableObjectRefs(ds *pg_query.DropStmt) []sqllex.TableRef {
	var refs []sqllex.TableRef
	switch ds.GetRemoveType() {
	case pg_query.ObjectType_OBJECT_TABLE, pg_query.ObjectType_OBJECT_VIEW, pg_query.ObjectType_OBJECT_MATVIEW:
		for _, obj := range ds.GetObjects() {
			if list := obj.GetList(); list != nil {
				if ref, ok := listToTableRef(list.GetItems()); ok {
					refs = append(refs, ref)
				}
			}
		}
	case pg_query.ObjectType_OBJECT_POLICY, pg_query.ObjectType_OBJECT_TRIGGER:
		for _, obj := range ds.GetObjects() {
			if list := obj.GetList(); list != nil {
				if ref, ok := dropMemberTableRef(list.GetItems()); ok {
					refs = append(refs, ref)
				}
			}
		}
	default:
	}
	return refs
}
