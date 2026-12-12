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

	pg_query "github.com/pganalyze/pg_query_go/v18"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

var (
	reMigrationFileFormat             = regexp.MustCompile(`^(\d{14})_[a-z0-9_]+\.sql$`)
	forbiddenCloudCrossDomainPrefixes = []string{"iam_", "notif_", "wh_"}
)

type tenantTableState struct {
	createdFile string
	hasTeamID   bool
	enableRLS   bool
	forceRLS    bool
}

type parsedMigrationStmt struct {
	node       *pg_query.Node
	comments   []string
	inFunction bool
	dynamic    bool
}

// LintMigrations enforces Check 1 (timeouts, tenant FORCE RLS, immutable audit grants), Check 3, Check 4 (cross-domain FK ban),
// schema isolation, concurrent index idempotency, kernel ownership, and RLS InitPlan enforcement on migrationsDir.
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

	upStmts, upViolations := lintMigrationUpSection(content, displayPath, expectedSchema, rlsTables)
	violations = append(violations, upViolations...)

	downStmts, downViolations := lintMigrationDownSection(content, displayPath)
	violations = append(violations, downViolations...)

	allStmts := make([]parsedMigrationStmt, 0, len(upStmts)+len(downStmts))
	allStmts = append(allStmts, upStmts...)
	allStmts = append(allStmts, downStmts...)

	violations = append(violations, checkAuditGrantsAST(allStmts, displayPath)...)
	for _, s := range allStmts {
		violations = append(violations, checkWildcardRowSerializationAST(s.node, displayPath)...)
	}
	violations = append(violations, checkKernelTableOwnershipAST(allStmts, baseName, displayPath)...)
	violations = append(violations, checkCrossDomainSQLReferencesAST(allStmts, displayPath, expectedSchema, cfg)...)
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
) ([]parsedMigrationStmt, []Violation) {
	upSection, hasUp := sqllex.ExtractGooseUpSection(content)
	if !hasUp {
		return nil, []Violation{{
			Check:   checkMigrationTimeouts,
			File:    displayPath,
			Message: `missing "-- +goose Up" section`,
		}}
	}
	topStmts, expanded, parseViols := parseMigrationSection(upSection, displayPath)
	if len(parseViols) > 0 && len(topStmts) == 0 {
		return nil, parseViols
	}
	noTx := hasGooseNoTransaction(content)
	violations := append([]Violation(nil), parseViols...)
	violations = append(violations, checkMigrationSectionTimeouts(expanded, displayPath, "-- +goose Up", noTx)...)
	collectMigrationRLSStateAST(expanded, displayPath, rlsTables)
	violations = append(violations, checkMigrationSchemaIsolationAST(expanded, displayPath, expectedSchema)...)
	violations = append(violations, checkCrossDomainForeignKeysAST(expanded, displayPath)...)
	violations = append(violations, checkConcurrentIndexRulesAST(content, topStmts, displayPath, expectedSchema)...)
	violations = append(violations, checkMigrationRLSInitPlanAST(expanded, displayPath)...)
	return expanded, violations
}

func lintMigrationDownSection(content, displayPath string) ([]parsedMigrationStmt, []Violation) {
	downSection, hasDown := sqllex.ExtractGooseDownSection(content)
	if !hasDown {
		return nil, nil
	}
	topStmts, expanded, parseViols := parseMigrationSection(downSection, displayPath)
	if len(parseViols) > 0 && len(topStmts) == 0 {
		return nil, parseViols
	}
	if len(topStmts) == 0 {
		return nil, nil
	}
	noTx := hasGooseNoTransaction(content)
	violations := append([]Violation(nil), parseViols...)
	return expanded, append(violations, checkMigrationSectionTimeouts(expanded, displayPath, "-- +goose Down", noTx)...)
}

func parseMigrationSection(sqlSection, displayPath string) ([]parsedMigrationStmt, []parsedMigrationStmt, []Violation) {
	tree, err := parsePGSQL(sqlSection)
	if err != nil {
		return nil, nil, []Violation{{
			Check:   checkSQLSyntax,
			File:    displayPath,
			Message: fmt.Sprintf("PostgreSQL 18 parser rejected SQL: %v", err),
		}}
	}
	rawStmts := tree.GetStmts()
	topStmts := make([]parsedMigrationStmt, 0, len(rawStmts))
	expanded := make([]parsedMigrationStmt, 0, len(rawStmts))
	var parseViols []Violation
	for _, raw := range rawStmts {
		node := raw.GetStmt()
		if node == nil {
			continue
		}
		comments := extractLeadingComments(sqlSection, raw.GetStmtLocation())
		stmtSQL := sliceRawStmtSQL(sqlSection, raw)
		entry := parsedMigrationStmt{node: node, comments: comments}
		topStmts = append(topStmts, entry)
		expanded = append(expanded, entry)
		nested, nestedViols := expandNestedMigrationStmt(stmtSQL, node, comments, displayPath)
		expanded = append(expanded, nested...)
		parseViols = append(parseViols, nestedViols...)
	}
	return topStmts, expanded, parseViols
}

func sliceRawStmtSQL(src string, raw *pg_query.RawStmt) string {
	start := int(raw.GetStmtLocation())
	length := int(raw.GetStmtLen())
	if start < 0 || start >= len(src) {
		return ""
	}
	if length <= 0 || start+length > len(src) {
		return src[start:]
	}
	return src[start : start+length]
}

func expandNestedMigrationStmt(origSQL string, node *pg_query.Node, comments []string, displayPath string) ([]parsedMigrationStmt, []Violation) {
	if doStmt := node.GetDoStmt(); doStmt != nil {
		extracted, err := extractDoBlockStmts(doStmt, comments)
		if err != nil {
			return nil, []Violation{{
				Check:   checkSQLSyntax,
				File:    displayPath,
				Message: fmt.Sprintf("PostgreSQL 18 PL/pgSQL parser rejected DO block: %v", err),
			}}
		}
		return parseExtractedPLpgSQL(extracted, false, displayPath)
	}
	if fnStmt := node.GetCreateFunctionStmt(); fnStmt != nil {
		extracted, ok, err := extractFunctionBodyStmts(origSQL, fnStmt, comments)
		if err != nil {
			return nil, []Violation{{
				Check:   checkSQLSyntax,
				File:    displayPath,
				Message: fmt.Sprintf("PostgreSQL 18 PL/pgSQL parser rejected function body: %v", err),
			}}
		}
		if !ok {
			return nil, nil
		}
		return parseExtractedPLpgSQL(extracted, true, displayPath)
	}
	return nil, nil
}

func parseExtractedPLpgSQL(extracted []plpgsqlExtractedStmt, inFunction bool, displayPath string) ([]parsedMigrationStmt, []Violation) {
	var out []parsedMigrationStmt
	var parseViols []Violation
	for _, item := range extracted {
		tree, err := parsePGSQL(item.sql)
		if err != nil {
			continue
		}
		for _, raw := range tree.GetStmts() {
			n := raw.GetStmt()
			if n == nil {
				continue
			}
			out = append(out, parsedMigrationStmt{
				node:       n,
				comments:   item.comments,
				inFunction: inFunction,
				dynamic:    item.dynamic,
			})
			if !item.exprOnly {
				nested, nestedViols := expandNestedMigrationStmt(sliceRawStmtSQL(item.sql, raw), n, item.comments, displayPath)
				out = append(out, nested...)
				parseViols = append(parseViols, nestedViols...)
			}
		}
	}
	return out, parseViols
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

func isExemptFromTenantRLS(tableName string) bool {
	base := tableName
	if _, after, ok := strings.Cut(tableName, "."); ok {
		base = after
	}
	return strings.HasPrefix(base, "sys_") ||
		strings.HasPrefix(base, "river_")
}
