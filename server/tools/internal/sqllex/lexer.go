// Package sqllex implements a shared PostgreSQL SQL lexer and token utilities for internal schema and migration tools.
package sqllex

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultSchema is PostgreSQL's default unqualified schema name.
	DefaultSchema = "public"
)

const (
	// KindWord represents an unquoted SQL keyword or identifier.
	KindWord TokenKind = iota
	// KindQuotedIdent represents a double-quoted SQL identifier.
	KindQuotedIdent
	// KindString represents a single-quoted string literal (or opaque dollar-quoted literal).
	KindString
	// KindDollarString represents a dollar-quoted string literal with its body text preserved.
	KindDollarString
	// KindNumber represents a numeric literal.
	KindNumber
	// KindPunct represents punctuation, operators, or positional parameters.
	KindPunct
)

const (
	// DollarQuoteToken emits dollar-quoted blocks as KindDollarString tokens containing their raw body.
	DollarQuoteToken DollarQuoteMode = iota
	// DollarQuoteOpaque collapses dollar-quoted blocks into a single KindString token with text "$$".
	DollarQuoteOpaque
	// DollarQuoteUnwrap strips dollar-quote delimiters so SQL inside DO $$ ... $$ blocks is tokenized inline.
	DollarQuoteUnwrap
)

// TokenKind classifies a lexed PostgreSQL SQL token.
type TokenKind uint8

// DollarQuoteMode controls how dollar-quoted strings ($tag$...$tag$) are lexed.
type DollarQuoteMode uint8

// Options configures SQL tokenization behavior.
type Options struct {
	// DollarMode controls how dollar-quoted strings are handled.
	DollarMode DollarQuoteMode
	// RedactStringLiteral replaces single-quoted string contents with "''" when true.
	RedactStringLiteral bool
}

// Token represents a single lexed SQL token.
type Token struct {
	// Kind classifies the token.
	Kind TokenKind
	// Text holds the token text (unescaped for quoted identifiers and non-redacted strings).
	Text string
}

// TableRef represents an optional schema-qualified SQL table or index reference.
type TableRef struct {
	// Schema is the lowercase schema name, or empty when unqualified.
	Schema string
	// Table is the lowercase table or object name.
	Table string
}

// IsIdent reports whether the token is an unquoted or double-quoted identifier.
func (t Token) IsIdent() bool {
	return t.Kind == KindWord || t.Kind == KindQuotedIdent
}

// NormSchema returns the lowercase schema name, defaulting to DefaultSchema ("public").
func (r TableRef) NormSchema() string {
	if r.Schema == "" {
		return DefaultSchema
	}
	return strings.ToLower(r.Schema)
}

// Canonical returns "<schema>.<table>" for non-public schemas, or "<table>" for public/unqualified references.
func (r TableRef) Canonical() string {
	if r.Schema != "" && r.Schema != DefaultSchema {
		return r.Schema + "." + r.Table
	}
	return r.Table
}

// QualifiedKey returns "<norm_schema>.<table>" in lowercase.
func (r TableRef) QualifiedKey() string {
	return r.NormSchema() + "." + strings.ToLower(r.Table)
}

// Tokenize lexes SQL into tokens while skipping whitespace and SQL comments.
func Tokenize(s string, opts Options) []Token {
	var out []Token
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if next, ok := skipComment(s, i); ok {
			i = next
			continue
		}
		tok, next := scanNextToken(s, i, opts)
		if tok != nil {
			out = append(out, *tok)
		}
		i = next
	}
	return out
}

// StripComments removes SQL line and nested block comments while preserving single-quoted string literals.
func StripComments(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	justSkippedDelim := false
	for i := 0; i < len(s); {
		if next, ok := skipComment(s, i); ok {
			if s[i] == '/' {
				sb.WriteByte(' ')
			}
			i = next
			justSkippedDelim = true
			continue
		}
		if isEscapeStringPrefix(s, i, justSkippedDelim) {
			sb.WriteByte(s[i])
			i = skipSingleQuoted(s, i+1, true, &sb)
			justSkippedDelim = false
			continue
		}
		if s[i] == '\'' {
			i = skipSingleQuoted(s, i, false, &sb)
			justSkippedDelim = false
			continue
		}
		sb.WriteByte(s[i])
		i++
		justSkippedDelim = false
	}
	return sb.String()
}

// SanitizeKeepDollarBodies removes comments and redacts single-quoted strings while flattening dollar-quote
// delimiters into spaces so SQL statements inside DO $$ ... $$ blocks remain inspectable.
func SanitizeKeepDollarBodies(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	justSkippedDelim := false
	for i := 0; i < len(s); {
		if next, ok := skipComment(s, i); ok {
			if s[i] == '/' {
				sb.WriteByte(' ')
			}
			i = next
			justSkippedDelim = true
			continue
		}
		if isEscapeStringPrefix(s, i, justSkippedDelim) {
			sb.WriteString("''")
			i = skipSingleQuoted(s, i+1, true, nil)
			justSkippedDelim = false
			continue
		}
		if s[i] == '\'' {
			sb.WriteString("''")
			i = skipSingleQuoted(s, i, false, nil)
			justSkippedDelim = false
			continue
		}
		if s[i] == '$' {
			if tag, ok := matchDollarTag(s[i:]); ok {
				sb.WriteByte(' ')
				i += len(tag)
				justSkippedDelim = true
				continue
			}
		}
		sb.WriteByte(s[i])
		i++
		justSkippedDelim = false
	}
	return sb.String()
}

// NormalizeIdentifierRef cleans quotes, whitespace, and trailing tokens from a raw identifier reference.
func NormalizeIdentifierRef(raw string) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.ReplaceAll(cleaned, `"`, "")
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(fields[0])
}

// ExtractGooseUpSection returns the SQL lines between "-- +goose Up" and "-- +goose Down" (or EOF).
func ExtractGooseUpSection(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	upStart := -1
	upEnd := len(lines)

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "--"); ok {
			directive := strings.ToLower(strings.TrimSpace(after))
			if directive == "+goose up" || strings.HasPrefix(directive, "+goose up ") {
				upStart = i + 1
				continue
			}
			if upStart >= 0 && (directive == "+goose down" || strings.HasPrefix(directive, "+goose down ")) {
				upEnd = i
				break
			}
		}
	}
	if upStart < 0 {
		return "", false
	}
	return strings.Join(lines[upStart:upEnd], "\n"), true
}

// ExtractGooseDownSection returns the SQL lines after "-- +goose Down" until EOF (or a subsequent "-- +goose Up").
func ExtractGooseDownSection(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	downStart := -1
	downEnd := len(lines)

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "--"); ok {
			directive := strings.ToLower(strings.TrimSpace(after))
			if downStart < 0 && (directive == "+goose down" || strings.HasPrefix(directive, "+goose down ")) {
				downStart = i + 1
				continue
			}
			if downStart >= 0 && (directive == "+goose up" || strings.HasPrefix(directive, "+goose up ")) {
				downEnd = i
				break
			}
		}
	}
	if downStart < 0 {
		return "", false
	}
	return strings.Join(lines[downStart:downEnd], "\n"), true
}

// SkipLineComment advances past a SQL line comment starting at i ("--"), stopping before '\n' or EOF.
func SkipLineComment(s string, i int) int {
	if i+1 < len(s) && s[i] == '-' && s[i+1] == '-' {
		i += 2
	}
	for i < len(s) && s[i] != '\n' {
		i++
	}
	return i
}

// SkipBlockComment advances past a (possibly nested) SQL block comment starting at i ("/*").
func SkipBlockComment(s string, i int) int {
	n := len(s)
	if i+1 >= n || s[i] != '/' || s[i+1] != '*' {
		return i
	}
	i += 2
	for depth := 1; i < n && depth > 0; {
		if s[i] == '/' && i+1 < n && s[i+1] == '*' {
			depth++
			i += 2
			continue
		}
		if s[i] == '*' && i+1 < n && s[i+1] == '/' {
			depth--
			i += 2
			continue
		}
		i++
	}
	return i
}

// SkipSingleQuoted advances past a SQL single-quoted string literal starting at i
// (either at the opening single quote or at the E/e prefix of a PostgreSQL escape string),
// honoring doubled-quote escapes and, for E/e-prefixed literals, backslash escapes.
func SkipSingleQuoted(s string, i int) int {
	if i >= len(s) {
		return i
	}
	if isEscapeStringPrefix(s, i, false) {
		return skipSingleQuoted(s, i+1, true, nil)
	}
	if s[i] != '\'' {
		return i
	}
	return skipSingleQuoted(s, i, i > 0 && isEscapeStringPrefix(s, i-1, false), nil)
}

// SkipDoubleQuoted advances past a SQL double-quoted identifier starting at i, honoring "" escapes.
func SkipDoubleQuoted(s string, i int) int {
	n := len(s)
	if i >= n || s[i] != '"' {
		return i
	}
	i++
	for i < n {
		if s[i] == '"' {
			i++
			if i < n && s[i] == '"' {
				i++
				continue
			}
			break
		}
		i++
	}
	return i
}

// SkipDollarQuoted advances past a PostgreSQL dollar-quoted literal ($tag$...$tag$) starting at i.
// It returns (i, false) when s[i:] does not begin with a valid dollar-quote delimiter.
func SkipDollarQuoted(s string, i int) (int, bool) {
	if i >= len(s) || s[i] != '$' {
		return i, false
	}
	tag, ok := matchDollarTag(s[i:])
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

func scanNextToken(s string, i int, opts Options) (*Token, int) {
	c := s[i]
	switch {
	case isEscapeStringStart(s, i):
		tok, next := scanSingleQuotedToken(s, i+1, true, opts.RedactStringLiteral)
		return &tok, next
	case c == '\'':
		tok, next := scanSingleQuotedToken(s, i, false, opts.RedactStringLiteral)
		return &tok, next
	case c == '"':
		ident, next := readDoubleQuotedIdent(s, i)
		return &Token{Kind: KindQuotedIdent, Text: ident}, next
	case c == '$':
		return scanDollarToken(s, i, opts.DollarMode)
	case c >= '0' && c <= '9':
		return scanNumberToken(s, i)
	}
	if tok, next, ok := scanWordToken(s, i); ok {
		return tok, next
	}
	if op, width := matchMultiCharOp(s[i:]); width > 0 {
		return &Token{Kind: KindPunct, Text: op}, i + width
	}
	return &Token{Kind: KindPunct, Text: s[i : i+1]}, i + 1
}

func isEscapeStringStart(s string, i int) bool {
	return i+1 < len(s) && (s[i] == 'E' || s[i] == 'e') && s[i+1] == '\''
}

func scanNumberToken(s string, i int) (*Token, int) {
	j := i + 1
	for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == '.') {
		j++
	}
	return &Token{Kind: KindNumber, Text: s[i:j]}, j
}

func scanWordToken(s string, i int) (*Token, int, bool) {
	w := identStartWidth(s[i:])
	if w == 0 {
		return nil, i, false
	}
	j := i + w
	for j < len(s) {
		cw := identContinueWidth(s[j:])
		if cw == 0 {
			break
		}
		j += cw
	}
	return &Token{Kind: KindWord, Text: s[i:j]}, j, true
}

func scanSingleQuotedToken(s string, i int, escape, redact bool) (Token, int) {
	if redact {
		return Token{Kind: KindString, Text: "''"}, skipSingleQuoted(s, i, escape, nil)
	}
	n := len(s)
	i++
	var sb strings.Builder
	for i < n {
		if escape && s[i] == '\\' {
			if i+1 < n {
				sb.WriteByte(unescapePGChar(s[i+1]))
				i += 2
				continue
			}
			i++
			break
		}
		if s[i] == '\'' {
			i++
			if i < n && s[i] == '\'' {
				sb.WriteByte('\'')
				i++
				continue
			}
			break
		}
		sb.WriteByte(s[i])
		i++
	}
	return Token{Kind: KindString, Text: sb.String()}, i
}

func unescapePGChar(c byte) byte {
	switch c {
	case 'b':
		return '\b'
	case 'f':
		return '\f'
	case 'n':
		return '\n'
	case 'r':
		return '\r'
	case 't':
		return '\t'
	default:
		return c
	}
}

func scanDollarToken(s string, i int, mode DollarQuoteMode) (*Token, int) {
	n := len(s)
	if tag, ok := matchDollarTag(s[i:]); ok {
		bodyStart := i + len(tag)
		if mode == DollarQuoteUnwrap {
			return nil, bodyStart
		}
		endRel := strings.Index(s[bodyStart:], tag)
		next := n
		body := s[bodyStart:]
		if endRel >= 0 {
			body = s[bodyStart : bodyStart+endRel]
			next = bodyStart + endRel + len(tag)
		}
		if mode == DollarQuoteOpaque {
			return &Token{Kind: KindString, Text: "$$"}, next
		}
		return &Token{Kind: KindDollarString, Text: body}, next
	}
	j := i + 1
	for j < n && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	return &Token{Kind: KindPunct, Text: s[i:j]}, j
}

func skipComment(s string, i int) (int, bool) {
	if s[i] == '-' && i+1 < len(s) && s[i+1] == '-' {
		return SkipLineComment(s, i), true
	}
	if s[i] == '/' && i+1 < len(s) && s[i+1] == '*' {
		return SkipBlockComment(s, i), true
	}
	return i, false
}

func skipSingleQuoted(s string, i int, escape bool, copyTo *strings.Builder) int {
	n := len(s)
	writeCopyByte(copyTo, s[i])
	i++
	for i < n {
		if escape && s[i] == '\\' {
			i = copyEscapePair(s, i, copyTo)
			continue
		}
		writeCopyByte(copyTo, s[i])
		if s[i] == '\'' {
			i++
			if i < n && s[i] == '\'' {
				writeCopyByte(copyTo, s[i])
				i++
				continue
			}
			break
		}
		i++
	}
	return i
}

func writeCopyByte(copyTo *strings.Builder, b byte) {
	if copyTo != nil {
		copyTo.WriteByte(b)
	}
}

func copyEscapePair(s string, i int, copyTo *strings.Builder) int {
	writeCopyByte(copyTo, s[i])
	i++
	if i < len(s) {
		writeCopyByte(copyTo, s[i])
		i++
	}
	return i
}

func isEscapeStringPrefix(s string, i int, allowAfterIdent bool) bool {
	if i+1 >= len(s) || (s[i] != 'E' && s[i] != 'e') || s[i+1] != '\'' {
		return false
	}
	return allowAfterIdent || !isIdentContinueBefore(s, i)
}

func isIdentContinueBefore(s string, i int) bool {
	if i <= 0 {
		return false
	}
	if s[i-1] < utf8.RuneSelf {
		return identContinueWidth(s[i-1:i]) > 0
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r))
}

func readDoubleQuotedIdent(s string, i int) (string, int) {
	n := len(s)
	i++
	var sb strings.Builder
	for i < n {
		if s[i] == '"' {
			i++
			if i < n && s[i] == '"' {
				sb.WriteByte('"')
				i++
				continue
			}
			break
		}
		sb.WriteByte(s[i])
		i++
	}
	return sb.String(), i
}

func matchMultiCharOp(s string) (string, int) {
	for _, op := range []string{"::", "<>", "!=", "<=", ">=", "||", "->>", "->", "#>>", "#>", "@>", "<@", "!~*", "!~", "~*"} {
		if strings.HasPrefix(s, op) {
			return op, len(op)
		}
	}
	return "", 0
}

func matchDollarTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	w := identStartWidth(s[1:])
	if w == 0 {
		return "", false
	}
	for i := 1 + w; i < len(s); {
		if s[i] == '$' {
			return s[:i+1], true
		}
		cw := identContinueWidth(s[i:])
		if cw == 0 {
			return "", false
		}
		i += cw
	}
	return "", false
}

func identStartWidth(s string) int {
	if s == "" {
		return 0
	}
	c := s[0]
	if c < utf8.RuneSelf {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			return 1
		}
		return 0
	}
	r, size := utf8.DecodeRuneInString(s)
	if r != utf8.RuneError && unicode.IsLetter(r) {
		return size
	}
	return 0
}

func identContinueWidth(s string) int {
	if s == "" {
		return 0
	}
	c := s[0]
	if c < utf8.RuneSelf {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' {
			return 1
		}
		return 0
	}
	r, size := utf8.DecodeRuneInString(s)
	if r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
		return size
	}
	return 0
}
