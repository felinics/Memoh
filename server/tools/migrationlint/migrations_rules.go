package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

func checkAuditGrants(sqlText, displayPath string) []Violation {
	violations := checkStaticAuditGrants(sqlText, displayPath)
	for _, dynSQL := range extractDynamicExecuteSQL(sqlText) {
		violations = append(violations, checkStaticAuditGrants(dynSQL, displayPath)...)
	}
	return violations
}

func checkStaticAuditGrants(sqlText, displayPath string) []Violation {
	// Strip comments and single-quoted string literals, while flattening $$ markers into spaces so
	// GRANT statements inside DO $$ ... $$ blocks are inspected accurately.
	sanitized := sqllex.SanitizeKeepDollarBodies(sqlText)
	matches := reGrantStmt.FindAllStringSubmatch(sanitized, -1)

	violations := make([]Violation, 0, len(matches))
	for _, m := range matches {
		privs := strings.TrimSpace(m[1])
		onClause := strings.TrimSpace(m[2])
		violations = append(violations, checkSingleAuditGrant(privs, onClause, displayPath)...)
	}
	return violations
}

func checkSingleAuditGrant(privs, onClause, displayPath string) []Violation {
	if isAllTablesInSchemaClause(onClause) {
		if badPriv := reForbiddenPrivs.FindString(privs); badPriv != "" {
			return []Violation{{
				Check: "check1_immutable_audit_grants",
				File:  displayPath,
				Message: fmt.Sprintf(
					"GRANT %s ON ALL TABLES IN SCHEMA is forbidden (would grant mutation privileges on immutable audit_* and kernel sys_* tables; got privileges %q)",
					strings.ToUpper(badPriv), privs,
				),
			}}
		}
		return nil
	}
	upperOn := strings.ToUpper(onClause)
	for _, nonTablePrefix := range []string{"SCHEMA ", "SEQUENCE ", "ALL SEQUENCES ", "FUNCTION ", "PROCEDURE ", "DATABASE ", "ROLE "} {
		if strings.HasPrefix(upperOn, nonTablePrefix) {
			return nil
		}
	}
	if strings.HasPrefix(upperOn, "TABLE ") {
		onClause = strings.TrimSpace(onClause[len("TABLE "):])
	}
	var violations []Violation
	for rawTarget := range strings.SplitSeq(onClause, ",") {
		target := sqllex.NormalizeIdentifierRef(rawTarget)
		base := target
		if _, after, hasDot := strings.Cut(target, "."); hasDot {
			base = after
		}
		if !strings.HasPrefix(base, "audit_") {
			continue
		}
		if badPriv := reForbiddenPrivs.FindString(privs); badPriv != "" {
			violations = append(violations, Violation{
				Check:   "check1_immutable_audit_grants",
				File:    displayPath,
				Message: fmt.Sprintf("GRANT on immutable audit table %q must not include %s (got privileges %q)", target, strings.ToUpper(badPriv), privs),
			})
		}
	}
	return violations
}

func isAllTablesInSchemaClause(onClause string) bool {
	fields := strings.Fields(strings.ToUpper(onClause))
	return len(fields) >= 4 && fields[0] == "ALL" && fields[1] == "TABLES" && fields[2] == "IN" && fields[3] == "SCHEMA"
}

func checkKernelTableOwnership(sqlText, migrationBaseName, displayPath string) []Violation {
	if strings.HasSuffix(migrationBaseName, "_sys_core.sql") {
		return nil
	}

	tokens := sqllex.Tokenize(sqllex.SanitizeKeepDollarBodies(sqlText), migrationLexOpts)
	stmts := sqllex.SplitTokensOnSemicolon(tokens)

	var violations []Violation
	for _, stmt := range stmts {
		for i := range stmt {
			if !isSQLStmtStart(stmt, i) {
				continue
			}
			violations = append(violations, checkKernelOwnershipAtToken(stmt, i, migrationBaseName, displayPath)...)
		}
	}
	return violations
}

func checkKernelOwnershipAtToken(stmt []sqllex.Token, i int, migrationBaseName, displayPath string) []Violation {
	switch {
	case sqllex.IsWord(stmt, i, "alter") && sqllex.IsWord(stmt, i+1, "table"):
		k := skipOptionalIfExistsOnly(stmt, i+2)
		if ref, _, ok := sqllex.ReadTableRef(stmt, k); ok && isForbiddenKernelTable(migrationBaseName, ref.Table) {
			return []Violation{{
				Check:   checkCodeKernelOwnership,
				File:    displayPath,
				Message: fmt.Sprintf("migration %q must not ALTER kernel table %q outside *_sys_core.sql", migrationBaseName, ref.Canonical()),
			}}
		}
	case sqllex.IsWord(stmt, i, "create") && sqllex.IsWord(stmt, i+1, "policy"):
		if v, ok := checkPolicyKernelOwnership(stmt, i+2, "CREATE POLICY", migrationBaseName, displayPath); ok {
			return []Violation{v}
		}
	case sqllex.IsWord(stmt, i, "drop") && sqllex.IsWord(stmt, i+1, "policy"):
		k := skipOptionalIfExistsOnly(stmt, i+2)
		if v, ok := checkPolicyKernelOwnership(stmt, k, "DROP POLICY", migrationBaseName, displayPath); ok {
			return []Violation{v}
		}
	case sqllex.IsWord(stmt, i, "grant") || sqllex.IsWord(stmt, i, "revoke"):
		return checkGrantRevokeKernelOwnership(stmt, i, migrationBaseName, displayPath)
	}
	return nil
}

func skipOptionalIfExistsOnly(stmt []sqllex.Token, k int) int {
	if sqllex.IsWord(stmt, k, "if") && sqllex.IsWord(stmt, k+1, "exists") {
		k += 2
	}
	if sqllex.IsWord(stmt, k, "only") {
		k++
	}
	return k
}

func checkPolicyKernelOwnership(
	stmt []sqllex.Token,
	k int,
	action, migrationBaseName, displayPath string,
) (Violation, bool) {
	if k >= len(stmt) || !stmt[k].IsIdent() || !sqllex.IsWord(stmt, k+1, "on") {
		return Violation{}, false
	}
	ref, _, ok := sqllex.ReadTableRef(stmt, k+2)
	if !ok || !isForbiddenKernelTable(migrationBaseName, ref.Table) {
		return Violation{}, false
	}
	return Violation{
		Check:   checkCodeKernelOwnership,
		File:    displayPath,
		Message: fmt.Sprintf("migration %q must not %s on kernel table %q outside *_sys_core.sql", migrationBaseName, action, ref.Canonical()),
	}, true
}

func checkGrantRevokeKernelOwnership(stmt []sqllex.Token, i int, migrationBaseName, displayPath string) []Violation {
	op := strings.ToUpper(stmt[i].Text)
	var violations []Violation
	if op == "GRANT" {
		if badPriv, ok := findGrantAllTablesMutationPriv(stmt, i); ok {
			violations = append(violations, Violation{
				Check: checkCodeKernelOwnership,
				File:  displayPath,
				Message: fmt.Sprintf(
					"migration %q must not GRANT %s ON ALL TABLES IN SCHEMA outside *_sys_core.sql (would mutate kernel sys_* tables)",
					migrationBaseName, badPriv,
				),
			})
		}
	}
	for _, ref := range extractGrantOrRevokeTargets(stmt, i) {
		if isForbiddenKernelTable(migrationBaseName, ref.Table) {
			violations = append(violations, Violation{
				Check:   checkCodeKernelOwnership,
				File:    displayPath,
				Message: fmt.Sprintf("migration %q must not %s privileges on kernel table %q outside *_sys_core.sql", migrationBaseName, op, ref.Canonical()),
			})
		}
	}
	return violations
}

func findGrantAllTablesMutationPriv(stmt []sqllex.Token, startIdx int) (string, bool) {
	k := startIdx + 1
	badPriv := ""
	for k < len(stmt) {
		if stmt[k].Text == "(" {
			endParen := sqllex.FindMatchingParen(stmt, k)
			if endParen < 0 {
				return "", false
			}
			k = endParen + 1
			continue
		}
		if sqllex.IsWord(stmt, k, "on") {
			k++
			break
		}
		if sqllex.IsWord(stmt, k, "to") || sqllex.IsWord(stmt, k, "from") {
			return "", false
		}
		if badPriv == "" && isForbiddenMutationPrivWord(stmt[k]) {
			badPriv = strings.ToUpper(stmt[k].Text)
		}
		k++
	}
	if badPriv == "" {
		return "", false
	}
	if sqllex.IsWord(stmt, k, "all") && sqllex.IsWord(stmt, k+1, "tables") && sqllex.IsWord(stmt, k+2, "in") && sqllex.IsWord(stmt, k+3, "schema") {
		return badPriv, true
	}
	return "", false
}

func isForbiddenMutationPrivWord(tok sqllex.Token) bool {
	if tok.Kind != sqllex.KindWord {
		return false
	}
	switch strings.ToLower(tok.Text) {
	case sqlKwUpdate, "delete", sqlKwTruncate, "all":
		return true
	default:
		return false
	}
}

func isSQLStmtStart(stmt []sqllex.Token, idx int) bool {
	if idx == 0 {
		return true
	}
	prev := stmt[idx-1]
	if prev.Kind != sqllex.KindWord {
		return false
	}
	switch strings.ToLower(prev.Text) {
	case "begin", "then", "else", "loop":
		return true
	default:
		return false
	}
}

func isForbiddenKernelTable(migrationBaseName, table string) bool {
	if strings.HasSuffix(migrationBaseName, "_sys_core.sql") {
		return false
	}
	return strings.HasPrefix(table, "sys_")
}

func extractGrantOrRevokeTargets(stmt []sqllex.Token, startIdx int) []sqllex.TableRef {
	k, ok := findGrantTargetListStart(stmt, startIdx)
	if !ok {
		return nil
	}
	var refs []sqllex.TableRef
	for k < len(stmt) {
		ref, nextIdx, hasRef := sqllex.ReadTableRef(stmt, k)
		if !hasRef {
			break
		}
		refs = append(refs, ref)
		if nextIdx >= len(stmt) || stmt[nextIdx].Text != "," {
			break
		}
		k = nextIdx + 1
	}
	return refs
}

func findGrantTargetListStart(stmt []sqllex.Token, startIdx int) (int, bool) {
	k := startIdx + 1
	for k < len(stmt) {
		if stmt[k].Text == "(" {
			endParen := sqllex.FindMatchingParen(stmt, k)
			if endParen < 0 {
				return 0, false
			}
			k = endParen + 1
			continue
		}
		if sqllex.IsWord(stmt, k, "on") {
			k++
			break
		}
		if sqllex.IsWord(stmt, k, "to") || sqllex.IsWord(stmt, k, "from") {
			return 0, false
		}
		k++
	}
	if k >= len(stmt) {
		return 0, false
	}
	for _, nonTable := range []string{"schema", "sequence", "all", "function", "procedure", "database", "role", "domain", "type", "foreign", "tablespace", "large"} {
		if sqllex.IsWord(stmt, k, nonTable) {
			return 0, false
		}
	}
	if sqllex.IsWord(stmt, k, "table") {
		k++
	}
	return k, true
}

func checkCrossDomainSQLReferences(sqlText, displayPath, expectedSchema string, cfg Config) []Violation {
	if expectedSchema != "cloud" {
		return nil
	}

	prefixes := cloudForbiddenPrefixes(cfg)
	tokens := sqllex.Tokenize(sqlText, migrationLexOpts)
	var violations []Violation
	for i := 0; i < len(tokens); i++ {
		if i > 0 && tokens[i-1].Text == "." {
			continue
		}
		ref, nextIdx, ok := sqllex.ReadTableRef(tokens, i)
		if !ok {
			continue
		}
		if !hasForbiddenCloudCrossDomainPrefix(ref.Table, prefixes) {
			i = nextIdx - 1
			continue
		}
		if ref.Schema == schemaPublic || (ref.Schema == "" && isCrossDomainSQLTableContext(tokens, i)) {
			violations = append(violations, Violation{
				Check:   "check8_cross_domain_sql_reference",
				File:    displayPath,
				Message: fmt.Sprintf("cloud migration must not reference OSS table %q", ref.Canonical()),
			})
		}
		i = nextIdx - 1
	}
	return violations
}

func cloudForbiddenPrefixes(cfg Config) []string {
	prefixes := slices.Clone(forbiddenCloudCrossDomainPrefixes)
	for name, policy := range cfg.Domains {
		if normalizedSchema(policy.Schema) != schemaPublic {
			continue
		}
		prefix := policy.Prefix
		if prefix == "" {
			prefix = name + "_"
		}
		prefix = strings.ToLower(prefix)
		if !slices.Contains(prefixes, prefix) {
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes
}

func hasForbiddenCloudCrossDomainPrefix(table string, prefixes []string) bool {
	lower := strings.ToLower(table)
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isCrossDomainSQLTableContext(tokens []sqllex.Token, idx int) bool {
	if idx <= 0 {
		return false
	}
	prev := tokens[idx-1]
	if sqllex.IsWord(tokens, idx-1, "only") {
		if idx < 2 {
			return false
		}
		idx--
		prev = tokens[idx-1]
	}
	if prev.Kind != sqllex.KindWord {
		return false
	}
	switch strings.ToLower(prev.Text) {
	case "from":
		return idx < 2 || !sqllex.IsWord(tokens, idx-2, "distinct")
	case "join", sqlKwUpdate, "references", "table", sqlKwTruncate, sqlKwLock, sqlKwUsing, "on":
		return true
	case sqlKwInto:
		return idx >= 2 && (sqllex.IsWord(tokens, idx-2, "insert") || sqllex.IsWord(tokens, idx-2, "merge"))
	default:
		return false
	}
}
