package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

var (
	reGrantStmt           = regexp.MustCompile(`(?is)\bGRANT\s+([^;]+?)\s+ON\s+([^;]+?)\s+TO\b`)
	reForbiddenPrivs      = regexp.MustCompile(`(?i)\b(UPDATE|DELETE|TRUNCATE|ALL)\b`)
	reEnableRLS           = regexp.MustCompile(`(?i)\bENABLE\s+ROW\s+LEVEL\s+SECURITY\b`)
	reDisableRLS          = regexp.MustCompile(`(?i)\bDISABLE\s+ROW\s+LEVEL\s+SECURITY\b`)
	reForceRLS            = regexp.MustCompile(`(?i)\bFORCE\s+ROW\s+LEVEL\s+SECURITY\b`)
	reNoForceRLS          = regexp.MustCompile(`(?i)\bNO\s+FORCE\s+ROW\s+LEVEL\s+SECURITY\b`)
	reWildcardRowJSON     = regexp.MustCompile(`(?i)\b(?:to_jsonb|row_to_json)\s*\(\s*(?:old|new)(?:\s*\.\s*\*)?\s*\)`)
	reMigrationFileFormat = regexp.MustCompile(`^(\d{14})_[a-z0-9_]+\.sql$`)

	forbiddenCloudCrossDomainPrefixes = []string{"iam_", "notif_", "wh_"}
	migrationLexOpts                  = sqllex.Options{DollarMode: sqllex.DollarQuoteUnwrap, RedactStringLiteral: true}
	queryLexOpts                      = sqllex.Options{DollarMode: sqllex.DollarQuoteOpaque, RedactStringLiteral: true}
)

type tenantTableState struct {
	createdFile string
	hasTeamID   bool
	enableRLS   bool
	forceRLS    bool
}

// LintMigrations enforces Check 1 (timeouts, tenant FORCE RLS, immutable audit grants), Check 3, Check 4 (cross-domain FK ban),
// and RLS InitPlan enforcement on migrationsDir.
func LintMigrations(migrationsDir string, cfg Config) ([]Violation, error) {
	root, err := os.OpenRoot(migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("open migrations root %q: %w", migrationsDir, err)
	}
	defer func() { _ = root.Close() }()

	relFiles, err := collectMigrationSQLFiles(root, migrationsDir)
	if err != nil {
		return nil, err
	}

	var violations []Violation
	rlsByGroup := make(map[string]map[string]*tenantTableState)
	seenVersionsByGroup := make(map[string]map[string]string)
	var groupOrder []string
	refNow := cfg.referenceTime()

	for _, relPath := range relFiles {
		group := filepath.ToSlash(filepath.Dir(relPath))
		if rlsByGroup[group] == nil {
			rlsByGroup[group] = make(map[string]*tenantTableState)
			seenVersionsByGroup[group] = make(map[string]string)
			groupOrder = append(groupOrder, group)
		}
		fileViolations, lintErr := lintMigrationFile(
			root,
			migrationsDir,
			relPath,
			group,
			cfg,
			refNow,
			seenVersionsByGroup[group],
			rlsByGroup[group],
		)
		if lintErr != nil {
			return nil, lintErr
		}
		violations = append(violations, fileViolations...)
	}

	return append(violations, verifyTenantForceRLS(groupOrder, rlsByGroup)...), nil
}

func collectMigrationSQLFiles(root *os.Root, migrationsDir string) ([]string, error) {
	var relFiles []string
	err := fs.WalkDir(root.FS(), ".", func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if relPath != "." && strings.HasPrefix(filepath.Base(relPath), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(strings.ToLower(relPath), ".sql") {
			relFiles = append(relFiles, filepath.ToSlash(relPath))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk migrations %q: %w", migrationsDir, err)
	}
	slices.Sort(relFiles)
	return relFiles, nil
}

func lintMigrationFile(
	root *os.Root,
	migrationsDir, relPath, group string,
	cfg Config,
	refNow time.Time,
	seenVersions map[string]string,
	rlsTables map[string]*tenantTableState,
) ([]Violation, error) {
	rawBytes, readErr := root.ReadFile(relPath)
	if readErr != nil {
		return nil, fmt.Errorf("read migration %q: %w", relPath, readErr)
	}
	displayPath := filepath.ToSlash(filepath.Join(migrationsDir, relPath))
	content := string(rawBytes)
	baseName := filepath.Base(relPath)

	violations := validateMigrationFilename(baseName, displayPath, group, refNow, seenVersions)
	expectedSchema := cfg.migrationSchema(group)
	violations = append(violations, lintMigrationUpSection(content, displayPath, expectedSchema, rlsTables)...)
	violations = append(violations, checkAuditGrants(content, displayPath)...)
	violations = append(violations, checkWildcardRowSerialization(content, displayPath)...)
	violations = append(violations, checkKernelTableOwnership(content, baseName, displayPath)...)
	violations = append(violations, checkCrossDomainSQLReferences(content, displayPath, expectedSchema, cfg)...)
	return violations, nil
}

func validateMigrationFilename(
	baseName, displayPath, group string,
	refNow time.Time,
	seenVersions map[string]string,
) []Violation {
	matches := reMigrationFileFormat.FindStringSubmatch(baseName)
	if matches == nil {
		return []Violation{{
			Check:   checkMigrationFilename,
			File:    displayPath,
			Message: fmt.Sprintf("migration filename %q must match YYYYMMDDHHMMSS_<slug>.sql", baseName),
		}}
	}
	version := matches[1]
	var violations []Violation
	if prev, dup := seenVersions[version]; dup {
		violations = append(violations, Violation{
			Check:   checkMigrationFilename,
			File:    displayPath,
			Message: fmt.Sprintf("duplicate migration timestamp prefix %q in group %q (conflicts with %q)", version, group, prev),
		})
	} else {
		seenVersions[version] = baseName
	}
	ts, err := time.ParseInLocation("20060102150405", version, time.UTC)
	if err != nil {
		return append(violations, Violation{
			Check:   checkMigrationFilename,
			File:    displayPath,
			Message: fmt.Sprintf("migration filename %q has invalid UTC timestamp %q: %v", baseName, version, err),
		})
	}
	maxAllowed := refNow.UTC().Add(48 * time.Hour)
	if ts.Year() < 2020 || ts.After(maxAllowed) {
		violations = append(violations, Violation{
			Check: checkMigrationFilename,
			File:  displayPath,
			Message: fmt.Sprintf(
				"migration filename %q timestamp %s is outside allowed UTC range [2020-01-01T00:00:00Z, %s]",
				baseName, ts.Format(time.RFC3339), maxAllowed.Format(time.RFC3339),
			),
		})
	}
	return violations
}

func lintMigrationUpSection(
	content, displayPath, expectedSchema string,
	rlsTables map[string]*tenantTableState,
) []Violation {
	upSection, hasUp := sqllex.ExtractGooseUpSection(content)
	if !hasUp {
		return []Violation{{
			Check:   checkMigrationTimeouts,
			File:    displayPath,
			Message: `missing "-- +goose Up" section`,
		}}
	}
	var violations []Violation
	upRawStmts := sqllex.SplitTokensOnSemicolon(sqllex.Tokenize(upSection, rlsRawLexOpts))
	if !hasMigrationTimeoutSetting(upRawStmts, "lock_timeout") {
		violations = append(violations, Violation{
			Check:   checkMigrationTimeouts,
			File:    displayPath,
			Message: `missing lock_timeout in "-- +goose Up" section`,
		})
	}
	if !hasMigrationTimeoutSetting(upRawStmts, "statement_timeout") {
		violations = append(violations, Violation{
			Check:   checkMigrationTimeouts,
			File:    displayPath,
			Message: `missing statement_timeout in "-- +goose Up" section`,
		})
	}
	collectMigrationRLSState(upSection, displayPath, rlsTables)
	violations = append(violations, checkMigrationSchemaIsolation(upSection, displayPath, expectedSchema)...)
	violations = append(violations, checkCrossDomainForeignKeys(upSection, displayPath)...)
	violations = append(violations, checkConcurrentIndexRules(content, upSection, displayPath, expectedSchema)...)
	violations = append(violations, checkMigrationRLSInitPlan(upSection, displayPath)...)
	return violations
}

func verifyTenantForceRLS(groupOrder []string, rlsByGroup map[string]map[string]*tenantTableState) []Violation {
	var violations []Violation
	for _, group := range groupOrder {
		tables := rlsByGroup[group]
		names := make([]string, 0, len(tables))
		for name := range tables {
			names = append(names, name)
		}
		slices.Sort(names)

		for _, name := range names {
			st := tables[name]
			if !st.hasTeamID {
				continue
			}
			if !st.enableRLS || !st.forceRLS {
				violations = append(violations, Violation{
					Check: "check1_tenant_force_rls",
					File:  st.createdFile,
					Message: fmt.Sprintf(
						"tenant table %q (with team_id UUID) must have both ENABLE ROW LEVEL SECURITY and FORCE ROW LEVEL SECURITY (enable=%v, force=%v)",
						name, st.enableRLS, st.forceRLS,
					),
				})
			}
		}
	}
	return violations
}

func hasGooseNoTransaction(content string) bool {
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "--"); ok {
			directive := strings.ToLower(strings.TrimSpace(after))
			if directive == "+goose down" || strings.HasPrefix(directive, "+goose down ") {
				return false
			}
			if directive == "+goose no transaction" || strings.HasPrefix(directive, "+goose no transaction ") {
				return true
			}
		}
	}
	return false
}

func checkConcurrentIndexRules(fullContent, upSQL, displayPath, expectedSchema string) []Violation {
	noTx := hasGooseNoTransaction(fullContent)
	tokens := sqllex.Tokenize(upSQL, migrationLexOpts)
	stmts := sqllex.SplitTokensOnSemicolon(tokens)

	droppedConcurrently := make(map[string]bool)
	var violations []Violation

	for _, stmt := range stmts {
		if len(stmt) == 0 {
			continue
		}
		if recordDroppedConcurrentIndexes(stmt, expectedSchema, droppedConcurrently) {
			continue
		}
		if v, ok := checkCreateConcurrentIndexStmt(stmt, noTx, displayPath, droppedConcurrently); ok {
			violations = append(violations, v)
		}
	}

	return violations
}

func recordDroppedConcurrentIndexes(stmt []sqllex.Token, expectedSchema string, dropped map[string]bool) bool {
	if !sqllex.IsWord(stmt, 0, "drop") || !sqllex.IsWord(stmt, 1, "index") || !sqllex.IsWord(stmt, 2, "concurrently") ||
		!sqllex.IsWord(stmt, 3, "if") || !sqllex.IsWord(stmt, 4, "exists") {
		return false
	}
	for k := 5; k < len(stmt); {
		ref, nextIdx, ok := sqllex.ReadTableRef(stmt, k)
		if !ok {
			break
		}
		if ref.Schema == "" || strings.EqualFold(ref.Schema, expectedSchema) {
			dropped[strings.ToLower(ref.Table)] = true
		}
		if nextIdx >= len(stmt) || stmt[nextIdx].Text != "," {
			break
		}
		k = nextIdx + 1
	}
	return true
}

func checkCreateConcurrentIndexStmt(
	stmt []sqllex.Token,
	noTx bool,
	displayPath string,
	droppedConcurrently map[string]bool,
) (Violation, bool) {
	k := 0
	if !sqllex.IsWord(stmt, k, "create") {
		return Violation{}, false
	}
	k++
	uniquePrefix := ""
	if sqllex.IsWord(stmt, k, "unique") {
		uniquePrefix = "UNIQUE "
		k++
	}
	if !sqllex.IsWord(stmt, k, "index") || !sqllex.IsWord(stmt, k+1, "concurrently") {
		return Violation{}, false
	}
	k += 2
	if sqllex.IsWord(stmt, k, "if") && sqllex.IsWord(stmt, k+1, "not") && sqllex.IsWord(stmt, k+2, "exists") {
		k += 3
	}
	var idxRef sqllex.TableRef
	hasName := false
	if !sqllex.IsWord(stmt, k, "on") {
		idxRef, _, hasName = sqllex.ReadTableRef(stmt, k)
	}
	idxLabel := "<unnamed>"
	if hasName {
		idxLabel = idxRef.Canonical()
	}
	if !noTx {
		return Violation{
			Check:   checkConcurrentIndexIdempotency,
			File:    displayPath,
			Message: fmt.Sprintf("CREATE %sINDEX CONCURRENTLY %q requires \"-- +goose NO TRANSACTION\"", uniquePrefix, idxLabel),
		}, true
	}
	if !hasName {
		return Violation{
			Check: checkConcurrentIndexIdempotency,
			File:  displayPath,
			Message: fmt.Sprintf(
				"CREATE %sINDEX CONCURRENTLY in \"-- +goose NO TRANSACTION\" migration must specify an explicit index name and be preceded by DROP INDEX CONCURRENTLY IF EXISTS",
				uniquePrefix,
			),
		}, true
	}
	if !droppedConcurrently[strings.ToLower(idxRef.Table)] {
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

func collectMigrationRLSState(upSQL, displayPath string, tables map[string]*tenantTableState) {
	tokens := sqllex.Tokenize(upSQL, migrationLexOpts)
	stmts := sqllex.SplitTokensOnSemicolon(tokens)

	for _, stmt := range stmts {
		for _, sub := range topLevelSubStatements(stmt) {
			if ref, bodyTokens, ok := parseCreateTableTokenSlice(sub); ok {
				tableName := ref.QualifiedKey()
				if hasTeamIDUUIDColumn(bodyTokens) && !isExemptFromTenantRLS(tableName) {
					markTenantTable(tables, tableName, displayPath)
				}
				continue
			}
			if ref, tailTokens, ok := parseAlterTableTokenSlice(sub); ok {
				tableName := ref.QualifiedKey()
				if alterTableAddsTeamIDUUID(tailTokens) && !isExemptFromTenantRLS(tableName) {
					markTenantTable(tables, tableName, displayPath)
				}
				applyAlterTableRLSFlags(tables, tableName, joinTokenTexts(tailTokens))
			}
		}
	}
}

func hasMigrationTimeoutSetting(stmts [][]sqllex.Token, param string) bool {
	for _, stmt := range stmts {
		if stmtSetsTimeout(stmt, param) {
			return true
		}
		if sqllex.IsWord(stmt, 0, "do") && doBlockSetsTimeout(stmt[1:], param) {
			return true
		}
	}
	return false
}

func doBlockSetsTimeout(tokens []sqllex.Token, param string) bool {
	for _, tok := range tokens {
		if tok.Kind != sqllex.KindDollarString && tok.Kind != sqllex.KindString {
			continue
		}
		bodyStmts := sqllex.SplitTokensOnSemicolon(sqllex.Tokenize(tok.Text, rlsRawLexOpts))
		if hasMigrationTimeoutSetting(bodyStmts, param) {
			return true
		}
	}
	return false
}

func stmtSetsTimeout(stmt []sqllex.Token, param string) bool {
	for _, sub := range topLevelSubStatements(stmt) {
		if isSetParamStmt(sub, param) || hasSetConfigCall(sub, param) {
			return true
		}
	}
	return false
}

func isSetParamStmt(stmt []sqllex.Token, param string) bool {
	if !sqllex.IsWord(stmt, 0, "set") {
		return false
	}
	k := 1
	if sqllex.IsWord(stmt, k, "local") || sqllex.IsWord(stmt, k, "session") {
		k++
	}
	if k+1 >= len(stmt) || !stmt[k].IsIdent() || !strings.EqualFold(stmt[k].Text, param) {
		return false
	}
	return stmt[k+1].Text == "=" || sqllex.IsWord(stmt, k+1, "to")
}

func hasSetConfigCall(stmt []sqllex.Token, param string) bool {
	if sqllex.IsWord(stmt, 0, "create") {
		return false
	}
	for i := range stmt {
		if !sqllex.IsWord(stmt, i, "set_config") {
			continue
		}
		if i+3 < len(stmt) &&
			stmt[i+1].Text == "(" &&
			stmt[i+2].Kind == sqllex.KindString &&
			strings.EqualFold(stmt[i+2].Text, param) &&
			stmt[i+3].Text == "," {
			return true
		}
	}
	return false
}

func hasTeamIDUUIDColumn(bodyTokens []sqllex.Token) bool {
	for _, item := range sqllex.SplitTopLevelComma(bodyTokens) {
		if len(item) >= 2 && item[0].IsIdent() && strings.EqualFold(item[0].Text, "team_id") && isUUIDTypeAt(item, 1) {
			return true
		}
	}
	return false
}

func isUUIDTypeAt(tokens []sqllex.Token, idx int) bool {
	if idx >= len(tokens) {
		return false
	}
	if tokens[idx].IsIdent() && strings.EqualFold(tokens[idx].Text, "uuid") {
		return true
	}
	return idx+2 < len(tokens) &&
		tokens[idx].IsIdent() && strings.EqualFold(tokens[idx].Text, "pg_catalog") &&
		tokens[idx+1].Text == "." &&
		tokens[idx+2].IsIdent() && strings.EqualFold(tokens[idx+2].Text, "uuid")
}

func markTenantTable(tables map[string]*tenantTableState, tableName, displayPath string) {
	st := tables[tableName]
	if st == nil {
		st = &tenantTableState{createdFile: displayPath}
		tables[tableName] = st
	}
	if st.createdFile == "" {
		st.createdFile = displayPath
	}
	st.hasTeamID = true
}

func alterTableAddsTeamIDUUID(tail []sqllex.Token) bool {
	for i := range tail {
		if !sqllex.IsWord(tail, i, "add") {
			continue
		}
		k := i + 1
		if sqllex.IsWord(tail, k, "column") {
			k++
		}
		if sqllex.IsWord(tail, k, "if") && sqllex.IsWord(tail, k+1, "not") && sqllex.IsWord(tail, k+2, "exists") {
			k += 3
		}
		if k < len(tail) && tail[k].IsIdent() && strings.EqualFold(tail[k].Text, "team_id") && isUUIDTypeAt(tail, k+1) {
			return true
		}
	}
	return false
}

func joinTokenTexts(tokens []sqllex.Token) string {
	var sb strings.Builder
	for k, tok := range tokens {
		if k > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(tok.Text)
	}
	return sb.String()
}

func applyAlterTableRLSFlags(tables map[string]*tenantTableState, tableName, tailText string) {
	hasDisable := reDisableRLS.MatchString(tailText)
	hasEnable := reEnableRLS.MatchString(tailText)
	hasNoForce := reNoForceRLS.MatchString(tailText)
	hasForce := reForceRLS.MatchString(tailText)
	if !hasDisable && !hasEnable && !hasNoForce && !hasForce {
		return
	}
	st := tables[tableName]
	if st == nil {
		st = &tenantTableState{}
		tables[tableName] = st
	}
	if hasDisable {
		st.enableRLS = false
	} else if hasEnable {
		st.enableRLS = true
	}
	if hasNoForce {
		st.forceRLS = false
	} else if hasForce {
		st.forceRLS = true
	}
}

func topLevelSubStatements(stmt []sqllex.Token) [][]sqllex.Token {
	var subs [][]sqllex.Token
	depth := 0
	for i := range stmt {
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
		if depth == 0 && isSQLStmtStart(stmt, i) {
			subs = append(subs, stmt[i:])
		}
	}
	return subs
}

func isExemptFromTenantRLS(tableName string) bool {
	base := tableName
	if _, after, ok := strings.Cut(tableName, "."); ok {
		base = after
	}
	return strings.HasPrefix(base, "sys_") ||
		strings.HasPrefix(base, "river_")
}
