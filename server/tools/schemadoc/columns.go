package main

import (
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

// ColumnSchema describes a single table column.
type ColumnSchema struct {
	Name    string
	Type    string
	NotNull bool
	Default string
}

func parseColumnDefinition(tbl *TableSchema, tokens []sqllex.Token) (*ColumnSchema, []*ConstraintSchema) {
	if len(tokens) < 2 || !tokens[0].IsIdent() {
		return nil, nil
	}
	colName := strings.ToLower(tokens[0].Text)
	colType, idx := parseDataType(tokens, 1, false)
	if colType == "" {
		return nil, nil
	}

	col := &ColumnSchema{
		Name: colName,
		Type: colType,
	}
	var constraints []*ConstraintSchema

	for idx < len(tokens) {
		explicitName := ""
		if sqllex.IsWord(tokens, idx, "constraint") && idx+1 < len(tokens) && tokens[idx+1].IsIdent() {
			explicitName = strings.ToLower(tokens[idx+1].Text)
			idx += 2
			if idx >= len(tokens) {
				break
			}
		}
		nextIdx, colConstraints := applyColumnConstraintClause(tbl, col, explicitName, tokens, idx)
		constraints = append(constraints, colConstraints...)
		idx = nextIdx
	}

	return col, constraints
}

func applyColumnConstraintClause(
	tbl *TableSchema,
	col *ColumnSchema,
	explicitName string,
	tokens []sqllex.Token,
	idx int,
) (int, []*ConstraintSchema) {
	if handled, nextIdx := applyColumnNullabilityOrCollate(col, tokens, idx); handled {
		return nextIdx, nil
	}
	switch {
	case sqllex.IsWord(tokens, idx, "primary") && sqllex.IsWord(tokens, idx+1, "key"):
		col.NotNull = true
		name := explicitName
		if name == "" {
			name = tbl.Name + "_pkey"
		}
		return idx + 2, []*ConstraintSchema{{Name: name, Kind: ConstraintPrimaryKey, Columns: []string{col.Name}}}
	case sqllex.IsWord(tokens, idx, "unique"):
		return parseColumnUniqueClause(tbl, col.Name, explicitName, tokens, idx+1)
	case sqllex.IsWord(tokens, idx, "default"):
		exprEnd := scanDefaultExprEnd(tokens, idx+1)
		col.Default = sqllex.FormatTokens(tokens[idx+1 : exprEnd])
		return exprEnd, nil
	case sqllex.IsWord(tokens, idx, kwCheck) && idx+1 < len(tokens) && tokens[idx+1].Text == "(":
		return parseColumnCheckClause(tbl, col.Name, explicitName, tokens, idx)
	case sqllex.IsWord(tokens, idx, "references"):
		fk, nextIdx := parseReferencesClause(tbl, []string{col.Name}, explicitName, tokens, idx)
		if fk == nil {
			return nextIdx, nil
		}
		return nextIdx, []*ConstraintSchema{fk}
	case sqllex.IsWord(tokens, idx, "generated"):
		return parseColumnGeneratedClause(col, tokens, idx+1), nil
	default:
		return idx + 1, nil
	}
}

func applyColumnNullabilityOrCollate(col *ColumnSchema, tokens []sqllex.Token, idx int) (bool, int) {
	switch {
	case sqllex.IsWord(tokens, idx, "not") && sqllex.IsWord(tokens, idx+1, "null"):
		col.NotNull = true
		nextIdx := idx + 2
		if sqllex.IsWord(tokens, nextIdx, "no") && sqllex.IsWord(tokens, nextIdx+1, "inherit") {
			nextIdx += 2
		}
		return true, nextIdx
	case sqllex.IsWord(tokens, idx, "null"):
		col.NotNull = false
		return true, idx + 1
	case sqllex.IsWord(tokens, idx, "collate"):
		return true, idx + 2
	default:
		return false, idx
	}
}

func parseColumnUniqueClause(
	tbl *TableSchema,
	colName, explicitName string,
	tokens []sqllex.Token,
	idx int,
) (int, []*ConstraintSchema) {
	if sqllex.IsWord(tokens, idx, "nulls") {
		idx++
		if sqllex.IsWord(tokens, idx, "not") {
			idx++
		}
		if sqllex.IsWord(tokens, idx, "distinct") {
			idx++
		}
	}
	name := explicitName
	if name == "" {
		name = nextAutoConstraintName(tbl, fmt.Sprintf("%s_%s_key", tbl.Name, colName))
	}
	return idx, []*ConstraintSchema{{Name: name, Kind: ConstraintUnique, Columns: []string{colName}}}
}

func parseColumnCheckClause(
	tbl *TableSchema,
	colName, explicitName string,
	tokens []sqllex.Token,
	idx int,
) (int, []*ConstraintSchema) {
	closeIdx := sqllex.FindMatchingParen(tokens, idx+1)
	if closeIdx < 0 {
		return len(tokens), nil
	}
	notEnforced, nextIdx := parseConstraintEnforcementModifiers(tokens, closeIdx+1)
	name := explicitName
	if name == "" {
		name = nextAutoConstraintName(tbl, fmt.Sprintf("%s_%s_check", tbl.Name, colName))
	}
	cs := &ConstraintSchema{
		Name:        name,
		Kind:        ConstraintCheck,
		Columns:     []string{colName},
		CheckExpr:   sqllex.FormatTokens(tokens[idx+2 : closeIdx]),
		NotEnforced: notEnforced,
	}
	return nextIdx, []*ConstraintSchema{cs}
}

func parseColumnGeneratedClause(col *ColumnSchema, tokens []sqllex.Token, idx int) int {
	if sqllex.IsWord(tokens, idx, "always") {
		idx++
	} else if sqllex.IsWord(tokens, idx, "by") && sqllex.IsWord(tokens, idx+1, "default") {
		idx += 2
	}
	if !sqllex.IsWord(tokens, idx, "as") {
		return idx
	}
	idx++
	if sqllex.IsWord(tokens, idx, "identity") {
		idx++
		if idx < len(tokens) && tokens[idx].Text == "(" {
			if closeIdx := sqllex.FindMatchingParen(tokens, idx); closeIdx > idx {
				idx = closeIdx + 1
			}
		}
		if col.Default == "" {
			col.Default = "IDENTITY"
		}
		return idx
	}
	if idx >= len(tokens) || tokens[idx].Text != "(" {
		return idx
	}
	closeIdx := sqllex.FindMatchingParen(tokens, idx)
	if closeIdx <= idx {
		return idx
	}
	expr := sqllex.FormatTokens(tokens[idx+1 : closeIdx])
	idx = closeIdx + 1
	if sqllex.IsWord(tokens, idx, "stored") {
		col.Default = "GENERATED (" + expr + ")"
		return idx + 1
	}
	if sqllex.IsWord(tokens, idx, "virtual") {
		idx++
	}
	// PostgreSQL 18 defaults GENERATED ALWAYS AS (...) without a storage keyword to VIRTUAL.
	col.Default = "GENERATED (" + expr + ") VIRTUAL"
	return idx
}

func parseDataType(tokens []sqllex.Token, start int, stopOnUsing bool) (string, int) {
	i := start
	base, nextIdx, ok := parseBaseDataType(tokens, i, stopOnUsing)
	if !ok {
		return "", start
	}
	i = nextIdx

	// Optional array brackets: [] or [N]
	var suffix strings.Builder
	for i+1 < len(tokens) && tokens[i].Text == "[" {
		j := i + 1
		for j < len(tokens) && tokens[j].Text != "]" {
			j++
		}
		if j >= len(tokens) {
			break
		}
		suffix.WriteString("[]")
		i = j + 1
	}

	return base + suffix.String(), i
}

func parseBaseDataType(tokens []sqllex.Token, i int, stopOnUsing bool) (string, int, bool) {
	switch {
	case sqllex.IsWord(tokens, i, "double") && sqllex.IsWord(tokens, i+1, "precision"):
		return "DOUBLE PRECISION", i + 2, true
	case sqllex.IsWord(tokens, i, "character") && sqllex.IsWord(tokens, i+1, "varying"):
		return "VARCHAR", i + 2, true
	case sqllex.IsWord(tokens, i, "bit") && sqllex.IsWord(tokens, i+1, "varying"):
		return "VARBIT", i + 2, true
	case sqllex.IsWord(tokens, i, "timestamp") || sqllex.IsWord(tokens, i, "time"):
		return parseTemporalDataType(tokens, i), parseTemporalDataTypeEnd(tokens, i), true
	default:
		return parseNamedDataType(tokens, i, stopOnUsing)
	}
}

func parseNamedDataType(tokens []sqllex.Token, i int, stopOnUsing bool) (string, int, bool) {
	if i >= len(tokens) || !tokens[i].IsIdent() || isColumnModifierKeyword(tokens, i, stopOnUsing) {
		return "", i, false
	}
	typeName := strings.ToUpper(tokens[i].Text)
	i++
	if i+1 < len(tokens) && tokens[i].Text == "." && tokens[i+1].IsIdent() {
		typeName = strings.ToLower(typeName) + "." + strings.ToUpper(tokens[i+1].Text)
		i += 2
	}
	if i < len(tokens) && tokens[i].Text == "(" {
		if closeIdx := sqllex.FindMatchingParen(tokens, i); closeIdx > i {
			typeName += "(" + sqllex.FormatTokens(tokens[i+1:closeIdx]) + ")"
			i = closeIdx + 1
		}
	}
	return typeName, i, true
}

func parseTemporalDataType(tokens []sqllex.Token, i int) string {
	base := strings.ToUpper(tokens[i].Text)
	i++
	if i < len(tokens) && tokens[i].Text == "(" {
		if closeIdx := sqllex.FindMatchingParen(tokens, i); closeIdx > i {
			base += "(" + sqllex.FormatTokens(tokens[i+1:closeIdx]) + ")"
			i = closeIdx + 1
		}
	}
	if sqllex.IsWord(tokens, i, "with") && sqllex.IsWord(tokens, i+1, "time") && sqllex.IsWord(tokens, i+2, "zone") {
		if strings.HasPrefix(base, "TIMESTAMP") && !strings.Contains(base, "(") {
			return "TIMESTAMPTZ"
		}
		return base + " WITH TIME ZONE"
	}
	return base
}

func parseTemporalDataTypeEnd(tokens []sqllex.Token, i int) int {
	i++
	if i < len(tokens) && tokens[i].Text == "(" {
		if closeIdx := sqllex.FindMatchingParen(tokens, i); closeIdx > i {
			i = closeIdx + 1
		}
	}
	if (sqllex.IsWord(tokens, i, "with") || sqllex.IsWord(tokens, i, "without")) &&
		sqllex.IsWord(tokens, i+1, "time") && sqllex.IsWord(tokens, i+2, "zone") {
		i += 3
	}
	return i
}

func isColumnModifierKeyword(tokens []sqllex.Token, idx int, stopOnUsing bool) bool {
	if idx >= len(tokens) || tokens[idx].Kind != sqllex.KindWord {
		return false
	}
	if sqllex.IsWord(tokens, idx, "not") && sqllex.IsWord(tokens, idx+1, "null") {
		return true
	}
	switch strings.ToLower(tokens[idx].Text) {
	case "null", "primary", "unique", "default", kwCheck, "references", "constraint", "generated", "collate":
		return true
	case "using":
		return stopOnUsing
	}
	return false
}

func scanDefaultExprEnd(tokens []sqllex.Token, start int) int {
	if start >= len(tokens) {
		return start
	}
	// Special case: DEFAULT NULL
	if sqllex.IsWord(tokens, start, "null") {
		return start + 1
	}
	depth := 0
	for i := start; i < len(tokens); i++ {
		switch tokens[i].Text {
		case "(", "[":
			depth++
			continue
		case ")", "]":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && isColumnModifierKeyword(tokens, i, false) {
			return i
		}
	}
	return len(tokens)
}
