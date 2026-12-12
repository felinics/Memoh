package main

import (
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const sqlcNameDirectivePrefix = "name:"

type sqlStatementBlock struct {
	headerComments []string
	rawSQL         string
}

func splitSQLStatementBlocks(sqlText string) []sqlStatementBlock {
	var blocks []sqlStatementBlock
	n := len(sqlText)
	for i := 0; i < n; {
		var headerComments []string
		headerComments, i = scanLeadingHeader(sqlText, i)
		if i >= n {
			break
		}
		if sqlText[i] == ';' {
			i = skipAfterSemicolon(sqlText, i)
			continue
		}
		end := scanStatementEnd(sqlText, i)
		if raw := strings.TrimSpace(sqlText[i:end]); raw != "" {
			blocks = append(blocks, sqlStatementBlock{
				headerComments: headerComments,
				rawSQL:         raw,
			})
		}
		if end < n && sqlText[end] == ';' {
			i = skipAfterSemicolon(sqlText, end)
		} else {
			i = end
		}
	}
	return blocks
}

func scanLeadingHeader(s string, i int) ([]string, int) {
	var comments []string
	n := len(s)
	sawOnLine := false
	for i < n {
		switch s[i] {
		case ' ', '\t', '\r':
			i++
		case '\n':
			if !sawOnLine && extractSQLCQueryName(comments) == "" {
				comments = nil
			}
			sawOnLine = false
			i++
		case '-':
			if i+1 < n && s[i+1] == '-' {
				end := sqllex.SkipLineComment(s, i)
				comments = append(comments, strings.TrimSpace(s[i:end]))
				sawOnLine = true
				i = end
				continue
			}
			return comments, i
		case '/':
			if i+1 < n && s[i+1] == '*' {
				i = sqllex.SkipBlockComment(s, i)
				sawOnLine = true
				continue
			}
			return comments, i
		default:
			return comments, i
		}
	}
	return comments, i
}

func skipAfterSemicolon(s string, semiIdx int) int {
	n := len(s)
	i := semiIdx + 1
	for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
		i++
	}
	if i+1 < n && s[i] == '-' && s[i+1] == '-' {
		i = sqllex.SkipLineComment(s, i)
	}
	if i < n && s[i] == '\n' {
		i++
	}
	return i
}

func scanStatementEnd(s string, i int) int {
	n := len(s)
	for i < n {
		switch s[i] {
		case ';':
			return i
		case '\'':
			i = sqllex.SkipSingleQuoted(s, i)
		case '"':
			i = sqllex.SkipDoubleQuoted(s, i)
		case '-':
			if i+1 < n && s[i+1] == '-' {
				i = sqllex.SkipLineComment(s, i)
			} else {
				i++
			}
		case '/':
			if i+1 < n && s[i+1] == '*' {
				i = sqllex.SkipBlockComment(s, i)
			} else {
				i++
			}
		case '$':
			if next, ok := sqllex.SkipDollarQuoted(s, i); ok {
				i = next
			} else {
				i++
			}
		default:
			i++
		}
	}
	return n
}

func extractSQLCQueryName(comments []string) string {
	for _, line := range comments {
		after, ok := strings.CutPrefix(strings.TrimSpace(line), "--")
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(after)
		rest, hasName := strings.CutPrefix(trimmed, sqlcNameDirectivePrefix)
		if !hasName {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) > 0 {
			return fields[0]
		}
	}
	return ""
}

func hasWhitelistDirective(comments []string, directive string) bool {
	for _, line := range comments {
		after, ok := strings.CutPrefix(strings.TrimSpace(line), "--")
		if !ok {
			continue
		}
		rest, matched := strings.CutPrefix(strings.TrimSpace(after), directive)
		if !matched || rest == "" {
			continue
		}
		if rest[0] == ':' {
			rest = rest[1:]
		} else if rest[0] != ' ' && rest[0] != '\t' {
			continue
		}
		if strings.TrimSpace(rest) != "" {
			return true
		}
	}
	return false
}
