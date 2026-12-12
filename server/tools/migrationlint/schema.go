package main

import (
	"fmt"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

func collectMigrationRLSStateAST(stmts []parsedMigrationStmt, displayPath string, tables map[string]*tenantTableState) {
	for _, s := range stmts {
		if s.inFunction || s.node == nil {
			continue
		}
		if cs := s.node.GetCreateStmt(); cs != nil {
			if cs.GetRelation().GetRelpersistence() == "t" {
				continue
			}
			tableName := rangeVarRef(cs.GetRelation()).QualifiedKey()
			if createStmtHasTeamIDUUID(cs) && !isExemptFromTenantRLS(tableName) {
				markTenantTable(tables, tableName, displayPath)
			}
			continue
		}
		if ats := s.node.GetAlterTableStmt(); ats != nil && ats.GetObjtype() == pg_query.ObjectType_OBJECT_TABLE {
			applyAlterTableRLSAST(ats, displayPath, tables)
		}
	}
}

func createStmtHasTeamIDUUID(cs *pg_query.CreateStmt) bool {
	for _, elt := range cs.GetTableElts() {
		col := elt.GetColumnDef()
		if col != nil && strings.EqualFold(col.GetColname(), "team_id") && isUUIDTypeName(col.GetTypeName()) {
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
				strings.EqualFold(col.GetColname(), "team_id") &&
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
	st.hasTeamID = true
}

func checkMigrationSchemaIsolationAST(stmts []parsedMigrationStmt, displayPath, expectedSchema string) []Violation {
	var violations []Violation
	for _, s := range stmts {
		if s.inFunction || s.dynamic || s.node == nil {
			continue
		}
		violations = append(violations, checkSchemaIsolatedNode(s.node, displayPath, expectedSchema)...)
	}
	return violations
}

func checkSchemaIsolatedNode(node *pg_query.Node, displayPath, expectedSchema string) []Violation {
	if cs := node.GetCreateSchemaStmt(); cs != nil {
		schemaName := strings.ToLower(cs.GetSchemaname())
		if schemaName != expectedSchema {
			return []Violation{{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: fmt.Sprintf("migration must not create schema %q; expected %q", schemaName, expectedSchema),
			}}
		}
		return nil
	}
	if ref, kind, ok := extractSingleSchemaTargetAST(node); ok {
		return checkSchemaTarget(ref, kind, displayPath, expectedSchema)
	}
	return checkMultiSchemaTargetAST(node, displayPath, expectedSchema)
}

func extractSingleSchemaTargetAST(node *pg_query.Node) (sqllex.TableRef, string, bool) {
	if ref, kind, ok := extractRelationSchemaTargetAST(node); ok {
		return ref, kind, true
	}
	return extractObjectSchemaTargetAST(node)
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
	case node.GetAlterTableStmt() != nil:
		if node.GetAlterTableStmt().GetObjtype() != pg_query.ObjectType_OBJECT_TABLE {
			return sqllex.TableRef{}, "", false
		}
		return rangeVarRef(node.GetAlterTableStmt().GetRelation()), "ALTER TABLE target", true
	case node.GetIndexStmt() != nil:
		return rangeVarRef(node.GetIndexStmt().GetRelation()), "CREATE INDEX target", true
	case node.GetCreatePolicyStmt() != nil:
		return rangeVarRef(node.GetCreatePolicyStmt().GetTable()), "CREATE POLICY target", true
	case node.GetAlterPolicyStmt() != nil:
		return rangeVarRef(node.GetAlterPolicyStmt().GetTable()), "ALTER POLICY target", true
	case node.GetCreateTrigStmt() != nil:
		return rangeVarRef(node.GetCreateTrigStmt().GetRelation()), "CREATE TRIGGER target", true
	default:
		return sqllex.TableRef{}, "", false
	}
}

func checkMultiSchemaTargetAST(node *pg_query.Node, displayPath, expectedSchema string) []Violation {
	if ds := node.GetDropStmt(); ds != nil {
		return checkDropSchemaTargetsAST(ds, displayPath, expectedSchema)
	}
	if gs := node.GetGrantStmt(); gs != nil &&
		gs.GetObjtype() == pg_query.ObjectType_OBJECT_TABLE &&
		gs.GetTargtype() == pg_query.GrantTargetType_ACL_TARGET_OBJECT {
		op := "REVOKE target"
		if gs.GetIsGrant() {
			op = "GRANT target"
		}
		refs := make([]sqllex.TableRef, 0, len(gs.GetObjects()))
		for _, obj := range gs.GetObjects() {
			if rv := obj.GetRangeVar(); rv != nil {
				refs = append(refs, rangeVarRef(rv))
			}
		}
		return checkSchemaTargets(refs, op, displayPath, expectedSchema)
	}
	return nil
}

func checkDropSchemaTargetsAST(ds *pg_query.DropStmt, displayPath, expectedSchema string) []Violation {
	var kind string
	memberDrop := false
	switch ds.GetRemoveType() {
	case pg_query.ObjectType_OBJECT_TABLE:
		kind = "DROP TABLE target"
	case pg_query.ObjectType_OBJECT_INDEX:
		kind = "DROP INDEX target"
	case pg_query.ObjectType_OBJECT_POLICY:
		kind = "DROP POLICY target"
		memberDrop = true
	case pg_query.ObjectType_OBJECT_TRIGGER:
		kind = "DROP TRIGGER target"
		memberDrop = true
	default:
		return nil
	}

	var refs []sqllex.TableRef
	for _, obj := range ds.GetObjects() {
		list := obj.GetList()
		if list == nil {
			continue
		}
		var (
			ref sqllex.TableRef
			ok  bool
		)
		if memberDrop {
			ref, ok = dropMemberTableRef(list.GetItems())
		} else {
			ref, ok = listToTableRef(list.GetItems())
		}
		if ok {
			refs = append(refs, ref)
		}
	}
	return checkSchemaTargets(refs, kind, displayPath, expectedSchema)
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

func checkCrossDomainForeignKeysAST(stmts []parsedMigrationStmt, displayPath string) []Violation {
	var violations []Violation
	for _, s := range stmts {
		if s.inFunction || s.node == nil {
			continue
		}
		if cs := s.node.GetCreateStmt(); cs != nil {
			srcRef := rangeVarRef(cs.GetRelation())
			violations = append(violations, checkFKConstraintsInNode(srcRef, s.node, displayPath)...)
			continue
		}
		if ats := s.node.GetAlterTableStmt(); ats != nil && ats.GetObjtype() == pg_query.ObjectType_OBJECT_TABLE {
			srcRef := rangeVarRef(ats.GetRelation())
			violations = append(violations, checkFKConstraintsInNode(srcRef, s.node, displayPath)...)
		}
	}
	return violations
}

func checkFKConstraintsInNode(srcRef sqllex.TableRef, node *pg_query.Node, displayPath string) []Violation {
	srcSchema := srcRef.NormSchema()
	srcPrefix := tableOwnerPrefix(srcRef.Table)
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
		targetPrefix := tableOwnerPrefix(targetRef.Table)
		if srcSchema == targetSchema && srcPrefix != "" && srcPrefix == targetPrefix {
			return true
		}
		violations = append(violations, Violation{
			Check: "check4_cross_domain_fk",
			File:  displayPath,
			Message: fmt.Sprintf(
				"cross-domain foreign key is forbidden: table %q (owner %q) must not reference %q (owner %q)",
				srcRef.Canonical(), srcPrefix, targetRef.Canonical(), targetPrefix,
			),
		})
		return true
	})
	return violations
}

func normalizedSchema(schema string) string {
	if schema == "" {
		return schemaPublic
	}
	return strings.ToLower(schema)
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
