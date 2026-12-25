package main

import (
	"fmt"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const schemaTargetType = "type"

func collectMigrationRLSStateAST(stmts []parsedMigrationStmt, displayPath string, tables map[string]*tenantTableState) {
	for _, s := range stmts {
		if s.node == nil {
			continue
		}
		if cs := s.node.GetCreateStmt(); cs != nil {
			if cs.GetRelation().GetRelpersistence() == "t" {
				continue
			}
			tableName := rangeVarRef(cs.GetRelation()).QualifiedKey()
			if createStmtHasTenantIDUUID(cs) && !isExemptFromTenantRLS(tableName) {
				markTenantTable(tables, tableName, displayPath)
			}
			continue
		}
		if ats := s.node.GetAlterTableStmt(); ats != nil && ats.GetObjtype() == pg_query.ObjectType_OBJECT_TABLE {
			applyAlterTableRLSAST(ats, displayPath, tables)
		}
	}
}

func createStmtHasTenantIDUUID(cs *pg_query.CreateStmt) bool {
	for _, elt := range cs.GetTableElts() {
		col := elt.GetColumnDef()
		if col != nil && strings.EqualFold(col.GetColname(), "tenant_id") && isUUIDTypeName(col.GetTypeName()) {
			return true
		}
	}
	return false
}

func applyAlterTableRLSAST(ats *pg_query.AlterTableStmt, displayPath string, tables map[string]*tenantTableState) {
	tableName := rangeVarRef(ats.GetRelation()).QualifiedKey()
	for _, cmdNode := range ats.GetCmds() {
		cmd := cmdNode.GetAlterTableCmd()
		if cmd == nil {
			continue
		}
		switch cmd.GetSubtype() {
		case pg_query.AlterTableType_AT_AddColumn:
			if col := cmd.GetDef().GetColumnDef(); col != nil &&
				strings.EqualFold(col.GetColname(), "tenant_id") &&
				isUUIDTypeName(col.GetTypeName()) &&
				!isExemptFromTenantRLS(tableName) {
				markTenantTable(tables, tableName, displayPath)
			}
		case pg_query.AlterTableType_AT_EnableRowSecurity:
			ensureTenantState(tables, tableName).enableRLS = true
		case pg_query.AlterTableType_AT_DisableRowSecurity:
			ensureTenantState(tables, tableName).enableRLS = false
		case pg_query.AlterTableType_AT_ForceRowSecurity:
			ensureTenantState(tables, tableName).forceRLS = true
		case pg_query.AlterTableType_AT_NoForceRowSecurity:
			ensureTenantState(tables, tableName).forceRLS = false
		default:
		}
	}
}

func ensureTenantState(tables map[string]*tenantTableState, tableName string) *tenantTableState {
	st := tables[tableName]
	if st == nil {
		st = &tenantTableState{}
		tables[tableName] = st
	}
	return st
}

func markTenantTable(tables map[string]*tenantTableState, tableName, displayPath string) {
	st := ensureTenantState(tables, tableName)
	if st.createdFile == "" {
		st.createdFile = displayPath
	}
	st.hasTenantID = true
}

func checkMigrationSchemaIsolationAST(
	stmts []parsedMigrationStmt,
	displayPath, expectedSchema string,
	ownedPublicIndexes map[string]bool,
	peerCatalog peerMigrationCatalog,
) []Violation {
	var violations []Violation
	for _, s := range stmts {
		if s.node == nil {
			continue
		}
		violations = append(violations, checkSchemaIsolatedStmt(s, displayPath, expectedSchema, ownedPublicIndexes, peerCatalog)...)
	}
	return violations
}

func checkSchemaIsolatedStmt(
	s parsedMigrationStmt,
	displayPath, expectedSchema string,
	ownedPublicIndexes map[string]bool,
	peerCatalog peerMigrationCatalog,
) []Violation {
	node := s.node
	if cs := node.GetCreateSchemaStmt(); cs != nil {
		return checkCreateSchemaNameAST(cs.GetSchemaname(), displayPath, expectedSchema)
	}
	if idx := node.GetIndexStmt(); idx != nil {
		return checkIndexSchemaTargetAST(idx, s, displayPath, expectedSchema, peerCatalog)
	}
	if ref, kind, ok := extractSingleSchemaTargetAST(node); ok {
		return checkSchemaTarget(ref, kind, displayPath, expectedSchema)
	}
	return checkMultiSchemaTargetAST(s, displayPath, expectedSchema, ownedPublicIndexes, peerCatalog)
}

func checkCreateSchemaNameAST(rawName, displayPath, expectedSchema string) []Violation {
	schemaName := strings.ToLower(rawName)
	if schemaName == expectedSchema {
		return nil
	}
	return []Violation{{
		Check:   checkSchemaIsolation,
		File:    displayPath,
		Message: fmt.Sprintf("migration must not create schema %q; expected %q", schemaName, expectedSchema),
	}}
}

func checkIndexSchemaTargetAST(
	idx *pg_query.IndexStmt,
	s parsedMigrationStmt,
	displayPath, expectedSchema string,
	peerCatalog peerMigrationCatalog,
) []Violation {
	ref := rangeVarRef(idx.GetRelation())
	if isPGSystemCatalogRef(ref) {
		return nil
	}
	if !s.inFunction && !s.inDoBlock && !s.dynamic && isAllowedExtensionPublicTable(ref, expectedSchema) {
		return checkExtensionPublicIndexDefAST(idx, ref, displayPath, expectedSchema, peerCatalog)
	}
	return checkSchemaTarget(ref, "CREATE INDEX target", displayPath, expectedSchema)
}

func checkExtensionPublicIndexDefAST(
	idx *pg_query.IndexStmt,
	ref sqllex.TableRef,
	displayPath, expectedSchema string,
	peerCatalog peerMigrationCatalog,
) []Violation {
	if idx.GetUnique() {
		return []Violation{{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("migration CREATE UNIQUE INDEX target %q must be in schema %q (unique indexes on public tables are forbidden from extension migrations)", ref.QualifiedKey(), expectedSchema),
		}}
	}
	idxName := strings.ToLower(idx.GetIdxname())
	if !isExtensionOwnedPublicIndexName(idxName, expectedSchema) {
		return []Violation{{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("extension index %q on public table %q must use prefix %q", idxName, ref.QualifiedKey(), "idx_"+strings.ToLower(expectedSchema)+"_"),
		}}
	}
	if peerCatalog.indexNames[idxName] {
		return []Violation{{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("extension index %q on public table %q collides with a peer migration index", idxName, ref.QualifiedKey()),
		}}
	}
	return nil
}

func extractSingleSchemaTargetAST(node *pg_query.Node) (sqllex.TableRef, string, bool) {
	if ref, kind, ok := extractRelationSchemaTargetAST(node); ok {
		return ref, kind, true
	}
	if ref, kind, ok := extractObjectSchemaTargetAST(node); ok {
		return ref, kind, true
	}
	return extractTypeOrSeqSchemaTargetAST(node)
}

func extractRelationSchemaTargetAST(node *pg_query.Node) (sqllex.TableRef, string, bool) {
	switch {
	case node.GetCreateStmt() != nil:
		return nonTempRangeVarTarget(node.GetCreateStmt().GetRelation(), "table")
	case node.GetViewStmt() != nil:
		return nonTempRangeVarTarget(node.GetViewStmt().GetView(), "view")
	case node.GetCreateTableAsStmt() != nil:
		ctas := node.GetCreateTableAsStmt()
		kind := "table"
		if ctas.GetObjtype() == pg_query.ObjectType_OBJECT_MATVIEW {
			kind = "view"
		}
		return nonTempRangeVarTarget(ctas.GetInto().GetRel(), kind)
	default:
		return sqllex.TableRef{}, "", false
	}
}

func nonTempRangeVarTarget(rv *pg_query.RangeVar, kind string) (sqllex.TableRef, string, bool) {
	if rv == nil || rv.GetRelpersistence() == "t" {
		return sqllex.TableRef{}, "", false
	}
	return rangeVarRef(rv), kind, true
}

func extractObjectSchemaTargetAST(node *pg_query.Node) (sqllex.TableRef, string, bool) {
	switch {
	case node.GetCreateFunctionStmt() != nil:
		ref, ok := listToTableRef(node.GetCreateFunctionStmt().GetFuncname())
		return ref, "function", ok
	case node.GetAlterFunctionStmt() != nil:
		ref, ok := listToTableRef(node.GetAlterFunctionStmt().GetFunc().GetObjname())
		return ref, "ALTER FUNCTION target", ok
	case node.GetAlterTableStmt() != nil:
		if rv := node.GetAlterTableStmt().GetRelation(); rv != nil {
			return rangeVarRef(rv), "ALTER TABLE target", true
		}
		return sqllex.TableRef{}, "", false
	case node.GetCreatePolicyStmt() != nil:
		return rangeVarRef(node.GetCreatePolicyStmt().GetTable()), "CREATE POLICY target", true
	case node.GetAlterPolicyStmt() != nil:
		return rangeVarRef(node.GetAlterPolicyStmt().GetTable()), "ALTER POLICY target", true
	case node.GetCreateTrigStmt() != nil:
		return rangeVarRef(node.GetCreateTrigStmt().GetRelation()), "CREATE TRIGGER target", true
	case node.GetRuleStmt() != nil:
		return rangeVarRef(node.GetRuleStmt().GetRelation()), "CREATE RULE target", true
	default:
		return sqllex.TableRef{}, "", false
	}
}

func extractTypeOrSeqSchemaTargetAST(node *pg_query.Node) (sqllex.TableRef, string, bool) {
	switch {
	case node.GetCreateSeqStmt() != nil:
		return nonTempRangeVarTarget(node.GetCreateSeqStmt().GetSequence(), "sequence")
	case node.GetAlterSeqStmt() != nil:
		return rangeVarRef(node.GetAlterSeqStmt().GetSequence()), "ALTER SEQUENCE target", true
	case node.GetCreateEnumStmt() != nil:
		ref, ok := listToTableRef(node.GetCreateEnumStmt().GetTypeName())
		return ref, schemaTargetType, ok
	case node.GetCreateDomainStmt() != nil:
		ref, ok := listToTableRef(node.GetCreateDomainStmt().GetDomainname())
		return ref, "domain", ok
	case node.GetCreateRangeStmt() != nil:
		ref, ok := listToTableRef(node.GetCreateRangeStmt().GetTypeName())
		return ref, schemaTargetType, ok
	case node.GetCompositeTypeStmt() != nil:
		return rangeVarRef(node.GetCompositeTypeStmt().GetTypevar()), schemaTargetType, true
	case node.GetAlterDomainStmt() != nil:
		ref, ok := listToTableRef(node.GetAlterDomainStmt().GetTypeName())
		return ref, "ALTER DOMAIN target", ok
	case node.GetAlterEnumStmt() != nil:
		ref, ok := listToTableRef(node.GetAlterEnumStmt().GetTypeName())
		return ref, "ALTER TYPE target", ok
	case node.GetAlterTypeStmt() != nil:
		ref, ok := listToTableRef(node.GetAlterTypeStmt().GetTypeName())
		return ref, "ALTER TYPE target", ok
	default:
		return sqllex.TableRef{}, "", false
	}
}

func checkMultiSchemaTargetAST(
	s parsedMigrationStmt,
	displayPath, expectedSchema string,
	ownedPublicIndexes map[string]bool,
	peerCatalog peerMigrationCatalog,
) []Violation {
	node := s.node
	switch {
	case node.GetDropStmt() != nil:
		return checkDropSchemaTargetsAST(node.GetDropStmt(), s, displayPath, expectedSchema, ownedPublicIndexes, peerCatalog)
	case node.GetRenameStmt() != nil:
		return checkRenameSchemaTargetAST(node.GetRenameStmt(), displayPath, expectedSchema)
	case node.GetAlterOwnerStmt() != nil:
		return checkAlterOwnerSchemaTargetAST(node.GetAlterOwnerStmt(), displayPath, expectedSchema)
	case node.GetAlterObjectSchemaStmt() != nil:
		return checkAlterObjectSchemaTargetAST(node.GetAlterObjectSchemaStmt(), displayPath, expectedSchema)
	case node.GetAlterDefaultPrivilegesStmt() != nil:
		return checkAlterDefaultPrivilegesSchemaAST(node.GetAlterDefaultPrivilegesStmt(), displayPath, expectedSchema)
	case node.GetGrantStmt() != nil:
		return checkGrantSchemaTargetsAST(node.GetGrantStmt(), s, displayPath, expectedSchema, peerCatalog)
	case node.GetGrantRoleStmt() != nil || node.GetDropOwnedStmt() != nil || node.GetReassignOwnedStmt() != nil:
		return checkClusterRoleMutationAST(displayPath, expectedSchema)
	default:
		return nil
	}
}

func checkClusterRoleMutationAST(displayPath, expectedSchema string) []Violation {
	if expectedSchema == schemaPublic {
		return nil
	}
	return []Violation{{
		Check:   checkSchemaIsolation,
		File:    displayPath,
		Message: fmt.Sprintf("extension migration in schema %q must not mutate cluster-wide roles or owned objects", expectedSchema),
	}}
}

func checkRenameSchemaTargetAST(rs *pg_query.RenameStmt, displayPath, expectedSchema string) []Violation {
	if rs.GetRenameType() == pg_query.ObjectType_OBJECT_SCHEMA {
		return checkSchemaNameMatch(rs.GetSubname(), "ALTER SCHEMA RENAME", displayPath, expectedSchema)
	}
	if rs.GetRelation() != nil {
		return checkSchemaTarget(rangeVarRef(rs.GetRelation()), "RENAME target", displayPath, expectedSchema)
	}
	if ref, ok := extractGenericObjectRef(rs.GetObject()); ok {
		return checkSchemaTarget(ref, "RENAME target", displayPath, expectedSchema)
	}
	return nil
}

func checkAlterOwnerSchemaTargetAST(aos *pg_query.AlterOwnerStmt, displayPath, expectedSchema string) []Violation {
	if aos.GetObjectType() == pg_query.ObjectType_OBJECT_SCHEMA {
		if s := aos.GetObject().GetString_(); s != nil {
			return checkSchemaNameMatch(s.GetSval(), "ALTER SCHEMA OWNER", displayPath, expectedSchema)
		}
	}
	if aos.GetRelation() != nil {
		return checkSchemaTarget(rangeVarRef(aos.GetRelation()), "ALTER OWNER target", displayPath, expectedSchema)
	}
	if ref, ok := extractGenericObjectRef(aos.GetObject()); ok {
		return checkSchemaTarget(ref, "ALTER OWNER target", displayPath, expectedSchema)
	}
	return nil
}

func checkAlterObjectSchemaTargetAST(aos *pg_query.AlterObjectSchemaStmt, displayPath, expectedSchema string) []Violation {
	var violations []Violation
	if aos.GetRelation() != nil {
		violations = append(violations, checkSchemaTarget(rangeVarRef(aos.GetRelation()), "SET SCHEMA target", displayPath, expectedSchema)...)
	} else if ref, ok := extractGenericObjectRef(aos.GetObject()); ok {
		violations = append(violations, checkSchemaTarget(ref, "SET SCHEMA target", displayPath, expectedSchema)...)
	}
	violations = append(violations, checkSchemaNameMatch(aos.GetNewschema(), "SET SCHEMA destination", displayPath, expectedSchema)...)
	return violations
}

func checkSchemaNameMatch(rawSchema, actionLabel, displayPath, expectedSchema string) []Violation {
	schema := strings.ToLower(strings.TrimSpace(rawSchema))
	if schema == "" || strings.EqualFold(schema, expectedSchema) {
		return nil
	}
	return []Violation{{
		Check:   checkSchemaIsolation,
		File:    displayPath,
		Message: fmt.Sprintf("migration %s %q must target schema %q", actionLabel, schema, expectedSchema),
	}}
}

func extractGenericObjectRef(node *pg_query.Node) (sqllex.TableRef, bool) {
	if node == nil {
		return sqllex.TableRef{}, false
	}
	if rv := node.GetRangeVar(); rv != nil {
		return rangeVarRef(rv), true
	}
	if owa := node.GetObjectWithArgs(); owa != nil {
		return listToTableRef(owa.GetObjname())
	}
	if tn := node.GetTypeName(); tn != nil {
		return listToTableRef(tn.GetNames())
	}
	if list := node.GetList(); list != nil {
		return listToTableRef(list.GetItems())
	}
	return sqllex.TableRef{}, false
}

func checkAlterDefaultPrivilegesSchemaAST(adp *pg_query.AlterDefaultPrivilegesStmt, displayPath, expectedSchema string) []Violation {
	var schemas []string
	for _, opt := range adp.GetOptions() {
		de := opt.GetDefElem()
		if de == nil || !strings.EqualFold(de.GetDefname(), "schemas") {
			continue
		}
		if list := de.GetArg().GetList(); list != nil {
			for _, item := range list.GetItems() {
				if s := item.GetString_(); s != nil {
					schemas = append(schemas, strings.ToLower(s.GetSval()))
				}
			}
		}
	}
	if len(schemas) == 0 {
		if expectedSchema == schemaPublic {
			return nil
		}
		return []Violation{{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("ALTER DEFAULT PRIVILEGES must explicitly target IN SCHEMA %q", expectedSchema),
		}}
	}
	var violations []Violation
	for _, sc := range schemas {
		if !strings.EqualFold(sc, expectedSchema) {
			violations = append(violations, Violation{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: fmt.Sprintf("ALTER DEFAULT PRIVILEGES IN SCHEMA %q must target schema %q", sc, expectedSchema),
			})
		}
	}
	return violations
}

func checkGrantSchemaTargetsAST(
	gs *pg_query.GrantStmt,
	s parsedMigrationStmt,
	displayPath, expectedSchema string,
	peerCatalog peerMigrationCatalog,
) []Violation {
	op := "REVOKE"
	if gs.GetIsGrant() {
		op = "GRANT"
	}
	if gs.GetTargtype() == pg_query.GrantTargetType_ACL_TARGET_ALL_IN_SCHEMA {
		return checkGrantSchemaNameListAST(gs.GetObjects(), op+" ON ALL OBJECTS IN SCHEMA", displayPath, expectedSchema)
	}
	if gs.GetTargtype() != pg_query.GrantTargetType_ACL_TARGET_OBJECT {
		return nil
	}
	switch gs.GetObjtype() {
	case pg_query.ObjectType_OBJECT_SCHEMA:
		return checkGrantSchemaNameListAST(gs.GetObjects(), op+" ON SCHEMA", displayPath, expectedSchema)
	case pg_query.ObjectType_OBJECT_TABLE:
		return checkGrantTableTargetsAST(gs, op, s, displayPath, expectedSchema, peerCatalog)
	case pg_query.ObjectType_OBJECT_FUNCTION, pg_query.ObjectType_OBJECT_PROCEDURE, pg_query.ObjectType_OBJECT_ROUTINE,
		pg_query.ObjectType_OBJECT_SEQUENCE, pg_query.ObjectType_OBJECT_TYPE, pg_query.ObjectType_OBJECT_DOMAIN:
		return checkGrantObjectTargetsAST(gs.GetObjects(), op+" target", displayPath, expectedSchema)
	default:
		return nil
	}
}

func checkGrantSchemaNameListAST(objects []*pg_query.Node, actionLabel, displayPath, expectedSchema string) []Violation {
	var violations []Violation
	for _, obj := range objects {
		if s := obj.GetString_(); s != nil && !strings.EqualFold(s.GetSval(), expectedSchema) {
			violations = append(violations, Violation{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: fmt.Sprintf("migration %s %q must target schema %q", actionLabel, strings.ToLower(s.GetSval()), expectedSchema),
			})
		}
	}
	return violations
}

func checkGrantObjectTargetsAST(objects []*pg_query.Node, kind, displayPath, expectedSchema string) []Violation {
	var violations []Violation
	for _, obj := range objects {
		if ref, ok := extractGenericObjectRef(obj); ok {
			violations = append(violations, checkSchemaTarget(ref, kind, displayPath, expectedSchema)...)
		}
	}
	return violations
}

func checkGrantTableTargetsAST(
	gs *pg_query.GrantStmt,
	op string,
	s parsedMigrationStmt,
	displayPath, expectedSchema string,
	peerCatalog peerMigrationCatalog,
) []Violation {
	if !s.inFunction && !s.dynamic && isAllowedExtensionPublicGrantStmt(gs, expectedSchema, peerCatalog) {
		return nil
	}
	var violations []Violation
	for _, obj := range gs.GetObjects() {
		rv := obj.GetRangeVar()
		if rv == nil {
			continue
		}
		violations = append(violations, checkSchemaTarget(rangeVarRef(rv), op+" target", displayPath, expectedSchema)...)
	}
	return violations
}

func dropStmtTargetKind(removeType pg_query.ObjectType) (string, bool, bool) {
	switch removeType {
	case pg_query.ObjectType_OBJECT_TABLE, pg_query.ObjectType_OBJECT_VIEW, pg_query.ObjectType_OBJECT_MATVIEW,
		pg_query.ObjectType_OBJECT_SEQUENCE, pg_query.ObjectType_OBJECT_FOREIGN_TABLE, pg_query.ObjectType_OBJECT_STATISTIC_EXT:
		return "DROP relation target", false, false
	case pg_query.ObjectType_OBJECT_INDEX:
		return "DROP INDEX target", false, true
	case pg_query.ObjectType_OBJECT_POLICY, pg_query.ObjectType_OBJECT_TRIGGER, pg_query.ObjectType_OBJECT_RULE:
		return "DROP table member target", true, false
	case pg_query.ObjectType_OBJECT_FUNCTION, pg_query.ObjectType_OBJECT_PROCEDURE,
		pg_query.ObjectType_OBJECT_ROUTINE, pg_query.ObjectType_OBJECT_AGGREGATE:
		return "DROP FUNCTION target", false, false
	case pg_query.ObjectType_OBJECT_TYPE, pg_query.ObjectType_OBJECT_DOMAIN:
		return "DROP TYPE target", false, false
	default:
		return "", false, false
	}
}

func checkDropSchemaTargetsAST(
	ds *pg_query.DropStmt,
	s parsedMigrationStmt,
	displayPath, expectedSchema string,
	ownedPublicIndexes map[string]bool,
	peerCatalog peerMigrationCatalog,
) []Violation {
	if ds.GetRemoveType() == pg_query.ObjectType_OBJECT_SCHEMA {
		return checkGrantSchemaNameListAST(ds.GetObjects(), "DROP SCHEMA", displayPath, expectedSchema)
	}
	kind, memberDrop, isIndexDrop := dropStmtTargetKind(ds.GetRemoveType())
	if kind == "" {
		return nil
	}

	var refs []sqllex.TableRef
	for _, obj := range ds.GetObjects() {
		ref, ok := extractDropTargetRef(obj, memberDrop)
		if !ok {
			continue
		}
		if isIndexDrop && canExtensionDropPublicIndex(ref, s, expectedSchema, ownedPublicIndexes, peerCatalog) {
			continue
		}
		refs = append(refs, ref)
	}
	return checkSchemaTargets(refs, kind, displayPath, expectedSchema)
}

func extractDropTargetRef(obj *pg_query.Node, memberDrop bool) (sqllex.TableRef, bool) {
	if list := obj.GetList(); list != nil {
		if memberDrop {
			return dropMemberTableRef(list.GetItems())
		}
		return listToTableRef(list.GetItems())
	}
	return extractGenericObjectRef(obj)
}

func canExtensionDropPublicIndex(
	ref sqllex.TableRef,
	s parsedMigrationStmt,
	expectedSchema string,
	ownedPublicIndexes map[string]bool,
	peerCatalog peerMigrationCatalog,
) bool {
	if expectedSchema == schemaPublic || s.inFunction || s.inDoBlock || s.dynamic {
		return false
	}
	idxName := strings.ToLower(ref.Table)
	return strings.EqualFold(ref.Schema, schemaPublic) &&
		isExtensionOwnedPublicIndexName(idxName, expectedSchema) &&
		ownedPublicIndexes[idxName] &&
		!peerCatalog.indexNames[idxName]
}

func isKernelTableName(table string) bool {
	return strings.HasPrefix(strings.ToLower(table), "sys_")
}

func isProtectedInfraTable(table string) bool {
	lower := strings.ToLower(table)
	return strings.HasPrefix(lower, "sys_") ||
		strings.HasPrefix(lower, "river_") ||
		lower == "goose_db_version" ||
		strings.Contains(lower, "password")
}

func isSensitiveColumnName(col string) bool {
	lower := strings.ToLower(col)
	if lower == "password_hash" || lower == "secret_ciphertext" || lower == "private_key" {
		return true
	}
	for _, suffix := range []string{"_password_hash", "_ciphertext", "_sha256", "_secret", "_secret_hash", "_token_hash", "_key_hash", "_code_hash"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func isSensitivePublicTable(table string, peerCatalog peerMigrationCatalog) bool {
	lower := strings.ToLower(table)
	if len(peerCatalog.sensitiveTableCols[lower]) > 0 {
		return true
	}
	for _, token := range []string{"totp", "recovery_code", "api_key", "access_token", "session", "otp_challenge", "secret"} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func isExtensionOwnedPublicIndexName(idxName, expectedSchema string) bool {
	return strings.HasPrefix(strings.ToLower(idxName), "idx_"+strings.ToLower(expectedSchema)+"_")
}

func isAllowedExtensionPublicTable(ref sqllex.TableRef, expectedSchema string) bool {
	return expectedSchema != schemaPublic &&
		strings.EqualFold(ref.Schema, schemaPublic) &&
		!isProtectedInfraTable(ref.Table)
}

func isAllowedExtensionPublicGrantStmt(gs *pg_query.GrantStmt, expectedSchema string, peerCatalog peerMigrationCatalog) bool {
	if expectedSchema == schemaPublic ||
		gs.GetObjtype() != pg_query.ObjectType_OBJECT_TABLE ||
		gs.GetTargtype() != pg_query.GrantTargetType_ACL_TARGET_OBJECT ||
		len(gs.GetObjects()) == 0 ||
		len(gs.GetPrivileges()) == 0 {
		return false
	}
	if grantHasPublicGrantee(gs.GetGrantees()) || !grantPrivilegesAreSelectOnly(gs.GetPrivileges()) {
		return false
	}
	return grantTableTargetsRespectSensitivity(gs.GetObjects(), gs.GetPrivileges(), expectedSchema, peerCatalog)
}

func grantHasPublicGrantee(grantees []*pg_query.Node) bool {
	for _, g := range grantees {
		if rs := g.GetRoleSpec(); rs != nil && rs.GetRoletype() == pg_query.RoleSpecType_ROLESPEC_PUBLIC {
			return true
		}
	}
	return false
}

func grantPrivilegesAreSelectOnly(privileges []*pg_query.Node) bool {
	for _, p := range privileges {
		ap := p.GetAccessPriv()
		if ap == nil || !strings.EqualFold(ap.GetPrivName(), "select") {
			return false
		}
	}
	return true
}

func grantTableTargetsRespectSensitivity(
	objects, privileges []*pg_query.Node,
	expectedSchema string,
	peerCatalog peerMigrationCatalog,
) bool {
	for _, obj := range objects {
		rv := obj.GetRangeVar()
		if rv == nil {
			return false
		}
		ref := rangeVarRef(rv)
		if strings.EqualFold(ref.Schema, expectedSchema) {
			continue
		}
		if !isAllowedExtensionPublicTable(ref, expectedSchema) {
			return false
		}
		if !grantPrivilegesSafeForPublicTable(ref.Table, privileges, peerCatalog) {
			return false
		}
	}
	return true
}

func grantPrivilegesSafeForPublicTable(table string, privileges []*pg_query.Node, peerCatalog peerMigrationCatalog) bool {
	sensitiveTable := isSensitivePublicTable(table, peerCatalog)
	peerCols := peerCatalog.sensitiveTableCols[strings.ToLower(table)]
	for _, p := range privileges {
		cols := nodeStringList(p.GetAccessPriv().GetCols())
		if sensitiveTable && len(cols) == 0 {
			return false
		}
		for _, col := range cols {
			if isSensitiveColumnName(col) || peerCols[col] {
				return false
			}
		}
	}
	return true
}

func isKernelIndexName(index string) bool {
	lower := strings.ToLower(index)
	return strings.HasPrefix(lower, "idx_sys_") || strings.HasPrefix(lower, "uq_sys_")
}

func checkSchemaTargets(refs []sqllex.TableRef, kind, displayPath, expectedSchema string) []Violation {
	out := make([]Violation, 0, len(refs))
	for _, ref := range refs {
		out = append(out, checkSchemaTarget(ref, kind, displayPath, expectedSchema)...)
	}
	return out
}

func checkSchemaTarget(ref sqllex.TableRef, kind, displayPath, expectedSchema string) []Violation {
	if isPGSystemCatalogRef(ref) {
		return nil
	}
	if ref.Schema == "" {
		return []Violation{{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("migration %s %q must explicitly qualify schema %q (e.g. %s.%s)", kind, ref.Table, expectedSchema, expectedSchema, ref.Table),
		}}
	}
	if strings.EqualFold(ref.Schema, expectedSchema) {
		return nil
	}
	return []Violation{{
		Check:   checkSchemaIsolation,
		File:    displayPath,
		Message: fmt.Sprintf("migration %s %q must be in schema %q", kind, ref.QualifiedKey(), expectedSchema),
	}}
}

func isPGSystemCatalogRef(ref sqllex.TableRef) bool {
	if strings.EqualFold(ref.Schema, schemaPGCatalog) || strings.EqualFold(ref.Schema, "information_schema") {
		return true
	}
	return ref.Schema == "" && strings.HasPrefix(strings.ToLower(ref.Table), "pg_")
}

func checkCrossDomainForeignKeysAST(stmts []parsedMigrationStmt, displayPath string, cfg Config) []Violation {
	var violations []Violation
	for _, s := range stmts {
		if s.node == nil {
			continue
		}
		if cs := s.node.GetCreateStmt(); cs != nil {
			srcRef := rangeVarRef(cs.GetRelation())
			violations = append(violations, checkFKConstraintsInNode(srcRef, s.node, displayPath, cfg)...)
			continue
		}
		if ats := s.node.GetAlterTableStmt(); ats != nil && ats.GetObjtype() == pg_query.ObjectType_OBJECT_TABLE {
			srcRef := rangeVarRef(ats.GetRelation())
			violations = append(violations, checkFKConstraintsInNode(srcRef, s.node, displayPath, cfg)...)
		}
	}
	return violations
}

func checkFKConstraintsInNode(srcRef sqllex.TableRef, node *pg_query.Node, displayPath string, cfg Config) []Violation {
	srcSchema := srcRef.NormSchema()
	srcOwnerKey, srcOwnerLabel := tableFKOwner(srcSchema, srcRef.Table, cfg)
	var violations []Violation

	walkAST(node, func(n any) bool {
		con, ok := n.(*pg_query.Constraint)
		if !ok || con.GetContype() != pg_query.ConstrType_CONSTR_FOREIGN || con.GetPktable() == nil {
			return true
		}
		targetRef := rangeVarRef(con.GetPktable())
		if targetRef.Schema == "" && !isPGSystemCatalogRef(targetRef) {
			violations = append(violations, Violation{
				Check: checkSchemaIsolation,
				File:  displayPath,
				Message: fmt.Sprintf(
					"foreign key REFERENCES target %q on table %q must explicitly qualify its schema",
					targetRef.Table, srcRef.QualifiedKey(),
				),
			})
		}
		targetSchema := targetRef.NormSchema()
		targetOwnerKey, targetOwnerLabel := tableFKOwner(targetSchema, targetRef.Table, cfg)
		if srcSchema == targetSchema && srcOwnerKey != "" && srcOwnerKey == targetOwnerKey {
			return true
		}
		violations = append(violations, Violation{
			Check: "check4_cross_domain_fk",
			File:  displayPath,
			Message: fmt.Sprintf(
				"cross-domain foreign key is forbidden: table %q (owner %q) must not reference %q (owner %q)",
				srcRef.Canonical(), srcOwnerLabel, targetRef.Canonical(), targetOwnerLabel,
			),
		})
		return true
	})
	return violations
}

func tableFKOwner(schema, table string, cfg Config) (string, string) {
	if strings.EqualFold(strings.TrimSpace(table), tableSysEventInbox) {
		return "prefix:" + tableSysEventInbox, tableSysEventInbox
	}
	if owner, owned := cfg.explicitTableOwner(schema, table); owned {
		return "domain:" + owner, owner
	}
	if owner, matched := cfg.prefixTableOwner(schema, table); matched {
		return "domain:" + owner, owner
	}
	prefix := tableOwnerPrefix(table)
	if prefix == "" {
		return "", ""
	}
	return "prefix:" + prefix, prefix
}

func tableOwnerPrefix(tableName string) string {
	base := strings.ToLower(tableName)
	if _, after, ok := strings.Cut(base, "."); ok {
		base = after
	}
	if base == tableSysEventInbox {
		return tableSysEventInbox
	}
	if idx := strings.IndexByte(base, '_'); idx > 0 {
		return base[:idx+1]
	}
	return base
}
