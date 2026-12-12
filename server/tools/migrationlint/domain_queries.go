package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

var pgSetReturningFuncs = []string{
	"unnest",
	"generate_series",
	"generate_subscripts",
	"jsonb_array_elements",
	"jsonb_array_elements_text",
	"jsonb_each",
	"jsonb_each_text",
	"jsonb_object_keys",
	"jsonb_to_record",
	"jsonb_to_recordset",
	"json_array_elements",
	"json_array_elements_text",
	"json_each",
	"json_each_text",
	"regexp_split_to_table",
	"string_to_table",
}

var scalarFromFuncs = []string{
	"extract",
	"trim",
	"btrim",
	"ltrim",
	"rtrim",
	"substring",
	"overlay",
}

// LintDomains enforces Check 2 (cross-domain table boundaries), Check 3 (wildcard row serialization),
// and SQL query performance rules across domainsDir.
func LintDomains(domainsDir string, cfg Config) ([]Violation, error) {
	root, err := os.OpenRoot(domainsDir)
	if err != nil {
		return nil, fmt.Errorf("open domains root %q: %w", domainsDir, err)
	}
	defer func() { _ = root.Close() }()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("read domains dir %q: %w", domainsDir, err)
	}

	var violations []Violation
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		domainViolations, walkErr := lintDomainDir(root, domainsDir, entry.Name(), cfg)
		if walkErr != nil {
			return nil, walkErr
		}
		violations = append(violations, domainViolations...)
	}

	return violations, nil
}

func lintDomainDir(root *os.Root, domainsDir, domain string, cfg Config) ([]Violation, error) {
	var violations []Violation
	err := fs.WalkDir(root.FS(), domain, func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			if strings.HasPrefix(filepath.Base(relPath), ".") {
				return fs.SkipDir
			}
			return nil
		}
		relPath = filepath.ToSlash(relPath)
		if !strings.HasSuffix(strings.ToLower(relPath), ".sql") || !strings.Contains(relPath, "/queries/") {
			return nil
		}
		rawBytes, readErr := root.ReadFile(relPath)
		if readErr != nil {
			return readErr
		}
		displayPath := filepath.ToSlash(filepath.Join(domainsDir, relPath))
		sqlText := string(rawBytes)
		violations = append(violations, checkWildcardRowSerialization(sqlText, displayPath)...)
		if strings.HasPrefix(relPath, domain+"/internal/store/queries/") {
			violations = append(violations, checkDomainQueryPerformance(sqlText, displayPath)...)
			violations = append(violations, checkDomainQueryBoundaries(domain, sqlText, displayPath, cfg.domain(domain))...)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk domain %q: %w", domain, err)
	}
	return violations, nil
}

func checkDomainQueryBoundaries(domain, sqlText, displayPath string, policy domainPolicy) []Violation {
	tokens := sqllex.Tokenize(sqlText, queryLexOpts)
	stmts := sqllex.SplitTokensOnSemicolon(tokens)

	var violations []Violation
	for _, stmt := range stmts {
		if len(stmt) == 0 {
			continue
		}
		cteNames := collectCTENames(stmt)
		for _, ref := range extractTableRefsFromTokens(stmt, true) {
			if (ref.Schema == "" && cteNames[ref.Table]) || isPGSystemCatalogRef(ref) {
				continue
			}
			if v, ok := checkDomainQueryTableRef(domain, stmt, ref, displayPath, policy); ok {
				violations = append(violations, v)
			}
		}
	}
	return violations
}

func checkDomainQueryTableRef(
	domain string,
	stmt []sqllex.Token,
	ref sqllex.TableRef,
	displayPath string,
	policy domainPolicy,
) (Violation, bool) {
	expectedSchema := policy.Schema
	if ref.Table == tableSysEventInbox {
		expectedSchema = schemaPublic
	}
	if ref.Schema == "" {
		return Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q query must explicitly qualify %q with schema %q (e.g. %s.%s)", domain, ref.Table, expectedSchema, expectedSchema, ref.Table),
		}, true
	}
	if !strings.EqualFold(ref.Schema, expectedSchema) {
		if v, handled := checkMirrorCrossSchemaReadOnly(domain, stmt, ref, displayPath, policy); handled {
			if v != nil {
				return *v, true
			}
			return Violation{}, false
		}
		return Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q query must reference %q in schema %q", domain, ref.QualifiedKey(), expectedSchema),
		}, true
	}
	if ref.Table == tableSysEventInbox || strings.HasPrefix(ref.Table, policy.Prefix) {
		return Violation{}, false
	}
	return Violation{
		Check: "check2_cross_domain_table",
		File:  displayPath,
		Message: fmt.Sprintf(
			"domain %q query references table %q outside allowed prefix %q (or shared \"sys_event_inbox\")",
			domain, ref.Canonical(), policy.Prefix,
		),
	}, true
}

func collectCTENames(stmt []sqllex.Token) map[string]bool {
	ctes := make(map[string]bool)
	for i := range stmt {
		if !sqllex.IsWord(stmt, i, "with") || (i > 0 && stmt[i-1].Text != "(") {
			continue
		}
		j := i + 1
		if sqllex.IsWord(stmt, j, "recursive") {
			j++
		}
		for j < len(stmt) {
			cteName, nextIdx, ok := parseSingleCTEHeader(stmt, j)
			if !ok {
				break
			}
			ctes[cteName] = true
			if nextIdx < len(stmt) && stmt[nextIdx].Text == "," {
				j = nextIdx + 1
				continue
			}
			break
		}
	}
	return ctes
}

func parseSingleCTEHeader(stmt []sqllex.Token, j int) (string, int, bool) {
	if j >= len(stmt) || !stmt[j].IsIdent() {
		return "", j, false
	}
	cteName := strings.ToLower(stmt[j].Text)
	j++
	if j < len(stmt) && stmt[j].Text == "(" {
		closeIdx := sqllex.FindMatchingParen(stmt, j)
		if closeIdx < 0 {
			return "", j, false
		}
		j = closeIdx + 1
	}
	if !sqllex.IsWord(stmt, j, "as") {
		return "", j, false
	}
	j++
	if sqllex.IsWord(stmt, j, "not") {
		j++
	}
	if sqllex.IsWord(stmt, j, "materialized") {
		j++
	}
	if j >= len(stmt) || stmt[j].Text != "(" {
		return "", j, false
	}
	closeIdx := sqllex.FindMatchingParen(stmt, j)
	if closeIdx < 0 {
		return "", j, false
	}
	return cteName, closeIdx + 1, true
}

func extractTableRefsFromTokens(tokens []sqllex.Token, atStmtBoundary bool) []sqllex.TableRef {
	stmtStarts := computeStmtStarts(tokens, atStmtBoundary)
	inDeleteOrMerge := isDeleteOrMergeStmt(tokens, stmtStarts)
	var refs []sqllex.TableRef

	for i := 0; i < len(tokens); i++ {
		if tokens[i].Text == "(" {
			if nested, nextIdx, ok := extractParenTableRefs(tokens, i); ok {
				refs = append(refs, nested...)
				i = nextIdx
				continue
			}
		}
		matched, nextIdx, ok := matchClauseTableRefs(tokens, i, stmtStarts, inDeleteOrMerge)
		if ok {
			refs = append(refs, matched...)
			i = nextIdx - 1
		}
	}

	return refs
}

func computeStmtStarts(tokens []sqllex.Token, atStmtBoundary bool) map[int]bool {
	if !atStmtBoundary || len(tokens) == 0 {
		return nil
	}
	starts := make(map[int]bool, 2)
	idx := skipExplainPrefix(tokens, 0)
	if idx >= len(tokens) {
		return starts
	}
	starts[idx] = true
	if sqllex.IsWord(tokens, idx, "with") {
		if afterCTE := skipWithCTEHeaders(tokens, idx); afterCTE < len(tokens) {
			starts[afterCTE] = true
		}
	}
	return starts
}

func skipExplainPrefix(tokens []sqllex.Token, idx int) int {
	if !sqllex.IsWord(tokens, idx, "explain") {
		return idx
	}
	idx++
	if idx < len(tokens) && tokens[idx].Text == "(" {
		if closeIdx := sqllex.FindMatchingParen(tokens, idx); closeIdx > idx {
			idx = closeIdx + 1
		}
	}
	for idx < len(tokens) && (sqllex.IsWord(tokens, idx, "analyze") || sqllex.IsWord(tokens, idx, "verbose")) {
		idx++
	}
	return idx
}

func skipWithCTEHeaders(tokens []sqllex.Token, withIdx int) int {
	j := withIdx + 1
	if sqllex.IsWord(tokens, j, "recursive") {
		j++
	}
	for j < len(tokens) {
		_, nextIdx, ok := parseSingleCTEHeader(tokens, j)
		if !ok {
			return j
		}
		j = nextIdx
		if j < len(tokens) && tokens[j].Text == "," {
			j++
			continue
		}
		break
	}
	return j
}

func isDeleteOrMergeStmt(tokens []sqllex.Token, stmtStarts map[int]bool) bool {
	for idx := range stmtStarts {
		if sqllex.IsWord(tokens, idx, "delete") || sqllex.IsWord(tokens, idx, "merge") {
			return true
		}
	}
	return false
}

func extractParenTableRefs(tokens []sqllex.Token, openIdx int) ([]sqllex.TableRef, int, bool) {
	closeIdx := sqllex.FindMatchingParen(tokens, openIdx)
	if closeIdx <= openIdx {
		return nil, openIdx, false
	}
	prevFunc := ""
	if openIdx > 0 && tokens[openIdx-1].IsIdent() {
		prevFunc = strings.ToLower(tokens[openIdx-1].Text)
	}
	if slices.Contains(scalarFromFuncs, prevFunc) {
		return nil, closeIdx, true
	}
	return extractTableRefsFromTokens(tokens[openIdx+1:closeIdx], true), closeIdx, true
}

func matchClauseTableRefs(tokens []sqllex.Token, i int, stmtStarts map[int]bool, inDeleteOrMerge bool) ([]sqllex.TableRef, int, bool) {
	if tokens[i].Kind != sqllex.KindWord {
		return nil, i, false
	}
	switch strings.ToLower(tokens[i].Text) {
	case "from":
		if i > 0 && sqllex.IsWord(tokens, i-1, "distinct") {
			return nil, i, false
		}
		refs, nextIdx := extractFromClause(tokens, i+1, inDeleteOrMerge)
		return refs, nextIdx, true
	case sqlKwUsing:
		if !inDeleteOrMerge {
			return nil, i, false
		}
		refs, nextIdx := extractFromClause(tokens, i+1, false)
		return refs, nextIdx, true
	case "join":
		refs, nextIdx := parseFromItem(tokens, i+1)
		return refs, nextIdx, len(refs) > 0
	case sqlKwInto:
		if i > 0 && (sqllex.IsWord(tokens, i-1, "insert") || sqllex.IsWord(tokens, i-1, "merge")) {
			if ref, nextIdx, ok := sqllex.ReadTableRef(tokens, i+1); ok {
				return []sqllex.TableRef{ref}, nextIdx, true
			}
		}
	case sqlKwUpdate:
		return matchUpdateTarget(tokens, i, stmtStarts)
	case sqlKwTruncate, sqlKwLock:
		return matchTableListStatement(tokens, i, stmtStarts)
	}
	return nil, i, false
}

func matchUpdateTarget(tokens []sqllex.Token, i int, stmtStarts map[int]bool) ([]sqllex.TableRef, int, bool) {
	if !stmtStarts[i] {
		return nil, i, false
	}
	j := i + 1
	if sqllex.IsWord(tokens, j, "only") {
		j++
	}
	ref, nextIdx, ok := sqllex.ReadTableRef(tokens, j)
	if !ok || !hasTopLevelWord(tokens[nextIdx:], "set") {
		return nil, i, false
	}
	return []sqllex.TableRef{ref}, nextIdx, true
}

func matchTableListStatement(tokens []sqllex.Token, i int, stmtStarts map[int]bool) ([]sqllex.TableRef, int, bool) {
	if !stmtStarts[i] {
		return nil, i, false
	}
	k := i + 1
	if sqllex.IsWord(tokens, k, "table") {
		k++
	}
	var refs []sqllex.TableRef
	for k < len(tokens) {
		if sqllex.IsWord(tokens, k, "only") {
			k++
		}
		ref, nextIdx, ok := sqllex.ReadTableRef(tokens, k)
		if !ok {
			break
		}
		refs = append(refs, ref)
		k = nextIdx
		if k < len(tokens) && tokens[k].Text == "*" {
			k++
		}
		if k >= len(tokens) || tokens[k].Text != "," {
			break
		}
		k++
	}
	return refs, k, len(refs) > 0
}

func extractFromClause(tokens []sqllex.Token, idx int, stopAtUsing bool) ([]sqllex.TableRef, int) {
	refs, idx := parseFromItem(tokens, idx)
	for idx < len(tokens) {
		if isFromClauseTerminator(tokens, idx, stopAtUsing) {
			break
		}
		switch {
		case tokens[idx].Text == ",":
			var more []sqllex.TableRef
			more, idx = parseFromItem(tokens, idx+1)
			refs = append(refs, more...)
		case sqllex.IsWord(tokens, idx, "join"):
			var more []sqllex.TableRef
			more, idx = parseFromItem(tokens, idx+1)
			refs = append(refs, more...)
		case tokens[idx].Text == "(":
			if nested, closeIdx, ok := extractParenTableRefs(tokens, idx); ok {
				refs = append(refs, nested...)
				idx = closeIdx + 1
			} else {
				idx++
			}
		default:
			idx++
		}
	}
	return refs, idx
}

func isFromClauseTerminator(tokens []sqllex.Token, idx int, stopAtUsing bool) bool {
	tok := tokens[idx]
	if tok.Kind != sqllex.KindWord {
		return false
	}
	switch strings.ToLower(tok.Text) {
	case "where", "group", "having", "window", "order", "limit", "offset",
		"fetch", "for", "union", "intersect", "except", "returning",
		"set", "values", sqlKwInto, "when":
		return true
	case sqlKwUsing:
		return stopAtUsing || idx+1 >= len(tokens) || tokens[idx+1].Text != "("
	default:
		return false
	}
}

func parseFromItem(tokens []sqllex.Token, idx int) ([]sqllex.TableRef, int) {
	for idx < len(tokens) && (sqllex.IsWord(tokens, idx, "only") || sqllex.IsWord(tokens, idx, "lateral")) {
		idx++
	}
	if idx >= len(tokens) {
		return nil, idx
	}
	if tokens[idx].Text == "(" {
		if nested, closeIdx, ok := extractParenTableRefs(tokens, idx); ok {
			return nested, closeIdx + 1
		}
		return nil, idx + 1
	}
	ref, nextIdx, ok := sqllex.ReadTableRef(tokens, idx)
	if !ok {
		return nil, idx
	}
	if nextIdx < len(tokens) && tokens[nextIdx].Text == "(" {
		argRefs, closeIdx, parenOK := extractParenTableRefs(tokens, nextIdx)
		endIdx := nextIdx
		if parenOK {
			endIdx = closeIdx + 1
		}
		if ref.Schema == "" && slices.Contains(pgSetReturningFuncs, ref.Table) {
			return argRefs, endIdx
		}
		return append([]sqllex.TableRef{ref}, argRefs...), endIdx
	}
	return []sqllex.TableRef{ref}, nextIdx
}

// checkMirrorCrossSchemaReadOnly implements fail-closed cross-schema mirror reads:
// a non-public domain may only read public tables explicitly listed in policy.MirrorReadTables,
// and every such query must be a pure read-only SELECT without writes, data-modifying CTEs,
// row locks, or wildcard projections.
func checkMirrorCrossSchemaReadOnly(
	domain string,
	stmt []sqllex.Token,
	ref sqllex.TableRef,
	displayPath string,
	policy domainPolicy,
) (*Violation, bool) {
	if policy.Schema == schemaPublic ||
		!strings.EqualFold(ref.Schema, schemaPublic) ||
		!slices.Contains(policy.MirrorReadTables, strings.ToLower(ref.Table)) {
		return nil, false
	}
	if !isPureReadOnlySelectStmt(stmt) {
		return &Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q mirror reference to %q must be a pure read-only SELECT without DML or data-modifying CTEs", domain, ref.Canonical()),
		}, true
	}
	if hasRowLockClause(stmt) {
		return &Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q mirror read of %q must not use row locks (FOR UPDATE / FOR SHARE)", domain, ref.Canonical()),
		}, true
	}
	if hasWildcardSelectProjection(stmt) {
		return &Violation{
			Check:   checkSchemaIsolation,
			File:    displayPath,
			Message: fmt.Sprintf("domain %q mirror read of %q must use explicit column projection (no SELECT * or alias.*)", domain, ref.Canonical()),
		}, true
	}
	return nil, true
}

func isPureReadOnlySelectStmt(stmt []sqllex.Token) bool {
	starts := computeStmtStarts(stmt, true)
	hasSelectOrValues := false
	for idx := range starts {
		if sqllex.IsWord(stmt, idx, "select") || sqllex.IsWord(stmt, idx, "values") {
			hasSelectOrValues = true
		}
		if isDMLStartKeyword(stmt, idx) {
			return false
		}
	}
	if !hasSelectOrValues {
		return false
	}
	for i := range stmt {
		if (i == 0 || stmt[i-1].Text == "(") && isDMLStartKeyword(stmt, i) {
			return false
		}
	}
	return true
}

func isDMLStartKeyword(stmt []sqllex.Token, idx int) bool {
	if idx < 0 || idx >= len(stmt) || stmt[idx].Kind != sqllex.KindWord {
		return false
	}
	switch strings.ToLower(stmt[idx].Text) {
	case "insert", sqlKwUpdate, "delete", "merge", sqlKwTruncate, sqlKwLock:
		return true
	default:
		return false
	}
}

func hasRowLockClause(stmt []sqllex.Token) bool {
	for i := range stmt {
		if !sqllex.IsWord(stmt, i, "for") {
			continue
		}
		if sqllex.IsWord(stmt, i+1, sqlKwUpdate) || sqllex.IsWord(stmt, i+1, "share") {
			return true
		}
		if sqllex.IsWord(stmt, i+1, "key") && sqllex.IsWord(stmt, i+2, "share") {
			return true
		}
		if sqllex.IsWord(stmt, i+1, "no") && sqllex.IsWord(stmt, i+2, "key") && sqllex.IsWord(stmt, i+3, sqlKwUpdate) {
			return true
		}
	}
	return false
}

func hasWildcardSelectProjection(stmt []sqllex.Token) bool {
	for i := range stmt {
		if isSqlcEmbedCall(stmt, i) || isWildcardStarProjection(stmt, i) {
			return true
		}
	}
	return false
}

func isSqlcEmbedCall(stmt []sqllex.Token, i int) bool {
	return sqllex.IsWord(stmt, i, "sqlc") && i+2 < len(stmt) && stmt[i+1].Text == "." && sqllex.IsWord(stmt, i+2, "embed")
}

func isWildcardStarProjection(stmt []sqllex.Token, i int) bool {
	if i == 0 || stmt[i].Text != "*" {
		return false
	}
	prev := stmt[i-1].Text
	if prev == "." || prev == "," {
		return true
	}
	if sqllex.IsWord(stmt, i-1, "select") || sqllex.IsWord(stmt, i-1, "distinct") {
		return true
	}
	if sqllex.IsWord(stmt, i-1, "all") && i >= 2 && sqllex.IsWord(stmt, i-2, "select") {
		return true
	}
	return prev == ")" && isDistinctOnCloseParen(stmt, i-1)
}

func isDistinctOnCloseParen(stmt []sqllex.Token, closeIdx int) bool {
	depth := 0
	for j := closeIdx; j >= 0; j-- {
		switch stmt[j].Text {
		case ")":
			depth++
		case "(":
			depth--
			if depth == 0 {
				return j >= 2 && sqllex.IsWord(stmt, j-1, "on") && sqllex.IsWord(stmt, j-2, "distinct")
			}
		}
	}
	return false
}
