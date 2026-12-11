package sqllex

import "strings"

var sqlKeywordsBeforeParen = map[string]bool{
	"and": true, "or": true, "not": true, "in": true, "exists": true,
	"check": true, "using": true, "where": true, "having": true, "filter": true,
	"values": true, "from": true, "on": true, "as": true, "when": true,
	"case": true, "then": true, "else": true, "distinct": true, "return": true,
}

// ReadTableRef parses an identifier or schema.identifier reference starting at idx.
func ReadTableRef(tokens []Token, idx int) (TableRef, int, bool) {
	if idx >= len(tokens) || !tokens[idx].IsIdent() {
		return TableRef{}, idx, false
	}
	first := strings.ToLower(tokens[idx].Text)
	if idx+2 < len(tokens) && tokens[idx+1].Text == "." && tokens[idx+2].IsIdent() {
		second := strings.ToLower(tokens[idx+2].Text)
		return TableRef{Schema: first, Table: second}, idx + 3, true
	}
	return TableRef{Table: first}, idx + 1, true
}

// ParseIdentList extracts the leading lowercase identifier from each top-level comma-separated item.
func ParseIdentList(tokens []Token) []string {
	items := SplitTopLevelComma(tokens)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if len(item) > 0 && item[0].IsIdent() {
			out = append(out, strings.ToLower(item[0].Text))
		}
	}
	return out
}

// ParseForeignKeyColumnList extracts lowercase column identifiers from a FOREIGN KEY or REFERENCES column list,
// handling PostgreSQL 18 temporal "PERIOD <column>" items without capturing "period" as a column name.
func ParseForeignKeyColumnList(tokens []Token) []string {
	items := SplitTopLevelComma(tokens)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if len(item) >= 2 && IsWord(item, 0, "period") && item[1].IsIdent() {
			out = append(out, strings.ToLower(item[1].Text))
			continue
		}
		if len(item) > 0 && item[0].IsIdent() {
			out = append(out, strings.ToLower(item[0].Text))
		}
	}
	return out
}

// SplitTopLevelComma splits tokens on commas that occur outside parentheses and brackets.
func SplitTopLevelComma(tokens []Token) [][]Token {
	var parts [][]Token
	cur := make([]Token, 0, len(tokens))
	depth := 0
	for _, tok := range tokens {
		switch tok.Text {
		case "(", "[":
			depth++
		case ")", "]":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				parts = append(parts, cur)
				cur = nil
				continue
			}
		}
		cur = append(cur, tok)
	}
	if len(cur) > 0 {
		parts = append(parts, cur)
	}
	return parts
}

// FindMatchingParen returns the index of the closing ")" matching the "(" at openIdx, or -1 if unmatched.
func FindMatchingParen(tokens []Token, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		switch tokens[i].Text {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// IsWord reports whether tokens[idx] is an unquoted word matching wantLower case-insensitively.
func IsWord(tokens []Token, idx int, wantLower string) bool {
	return idx >= 0 && idx < len(tokens) && tokens[idx].Kind == KindWord && strings.EqualFold(tokens[idx].Text, wantLower)
}

// SplitTokensOnSemicolon splits a token stream into non-empty statements delimited by ";".
func SplitTokensOnSemicolon(tokens []Token) [][]Token {
	var stmts [][]Token
	var cur []Token
	for _, t := range tokens {
		if t.Kind == KindPunct && t.Text == ";" {
			if len(cur) > 0 {
				stmts = append(stmts, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, t)
	}
	if len(cur) > 0 {
		stmts = append(stmts, cur)
	}
	return stmts
}

// FormatTokens renders a SQL token slice back into normalized human-readable SQL text.
func FormatTokens(tokens []Token) string {
	var sb strings.Builder
	for i, tok := range tokens {
		rendered := renderSingleToken(tok)
		if i > 0 && needsSpaceBetween(tokens[i-1], tok, i == 1 || isUnaryPrefixPosition(tokens[i-2])) {
			sb.WriteByte(' ')
		}
		sb.WriteString(rendered)
	}
	return sb.String()
}

func renderSingleToken(tok Token) string {
	switch tok.Kind {
	case KindString:
		return "'" + strings.ReplaceAll(tok.Text, "'", "''") + "'"
	case KindQuotedIdent:
		return `"` + strings.ReplaceAll(tok.Text, `"`, `""`) + `"`
	case KindDollarString:
		return "$$" + tok.Text + "$$"
	default:
		return tok.Text
	}
}

func isUnaryPrefixPosition(prevPrev Token) bool {
	switch prevPrev.Text {
	case "(", "[", ",", "=", "<>", "!=", "<", "<=", ">", ">=":
		return true
	}
	return prevPrev.Kind == KindWord && sqlKeywordsBeforeParen[strings.ToLower(prevPrev.Text)]
}

func needsSpaceBetween(prev, curr Token, prevWasAfterOp bool) bool {
	if isNoSpaceAfterToken(prev.Text) || isNoSpaceBeforeToken(curr.Text) {
		return false
	}
	if curr.Text == "[" && (prev.IsIdent() || prev.Text == "]" || prev.Text == ")") {
		return false
	}
	if (prev.Text == "-" || prev.Text == "+") && prevWasAfterOp && curr.Kind == KindNumber {
		return false
	}
	if curr.Text == "(" && prev.IsIdent() {
		return prev.Kind == KindWord && sqlKeywordsBeforeParen[strings.ToLower(prev.Text)]
	}
	return true
}

func isNoSpaceAfterToken(tok string) bool {
	return tok == "(" || tok == "[" || tok == "." || tok == "::"
}

func isNoSpaceBeforeToken(tok string) bool {
	return tok == ")" || tok == "]" || tok == "," || tok == ";" || tok == "." || tok == "::"
}
