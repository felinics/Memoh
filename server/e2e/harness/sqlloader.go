package harness

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	goModFileName    = "go.mod"
	sqlcPrefix       = "sqlc."
	sqlcPrefixLength = len(sqlcPrefix)
)

type sqlcSlotAllocator struct {
	used     map[int]bool
	assigned map[string]int
	next     int
}

func newSQLCSlotAllocator(used map[int]bool) *sqlcSlotAllocator {
	return &sqlcSlotAllocator{
		used:     used,
		assigned: make(map[string]int),
		next:     1,
	}
}

func (a *sqlcSlotAllocator) slotFor(name string) int {
	if slot, ok := a.assigned[name]; ok {
		return slot
	}
	for a.used[a.next] {
		a.next++
	}
	slot := a.next
	a.used[slot] = true
	a.assigned[name] = slot
	a.next++
	return slot
}

// LoadSQLQuery loads a named sqlc query block ("-- name: <queryName> :<cmd>") from relPath
// relative to the calling Go module's go.mod root, strips SQL comments and any trailing
// semicolon, converts sqlc.arg/sqlc.narg placeholders to PostgreSQL positional parameters
// ($1..$N) in first-appearance order while reusing existing slots for repeated names, and
// expands sqlc.embed(alias) to alias.*. It fails tb if the file or query cannot be loaded.
func LoadSQLQuery(tb testing.TB, relPath, queryName string) string {
	tb.Helper()

	wd, err := os.Getwd()
	if err != nil {
		tb.Fatalf("harness: resolve working directory for %s (%s): %v", queryName, relPath, err)
	}
	moduleRoot, err := findModuleRoot(wd)
	if err != nil {
		tb.Fatalf("harness: locate module root for %s (%s): %v", queryName, relPath, err)
	}
	query, err := loadSQLQueryFromDir(moduleRoot, relPath, queryName)
	if err != nil {
		tb.Fatalf("harness: load SQL query %q from %s: %v", queryName, relPath, err)
	}
	return query
}

func findModuleRoot(startDir string) (string, error) {
	dir := filepath.Clean(startDir)
	for {
		if hasGoModFile(dir) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("%s not found above %q", goModFileName, startDir)
		}
		dir = parent
	}
}

func hasGoModFile(dir string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()

	info, err := root.Stat(goModFileName)
	return err == nil && !info.IsDir()
}

func loadSQLQueryFromDir(rootDir, relPath, queryName string) (string, error) {
	if strings.TrimSpace(relPath) == "" {
		return "", errors.New("SQL query file path must not be empty")
	}
	if strings.TrimSpace(queryName) == "" {
		return "", errors.New("SQL query name must not be empty")
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", fmt.Errorf("open module root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	rawFile, err := root.ReadFile(filepath.ToSlash(relPath))
	if err != nil {
		return "", fmt.Errorf("read %q: %w", relPath, err)
	}
	queries, err := parseNamedSQLQueries(string(rawFile))
	if err != nil {
		return "", fmt.Errorf("parse %q: %w", relPath, err)
	}
	rawQuery, ok := queries[queryName]
	if !ok {
		return "", fmt.Errorf("query %q not found in %q", queryName, relPath)
	}
	converted, err := convertSQLCQuery(rawQuery)
	if err != nil {
		return "", fmt.Errorf("convert query %q in %q: %w", queryName, relPath, err)
	}
	return converted, nil
}

func parseNamedSQLQueries(content string) (map[string]string, error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	queries := make(map[string]string)
	var (
		currentName  string
		currentLines []string
	)
	flush := func() error {
		if currentName == "" {
			return nil
		}
		if _, dup := queries[currentName]; dup {
			return fmt.Errorf("duplicate query name %q", currentName)
		}
		queries[currentName] = strings.Join(currentLines, "\n")
		return nil
	}

	for _, line := range lines {
		if name, ok := parseNamedSQLHeader(line); ok {
			if err := flush(); err != nil {
				return nil, err
			}
			currentName = name
			currentLines = currentLines[:0]
			continue
		}
		if currentName != "" {
			currentLines = append(currentLines, line)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return queries, nil
}

func parseNamedSQLHeader(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	afterDash, ok := strings.CutPrefix(trimmed, "--")
	if !ok {
		return "", false
	}
	afterName, ok := strings.CutPrefix(strings.TrimSpace(afterDash), "name:")
	if !ok {
		return "", false
	}
	fields := strings.Fields(afterName)
	if len(fields) < 2 || !strings.HasPrefix(fields[1], ":") || len(fields[1]) < 2 {
		return "", false
	}
	return fields[0], true
}

func convertSQLCQuery(raw string) (string, error) {
	cleaned, usedSlots := stripSQLCommentsAndCollectSlots(raw)
	cleaned = strings.TrimSpace(cleaned)
	cleaned = strings.TrimSuffix(cleaned, ";")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return "", errors.New("empty SQL query body")
	}
	return rewriteSQLCMacros(cleaned, usedSlots)
}

func stripSQLCommentsAndCollectSlots(raw string) (string, map[int]bool) {
	var sb strings.Builder
	sb.Grow(len(raw))
	usedSlots := make(map[int]bool)

	for i := 0; i < len(raw); {
		if next, handled := consumeComment(raw, i, &sb); handled {
			i = next
			continue
		}
		if next, handled := copyQuotedLiteral(raw, i, &sb); handled {
			i = next
			continue
		}
		if raw[i] == '$' {
			if slot, next, ok := scanPositionalSlot(raw, i); ok {
				usedSlots[slot] = true
				sb.WriteString(raw[i:next])
				i = next
				continue
			}
		}
		sb.WriteByte(raw[i])
		i++
	}
	return sb.String(), usedSlots
}

func rewriteSQLCMacros(query string, usedSlots map[int]bool) (string, error) {
	var sb strings.Builder
	sb.Grow(len(query))
	alloc := newSQLCSlotAllocator(usedSlots)

	for i := 0; i < len(query); {
		if next, handled := copyQuotedLiteral(query, i, &sb); handled {
			i = next
			continue
		}
		if hasSQLCMacroStart(query, i) {
			fnName, argText, next, err := parseSQLCMacro(query, i)
			if err != nil {
				return "", err
			}
			replacement, err := expandSQLCMacro(fnName, argText, alloc)
			if err != nil {
				return "", err
			}
			sb.WriteString(replacement)
			i = next
			continue
		}
		sb.WriteByte(query[i])
		i++
	}
	return sb.String(), nil
}

func expandSQLCMacro(fnName, argText string, alloc *sqlcSlotAllocator) (string, error) {
	switch strings.ToLower(fnName) {
	case "arg", "narg":
		paramName := unquoteSQLCArg(argText)
		if paramName == "" {
			return "", fmt.Errorf("empty parameter name in sqlc.%s()", fnName)
		}
		return "$" + strconv.Itoa(alloc.slotFor(paramName)), nil
	case "embed":
		alias := strings.TrimSpace(argText)
		if alias == "" {
			return "", errors.New("empty alias in sqlc.embed()")
		}
		return alias + ".*", nil
	default:
		return "", fmt.Errorf("unsupported sqlc macro %q", fnName)
	}
}

func consumeComment(s string, i int, out *strings.Builder) (int, bool) {
	if i+1 >= len(s) {
		return i, false
	}
	if s[i] == '-' && s[i+1] == '-' {
		j := i + 2
		for j < len(s) && s[j] != '\n' {
			j++
		}
		return j, true
	}
	if s[i] == '/' && s[i+1] == '*' {
		out.WriteByte(' ')
		return skipBlockComment(s, i), true
	}
	return i, false
}

func skipBlockComment(s string, i int) int {
	n := len(s)
	j := i + 2
	for depth := 1; j < n && depth > 0; {
		if s[j] == '/' && j+1 < n && s[j+1] == '*' {
			depth++
			j += 2
			continue
		}
		if s[j] == '*' && j+1 < n && s[j+1] == '/' {
			depth--
			j += 2
			continue
		}
		j++
	}
	return j
}

func copyQuotedLiteral(s string, i int, out *strings.Builder) (int, bool) {
	if isEscapeStringStart(s, i) {
		next := skipSingleQuotedLiteral(s, i+1, true)
		out.WriteString(s[i:next])
		return next, true
	}
	if s[i] == '\'' {
		next := skipSingleQuotedLiteral(s, i, false)
		out.WriteString(s[i:next])
		return next, true
	}
	if s[i] == '"' {
		next := skipDoubleQuotedIdent(s, i)
		out.WriteString(s[i:next])
		return next, true
	}
	if s[i] == '$' {
		if next, ok := skipDollarQuotedLiteral(s, i); ok {
			out.WriteString(s[i:next])
			return next, true
		}
	}
	return i, false
}

func isEscapeStringStart(s string, i int) bool {
	if i+1 >= len(s) || (s[i] != 'E' && s[i] != 'e') || s[i+1] != '\'' {
		return false
	}
	return i == 0 || !isASCIIIdentContinue(s[i-1])
}

func skipSingleQuotedLiteral(s string, i int, escape bool) int {
	n := len(s)
	j := i + 1
	for j < n {
		if escape && s[j] == '\\' {
			j = min(j+2, n)
			continue
		}
		if s[j] == '\'' {
			j++
			if j < n && s[j] == '\'' {
				j++
				continue
			}
			break
		}
		j++
	}
	return j
}

func skipDoubleQuotedIdent(s string, i int) int {
	n := len(s)
	j := i + 1
	for j < n {
		if s[j] == '"' {
			j++
			if j < n && s[j] == '"' {
				j++
				continue
			}
			break
		}
		j++
	}
	return j
}

func skipDollarQuotedLiteral(s string, i int) (int, bool) {
	tag, ok := matchDollarQuoteTag(s[i:])
	if !ok {
		return i, false
	}
	bodyStart := i + len(tag)
	endRel := strings.Index(s[bodyStart:], tag)
	if endRel < 0 {
		return len(s), true
	}
	return bodyStart + endRel + len(tag), true
}

func matchDollarQuoteTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	if !isASCIIIdentStart(s[1]) {
		return "", false
	}
	for i := 2; i < len(s); i++ {
		if s[i] == '$' {
			return s[:i+1], true
		}
		if !isASCIIIdentContinue(s[i]) {
			return "", false
		}
	}
	return "", false
}

func scanPositionalSlot(s string, i int) (int, int, bool) {
	if i+1 >= len(s) || s[i+1] < '1' || s[i+1] > '9' {
		return 0, i, false
	}
	j := i + 2
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	slot, err := strconv.Atoi(s[i+1 : j])
	if err != nil {
		return 0, i, false
	}
	return slot, j, true
}

func hasSQLCMacroStart(s string, i int) bool {
	if i+sqlcPrefixLength >= len(s) {
		return false
	}
	if i > 0 && isASCIIIdentContinue(s[i-1]) {
		return false
	}
	return strings.EqualFold(s[i:i+sqlcPrefixLength], sqlcPrefix)
}

func parseSQLCMacro(s string, i int) (string, string, int, error) {
	fnStart := i + sqlcPrefixLength
	fnEnd := fnStart
	for fnEnd < len(s) && isASCIIIdentContinue(s[fnEnd]) {
		fnEnd++
	}
	if fnEnd == fnStart {
		return "", "", i, errors.New("missing function name after sqlc prefix")
	}
	j := skipSpaces(s, fnEnd)
	if j >= len(s) || s[j] != '(' {
		return "", "", i, fmt.Errorf("expected '(' after sqlc.%s", s[fnStart:fnEnd])
	}
	closeIdx := strings.IndexByte(s[j+1:], ')')
	if closeIdx < 0 {
		return "", "", i, fmt.Errorf("unterminated sqlc.%s(", s[fnStart:fnEnd])
	}
	argText := strings.TrimSpace(s[j+1 : j+1+closeIdx])
	return s[fnStart:fnEnd], argText, j + 1 + closeIdx + 1, nil
}

func unquoteSQLCArg(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 &&
		((trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'') ||
			(trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"')) {
		return strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	return trimmed
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func isASCIIIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isASCIIIdentContinue(c byte) bool {
	return isASCIIIdentStart(c) || (c >= '0' && c <= '9')
}
