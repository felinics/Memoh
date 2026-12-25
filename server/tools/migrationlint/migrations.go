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

var reMigrationFileFormat = regexp.MustCompile(`^(\d{14})_[a-z0-9_]+\.sql$`)

type tenantTableState struct {
	createdFile string
	hasTenantID bool
	enableRLS   bool
	forceRLS    bool
}

type parsedMigrationStmt struct {
	node          *pg_query.Node
	comments      []string
	inFunction    bool
	inDoBlock     bool
	dynamic       bool
	enclosingFunc *pg_query.CreateFunctionStmt
}

type peerMigrationCatalog struct {
	versions           map[string]string
	indexNames         map[string]bool
	sensitiveTableCols map[string]map[string]bool
}

// LintMigrations enforces Check 1 (timeouts, tenant FORCE RLS, immutable audit grants), Check 3, Check 4 (cross-domain FK ban),
// schema isolation, concurrent index idempotency, kernel ownership, and RLS InitPlan enforcement on migrationsDir.
func LintMigrations(migrationsDir string, cfg Config) ([]Violation, error) {
	peerCatalog, err := collectPeerMigrationCatalog(cfg.PeerMigrationDirs)
	if err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("open migrations root %q: %w", migrationsDir, err)
	}
	defer func() { _ = root.Close() }()

	relFiles, err := collectMigrationSQLFiles(root, migrationsDir)
	if err != nil {
		return nil, err
	}

	ownedPublicIndexesByGroup, err := collectOwnedExtensionPublicIndexes(root, migrationsDir, relFiles, cfg, peerCatalog)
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
			peerCatalog,
			ownedPublicIndexesByGroup[group],
			rlsByGroup[group],
		)
		if lintErr != nil {
			return nil, lintErr
		}
		violations = append(violations, fileViolations...)
	}

	return append(violations, verifyTenantForceRLS(groupOrder, rlsByGroup)...), nil
}

func collectOwnedExtensionPublicIndexes(
	root *os.Root,
	migrationsDir string,
	relFiles []string,
	cfg Config,
	peerCatalog peerMigrationCatalog,
) (map[string]map[string]bool, error) {
	byGroup := make(map[string]map[string]bool)
	for _, relPath := range relFiles {
		group := filepath.ToSlash(filepath.Dir(relPath))
		expectedSchema := cfg.migrationSchema(group)
		if expectedSchema == schemaPublic {
			continue
		}
		rawBytes, err := root.ReadFile(relPath)
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", filepath.ToSlash(filepath.Join(migrationsDir, relPath)), err)
		}
		recordOwnedExtensionPublicIndexes(string(rawBytes), group, expectedSchema, peerCatalog, byGroup)
	}
	return byGroup, nil
}

func recordOwnedExtensionPublicIndexes(
	content, group, expectedSchema string,
	peerCatalog peerMigrationCatalog,
	byGroup map[string]map[string]bool,
) {
	upSection, hasUp := sqllex.ExtractGooseUpSection(content)
	if !hasUp {
		return
	}
	tree, err := parsePGSQL(upSection)
	if err != nil {
		return
	}
	for _, raw := range tree.GetStmts() {
		idx := raw.GetStmt().GetIndexStmt()
		if !isOwnedExtensionPublicIndexDef(idx, expectedSchema, peerCatalog) {
			continue
		}
		if byGroup[group] == nil {
			byGroup[group] = make(map[string]bool)
		}
		byGroup[group][strings.ToLower(idx.GetIdxname())] = true
	}
}

func isOwnedExtensionPublicIndexDef(idx *pg_query.IndexStmt, expectedSchema string, peerCatalog peerMigrationCatalog) bool {
	if idx == nil || idx.GetUnique() || idx.GetIdxname() == "" || idx.GetRelation() == nil {
		return false
	}
	idxName := strings.ToLower(idx.GetIdxname())
	if !isExtensionOwnedPublicIndexName(idxName, expectedSchema) || peerCatalog.indexNames[idxName] {
		return false
	}
	return isAllowedExtensionPublicTable(rangeVarRef(idx.GetRelation()), expectedSchema)
}

func collectPeerMigrationCatalog(peerDirs []string) (peerMigrationCatalog, error) {
	catalog := peerMigrationCatalog{
		versions:           make(map[string]string),
		indexNames:         make(map[string]bool),
		sensitiveTableCols: make(map[string]map[string]bool),
	}
	for _, dir := range peerDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if err := collectPeerDirCatalog(dir, &catalog); err != nil {
			return peerMigrationCatalog{}, err
		}
	}
	return catalog, nil
}

func collectPeerDirCatalog(dir string, catalog *peerMigrationCatalog) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open peer migrations root %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	relFiles, err := collectMigrationSQLFiles(root, dir)
	if err != nil {
		return err
	}
	for _, relPath := range relFiles {
		if matches := reMigrationFileFormat.FindStringSubmatch(filepath.Base(relPath)); matches != nil {
			if _, exists := catalog.versions[matches[1]]; !exists {
				catalog.versions[matches[1]] = filepath.ToSlash(filepath.Join(dir, relPath))
			}
		}
		rawBytes, readErr := root.ReadFile(relPath)
		if readErr != nil {
			return fmt.Errorf("read peer migration %q: %w", filepath.ToSlash(filepath.Join(dir, relPath)), readErr)
		}
		indexPeerMigrationSQL(string(rawBytes), catalog)
	}
	return nil
}

func indexPeerMigrationSQL(content string, catalog *peerMigrationCatalog) {
	upSection, hasUp := sqllex.ExtractGooseUpSection(content)
	if !hasUp {
		return
	}
	tree, err := parsePGSQL(upSection)
	if err != nil {
		return
	}
	for _, raw := range tree.GetStmts() {
		stmt := raw.GetStmt()
		if stmt == nil {
			continue
		}
		indexPeerMigrationNode(stmt, catalog)
	}
}

func indexPeerMigrationNode(stmt *pg_query.Node, catalog *peerMigrationCatalog) {
	if idx := stmt.GetIndexStmt(); idx != nil && idx.GetIdxname() != "" {
		catalog.indexNames[strings.ToLower(idx.GetIdxname())] = true
		return
	}
	if cs := stmt.GetCreateStmt(); cs != nil && cs.GetRelation() != nil {
		ref := rangeVarRef(cs.GetRelation())
		recordPeerTableColumnsAndConstraints(ref.Table, cs.GetTableElts(), catalog)
		return
	}
	if ats := stmt.GetAlterTableStmt(); ats != nil && ats.GetRelation() != nil {
		ref := rangeVarRef(ats.GetRelation())
		recordPeerAlterTableColsAndConstraints(ref.Table, ats.GetCmds(), catalog)
	}
}

func recordPeerTableColumnsAndConstraints(table string, elts []*pg_query.Node, catalog *peerMigrationCatalog) {
	for _, elt := range elts {
		if col := elt.GetColumnDef(); col != nil {
			recordPeerSensitiveColumn(table, col.GetColname(), catalog)
			for _, conNode := range col.GetConstraints() {
				recordPeerConstraintIndex(conNode.GetConstraint(), catalog)
			}
		}
		recordPeerConstraintIndex(elt.GetConstraint(), catalog)
	}
}

func recordPeerAlterTableColsAndConstraints(table string, cmds []*pg_query.Node, catalog *peerMigrationCatalog) {
	for _, cmdNode := range cmds {
		cmd := cmdNode.GetAlterTableCmd()
		if cmd == nil {
			continue
		}
		if col := cmd.GetDef().GetColumnDef(); col != nil {
			recordPeerSensitiveColumn(table, col.GetColname(), catalog)
		}
		recordPeerConstraintIndex(cmd.GetDef().GetConstraint(), catalog)
	}
}

func recordPeerSensitiveColumn(table, col string, catalog *peerMigrationCatalog) {
	if !isSensitiveColumnName(col) {
		return
	}
	tbl := strings.ToLower(table)
	if catalog.sensitiveTableCols[tbl] == nil {
		catalog.sensitiveTableCols[tbl] = make(map[string]bool)
	}
	catalog.sensitiveTableCols[tbl][strings.ToLower(col)] = true
}

func recordPeerConstraintIndex(con *pg_query.Constraint, catalog *peerMigrationCatalog) {
	if con == nil || con.GetConname() == "" {
		return
	}
	if con.GetContype() == pg_query.ConstrType_CONSTR_UNIQUE || con.GetContype() == pg_query.ConstrType_CONSTR_PRIMARY {
		catalog.indexNames[strings.ToLower(con.GetConname())] = true
	}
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
	peerCatalog peerMigrationCatalog,
	ownedPublicIndexes map[string]bool,
	rlsTables map[string]*tenantTableState,
) ([]Violation, error) {
	rawBytes, readErr := root.ReadFile(relPath)
	if readErr != nil {
		return nil, fmt.Errorf("read migration %q: %w", relPath, readErr)
	}
	displayPath := filepath.ToSlash(filepath.Join(migrationsDir, relPath))
	content := string(rawBytes)
	baseName := filepath.Base(relPath)

	violations := validateMigrationFilename(baseName, displayPath, group, refNow, seenVersions, peerCatalog.versions)
	expectedSchema := cfg.migrationSchema(group)

	upStmts, upViolations := lintMigrationUpSection(content, displayPath, expectedSchema, cfg, ownedPublicIndexes, peerCatalog, rlsTables)
	violations = append(violations, upViolations...)

	downStmts, downViolations := lintMigrationDownSection(content, displayPath, expectedSchema, cfg, ownedPublicIndexes, peerCatalog)
	violations = append(violations, downViolations...)

	allStmts := make([]parsedMigrationStmt, 0, len(upStmts)+len(downStmts))
	allStmts = append(allStmts, upStmts...)
	allStmts = append(allStmts, downStmts...)

	violations = append(violations, checkAuditGrantsAST(allStmts, displayPath)...)
	for _, s := range allStmts {
		violations = append(violations, checkWildcardRowSerializationAST(s.node, displayPath)...)
	}
	violations = append(violations, checkKernelTableOwnershipAST(allStmts, baseName, displayPath)...)
	violations = append(violations, checkSearchPathMutationAST(upStmts, displayPath, expectedSchema)...)
	violations = append(violations, checkSearchPathMutationAST(downStmts, displayPath, expectedSchema)...)
	pubCtx := collectPublicMigrationContextAST(upStmts, downStmts, expectedSchema, cfg)
	violations = append(violations, checkCrossDomainSQLReferencesAST(upStmts, baseName, displayPath, expectedSchema, cfg, peerCatalog, pubCtx)...)
	violations = append(violations, checkCrossDomainSQLReferencesAST(downStmts, baseName, displayPath, expectedSchema, cfg, peerCatalog, pubCtx)...)
	return violations, nil
}

func validateMigrationFilename(
	baseName, displayPath, group string,
	refNow time.Time,
	seenVersions, peerVersions map[string]string,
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
	if peer, dup := peerVersions[version]; dup {
		violations = append(violations, Violation{
			Check:   checkMigrationFilename,
			File:    displayPath,
			Message: fmt.Sprintf("migration timestamp prefix %q collides with peer migration %q", version, peer),
		})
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
	cfg Config,
	ownedPublicIndexes map[string]bool,
	peerCatalog peerMigrationCatalog,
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
	violations = append(violations, checkMigrationSchemaIsolationAST(expanded, displayPath, expectedSchema, ownedPublicIndexes, peerCatalog)...)
	violations = append(violations, checkCrossDomainForeignKeysAST(expanded, displayPath, cfg)...)
	violations = append(violations, checkConcurrentIndexRulesAST(content, topStmts, displayPath, expectedSchema)...)
	violations = append(violations, checkMigrationRLSInitPlanAST(expanded, displayPath)...)
	return expanded, violations
}

func lintMigrationDownSection(
	content, displayPath, expectedSchema string,
	cfg Config,
	ownedPublicIndexes map[string]bool,
	peerCatalog peerMigrationCatalog,
) ([]parsedMigrationStmt, []Violation) {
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
	violations = append(violations, checkMigrationSectionTimeouts(expanded, displayPath, "-- +goose Down", noTx)...)
	violations = append(violations, checkMigrationSchemaIsolationAST(expanded, displayPath, expectedSchema, ownedPublicIndexes, peerCatalog)...)
	violations = append(violations, checkCrossDomainForeignKeysAST(expanded, displayPath, cfg)...)
	return expanded, violations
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
		return parseExtractedPLpgSQL(extracted, false, true, displayPath)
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
		stmts, viols := parseExtractedPLpgSQL(extracted, true, false, displayPath)
		for i := range stmts {
			if stmts[i].enclosingFunc == nil {
				stmts[i].enclosingFunc = fnStmt
			}
		}
		return stmts, viols
	}
	return nil, nil
}

func parseExtractedPLpgSQL(extracted []plpgsqlExtractedStmt, inFunction, inDoBlock bool, displayPath string) ([]parsedMigrationStmt, []Violation) {
	var out []parsedMigrationStmt
	var parseViols []Violation
	for _, item := range extracted {
		if item.unexpanded {
			parseViols = append(parseViols, Violation{
				Check:   checkSchemaIsolation,
				File:    displayPath,
				Message: fmt.Sprintf("dynamic EXECUTE expression %q could not be statically expanded for verification", item.sql),
			})
			continue
		}
		tree, err := parsePGSQL(item.sql)
		if err != nil {
			if item.dynamic {
				parseViols = append(parseViols, Violation{
					Check:   checkSQLSyntax,
					File:    displayPath,
					Message: fmt.Sprintf("expanded dynamic SQL %q failed PostgreSQL 18 parser verification: %v", item.sql, err),
				})
			}
			continue
		}
		stmts, nestedViols := collectParsedPLpgSQLStmts(item, tree, inFunction, inDoBlock, displayPath)
		out = append(out, stmts...)
		parseViols = append(parseViols, nestedViols...)
	}
	return out, parseViols
}

func collectParsedPLpgSQLStmts(
	item plpgsqlExtractedStmt,
	tree *pg_query.ParseResult,
	inFunction, inDoBlock bool,
	displayPath string,
) ([]parsedMigrationStmt, []Violation) {
	var out []parsedMigrationStmt
	var parseViols []Violation
	for _, raw := range tree.GetStmts() {
		n := raw.GetStmt()
		if n == nil {
			continue
		}
		out = append(out, parsedMigrationStmt{
			node:       n,
			comments:   item.comments,
			inFunction: inFunction,
			inDoBlock:  inDoBlock,
			dynamic:    item.dynamic,
		})
		if !item.exprOnly {
			nested, nestedViols := expandNestedMigrationStmt(sliceRawStmtSQL(item.sql, raw), n, item.comments, displayPath)
			for i := range nested {
				nested[i].inFunction = nested[i].inFunction || inFunction
				nested[i].inDoBlock = nested[i].inDoBlock || inDoBlock
			}
			out = append(out, nested...)
			parseViols = append(parseViols, nestedViols...)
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
			if !st.hasTenantID {
				continue
			}
			if !st.enableRLS || !st.forceRLS {
				violations = append(violations, Violation{
					Check: "check1_tenant_force_rls",
					File:  st.createdFile,
					Message: fmt.Sprintf(
						"tenant table %q (with tenant_id UUID) must have both ENABLE ROW LEVEL SECURITY and FORCE ROW LEVEL SECURITY (enable=%v, force=%v)",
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
