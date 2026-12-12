package main

import (
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

func checkMigrationSchemaIsolation(upSQL, displayPath, expectedSchema string) []Violation {
	tokens := sqllex.Tokenize(upSQL, migrationLexOpts)
	stmts := sqllex.SplitTokensOnSemicolon(tokens)

	var violations []Violation
	for _, stmt := range stmts {
		for _, sub := range topLevelSubStatements(stmt) {
			violations = append(violations, checkSchemaIsolatedSubStmt(sub, displayPath, expectedSchema)...)
		}
	}
	return violations
}

func checkSchemaIsolatedSubStmt(stmt []sqllex.Token, displayPath, expectedSchema string) []Violation {
	if schemaName, ok := parseCreateSchemaName(stmt); ok {
		if schemaName != expectedSchema {
			return []Violation{{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: fmt.Sprintf("migration must not create schema %q; expected %q", schemaName, expectedSchema),
			}}
		}
		return nil
	}
	if ref, kind, ok := parseSingleSchemaTargetStmt(stmt); ok {
		return checkSchemaTarget(ref, kind, displayPath, expectedSchema)
	}
	return checkSchemaIsolatedMultiTargetStmt(stmt, displayPath, expectedSchema)
}

func parseSingleSchemaTargetStmt(stmt []sqllex.Token) (sqllex.TableRef, string, bool) {
	if srcRef, ok := parseCreateTableRef(stmt); ok {
		return srcRef, "table", true
	}
	if viewRef, ok := parseCreateViewRef(stmt); ok {
		return viewRef, "view", true
	}
	if fnRef, ok := parseCreateFunctionRef(stmt); ok {
		return fnRef, "function", true
	}
	if alterRef, _, ok := parseAlterTableTokenSlice(stmt); ok {
		return alterRef, "ALTER TABLE target", true
	}
	if idxTableRef, ok := parseCreateIndexTableRef(stmt); ok {
		return idxTableRef, "CREATE INDEX target", true
	}
	if policyTableRef, kind, ok := parsePolicyTableRef(stmt); ok {
		return policyTableRef, kind, true
	}
	return parseTriggerTableRef(stmt)
}

func checkSchemaIsolatedMultiTargetStmt(stmt []sqllex.Token, displayPath, expectedSchema string) []Violation {
	if dropRefs, ok := parseDropTableRefs(stmt); ok {
		return checkSchemaTargets(dropRefs, "DROP TABLE target", displayPath, expectedSchema)
	}
	if dropIdxRefs, ok := parseDropIndexRefs(stmt); ok {
		return checkSchemaTargets(dropIdxRefs, "DROP INDEX target", displayPath, expectedSchema)
	}
	if sqllex.IsWord(stmt, 0, "grant") || sqllex.IsWord(stmt, 0, "revoke") {
		op := strings.ToUpper(stmt[0].Text)
		return checkSchemaTargets(extractGrantOrRevokeTargets(stmt, 0), op+" target", displayPath, expectedSchema)
	}
	return nil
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
	if strings.EqualFold(ref.Schema, "pg_catalog") || strings.EqualFold(ref.Schema, "information_schema") {
		return true
	}
	return ref.Schema == "" && strings.HasPrefix(strings.ToLower(ref.Table), "pg_")
}

func parseCreateTableRef(stmt []sqllex.Token) (sqllex.TableRef, bool) {
	ref, _, ok := parseCreateTableHeader(stmt)
	return ref, ok
}

func parseCreateTableHeader(stmt []sqllex.Token) (sqllex.TableRef, int, bool) {
	i := 0
	if !sqllex.IsWord(stmt, i, "create") {
		return sqllex.TableRef{}, 0, false
	}
	i++
	if sqllex.IsWord(stmt, i, "temp") || sqllex.IsWord(stmt, i, "temporary") {
		return sqllex.TableRef{}, 0, false
	}
	if sqllex.IsWord(stmt, i, "unlogged") {
		i++
	}
	if !sqllex.IsWord(stmt, i, "table") {
		return sqllex.TableRef{}, 0, false
	}
	i++
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "not") && sqllex.IsWord(stmt, i+2, "exists") {
		i += 3
	}
	return sqllex.ReadTableRef(stmt, i)
}

func parseCreateIndexTableRef(stmt []sqllex.Token) (sqllex.TableRef, bool) {
	i := 0
	if !sqllex.IsWord(stmt, i, "create") {
		return sqllex.TableRef{}, false
	}
	i++
	if sqllex.IsWord(stmt, i, "unique") {
		i++
	}
	if !sqllex.IsWord(stmt, i, "index") {
		return sqllex.TableRef{}, false
	}
	i++
	if sqllex.IsWord(stmt, i, "concurrently") {
		i++
	}
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "not") && sqllex.IsWord(stmt, i+2, "exists") {
		i += 3
	}
	if !sqllex.IsWord(stmt, i, "on") {
		if _, nextIdx, ok := sqllex.ReadTableRef(stmt, i); ok {
			i = nextIdx
		}
	}
	if !sqllex.IsWord(stmt, i, "on") {
		return sqllex.TableRef{}, false
	}
	i++
	if sqllex.IsWord(stmt, i, "only") {
		i++
	}
	ref, _, ok := sqllex.ReadTableRef(stmt, i)
	return ref, ok
}

func parsePolicyTableRef(stmt []sqllex.Token) (sqllex.TableRef, string, bool) {
	var kind string
	var i int
	switch {
	case sqllex.IsWord(stmt, 0, "create") && sqllex.IsWord(stmt, 1, "policy"):
		kind = "CREATE POLICY target"
		i = 2
	case sqllex.IsWord(stmt, 0, "alter") && sqllex.IsWord(stmt, 1, "policy"):
		kind = "ALTER POLICY target"
		i = 2
	case sqllex.IsWord(stmt, 0, "drop") && sqllex.IsWord(stmt, 1, "policy"):
		kind = "DROP POLICY target"
		i = 2
		if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "exists") {
			i += 2
		}
	default:
		return sqllex.TableRef{}, "", false
	}
	if i >= len(stmt) || !stmt[i].IsIdent() || !sqllex.IsWord(stmt, i+1, "on") {
		return sqllex.TableRef{}, "", false
	}
	ref, _, ok := sqllex.ReadTableRef(stmt, i+2)
	return ref, kind, ok
}

func parseTriggerTableRef(stmt []sqllex.Token) (sqllex.TableRef, string, bool) {
	if ref, ok := parseCreateTriggerTableRef(stmt); ok {
		return ref, "CREATE TRIGGER target", true
	}
	if ref, ok := parseDropTriggerTableRef(stmt); ok {
		return ref, "DROP TRIGGER target", true
	}
	return sqllex.TableRef{}, "", false
}

func parseCreateTriggerTableRef(stmt []sqllex.Token) (sqllex.TableRef, bool) {
	if !sqllex.IsWord(stmt, 0, "create") {
		return sqllex.TableRef{}, false
	}
	i := 1
	if sqllex.IsWord(stmt, i, "or") && sqllex.IsWord(stmt, i+1, "replace") {
		i += 2
	}
	if sqllex.IsWord(stmt, i, "constraint") {
		i++
	}
	if !sqllex.IsWord(stmt, i, "trigger") {
		return sqllex.TableRef{}, false
	}
	i++
	if i >= len(stmt) || !stmt[i].IsIdent() {
		return sqllex.TableRef{}, false
	}
	return scanTriggerTargetTable(stmt, i+1)
}

func scanTriggerTargetTable(stmt []sqllex.Token, startIdx int) (sqllex.TableRef, bool) {
	depth := 0
	for i := startIdx; i < len(stmt); i++ {
		switch stmt[i].Text {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if sqllex.IsWord(stmt, i, "on") {
			ref, _, ok := sqllex.ReadTableRef(stmt, i+1)
			return ref, ok
		}
		if sqllex.IsWord(stmt, i, "for") || sqllex.IsWord(stmt, i, "execute") || sqllex.IsWord(stmt, i, "when") {
			return sqllex.TableRef{}, false
		}
	}
	return sqllex.TableRef{}, false
}

func parseDropTriggerTableRef(stmt []sqllex.Token) (sqllex.TableRef, bool) {
	if !sqllex.IsWord(stmt, 0, "drop") || !sqllex.IsWord(stmt, 1, "trigger") {
		return sqllex.TableRef{}, false
	}
	i := 2
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "exists") {
		i += 2
	}
	if i >= len(stmt) || !stmt[i].IsIdent() || !sqllex.IsWord(stmt, i+1, "on") {
		return sqllex.TableRef{}, false
	}
	ref, _, ok := sqllex.ReadTableRef(stmt, i+2)
	return ref, ok
}

func parseDropTableRefs(stmt []sqllex.Token) ([]sqllex.TableRef, bool) {
	if !sqllex.IsWord(stmt, 0, "drop") || !sqllex.IsWord(stmt, 1, "table") {
		return nil, false
	}
	i := 2
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "exists") {
		i += 2
	}
	return readCommaSeparatedTableRefs(stmt, i)
}

func parseDropIndexRefs(stmt []sqllex.Token) ([]sqllex.TableRef, bool) {
	if !sqllex.IsWord(stmt, 0, "drop") || !sqllex.IsWord(stmt, 1, "index") {
		return nil, false
	}
	i := 2
	if sqllex.IsWord(stmt, i, "concurrently") {
		i++
	}
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "exists") {
		i += 2
	}
	return readCommaSeparatedTableRefs(stmt, i)
}

func readCommaSeparatedTableRefs(stmt []sqllex.Token, startIdx int) ([]sqllex.TableRef, bool) {
	var refs []sqllex.TableRef
	for i := startIdx; i < len(stmt); {
		ref, nextIdx, ok := sqllex.ReadTableRef(stmt, i)
		if !ok {
			break
		}
		refs = append(refs, ref)
		if nextIdx >= len(stmt) || stmt[nextIdx].Text != "," {
			break
		}
		i = nextIdx + 1
	}
	return refs, len(refs) > 0
}

func parseCreateViewRef(stmt []sqllex.Token) (sqllex.TableRef, bool) {
	i := 0
	if !sqllex.IsWord(stmt, i, "create") {
		return sqllex.TableRef{}, false
	}
	i++
	if sqllex.IsWord(stmt, i, "or") && sqllex.IsWord(stmt, i+1, "replace") {
		i += 2
	}
	if sqllex.IsWord(stmt, i, "temp") || sqllex.IsWord(stmt, i, "temporary") {
		return sqllex.TableRef{}, false
	}
	if sqllex.IsWord(stmt, i, "recursive") || sqllex.IsWord(stmt, i, "materialized") {
		i++
	}
	if !sqllex.IsWord(stmt, i, "view") {
		return sqllex.TableRef{}, false
	}
	i++
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "not") && sqllex.IsWord(stmt, i+2, "exists") {
		i += 3
	}
	ref, _, ok := sqllex.ReadTableRef(stmt, i)
	return ref, ok
}

func parseCreateFunctionRef(stmt []sqllex.Token) (sqllex.TableRef, bool) {
	i := 0
	if !sqllex.IsWord(stmt, i, "create") {
		return sqllex.TableRef{}, false
	}
	i++
	if sqllex.IsWord(stmt, i, "or") && sqllex.IsWord(stmt, i+1, "replace") {
		i += 2
	}
	if !sqllex.IsWord(stmt, i, "function") && !sqllex.IsWord(stmt, i, "procedure") {
		return sqllex.TableRef{}, false
	}
	ref, _, ok := sqllex.ReadTableRef(stmt, i+1)
	return ref, ok
}

func parseCreateSchemaName(stmt []sqllex.Token) (string, bool) {
	i := 0
	if !sqllex.IsWord(stmt, i, "create") || !sqllex.IsWord(stmt, i+1, "schema") {
		return "", false
	}
	i += 2
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "not") && sqllex.IsWord(stmt, i+2, "exists") {
		i += 3
	}
	if i >= len(stmt) || !stmt[i].IsIdent() {
		return "", false
	}
	return strings.ToLower(stmt[i].Text), true
}

func checkCrossDomainForeignKeys(upSQL, displayPath string) []Violation {
	tokens := sqllex.Tokenize(upSQL, migrationLexOpts)
	stmts := sqllex.SplitTokensOnSemicolon(tokens)

	var violations []Violation
	for _, stmt := range stmts {
		if len(stmt) == 0 {
			continue
		}
		for _, sub := range topLevelSubStatements(stmt) {
			if srcRef, bodyTokens, ok := parseCreateTableTokenSlice(sub); ok {
				violations = append(violations, findCrossDomainReferences(srcRef, bodyTokens, displayPath)...)
				continue
			}
			if srcRef, tailTokens, ok := parseAlterTableTokenSlice(sub); ok {
				violations = append(violations, findCrossDomainReferences(srcRef, tailTokens, displayPath)...)
			}
		}
	}
	return violations
}

func parseCreateTableTokenSlice(stmt []sqllex.Token) (sqllex.TableRef, []sqllex.Token, bool) {
	ref, i, hasRef := parseCreateTableHeader(stmt)
	if !hasRef {
		return sqllex.TableRef{}, nil, false
	}
	if i >= len(stmt) || stmt[i].Text != "(" {
		return sqllex.TableRef{}, nil, false
	}
	endParen := sqllex.FindMatchingParen(stmt, i)
	if endParen <= i {
		return sqllex.TableRef{}, nil, false
	}
	return ref, stmt[i+1 : endParen], true
}

func parseAlterTableTokenSlice(stmt []sqllex.Token) (sqllex.TableRef, []sqllex.Token, bool) {
	i := 0
	if !sqllex.IsWord(stmt, i, "alter") || !sqllex.IsWord(stmt, i+1, "table") {
		return sqllex.TableRef{}, nil, false
	}
	i += 2
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "exists") {
		i += 2
	}
	if sqllex.IsWord(stmt, i, "only") {
		i++
	}
	ref, nextIdx, hasRef := sqllex.ReadTableRef(stmt, i)
	if !hasRef || nextIdx >= len(stmt) {
		return sqllex.TableRef{}, nil, false
	}
	return ref, stmt[nextIdx:], true
}

func findCrossDomainReferences(srcRef sqllex.TableRef, tokens []sqllex.Token, displayPath string) []Violation {
	srcSchema := srcRef.NormSchema()
	srcPrefix := tableOwnerPrefix(srcRef.Table)

	var violations []Violation
	for i := 0; i < len(tokens); i++ {
		if !sqllex.IsWord(tokens, i, "references") {
			continue
		}
		targetRef, nextIdx, hasTarget := sqllex.ReadTableRef(tokens, i+1)
		if !hasTarget {
			continue
		}
		i = nextIdx - 1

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
			continue
		}
		violations = append(violations, Violation{
			Check: "check4_cross_domain_fk",
			File:  displayPath,
			Message: fmt.Sprintf(
				"cross-domain foreign key is forbidden: table %q (owner %q) must not reference %q (owner %q)",
				srcRef.Canonical(), srcPrefix, targetRef.Canonical(), targetPrefix,
			),
		})
	}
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
