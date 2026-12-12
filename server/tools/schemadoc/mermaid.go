package main

import (
	"fmt"
	"slices"
	"strings"
)

type omittedCrossFK struct {
	srcTable string
	srcCols  []string
	refTable string
	refCols  []string
}

func writeClusterDiagram(sb *strings.Builder, catalog *SchemaCatalog, primaryTables []*TableSchema) {
	stubTables, inDiagram := selectDiagramStubs(catalog, primaryTables)

	sb.WriteString("```mermaid\nerDiagram\n")
	for _, tbl := range primaryTables {
		writeMermaidEntity(sb, tbl, false)
	}
	for _, stub := range stubTables {
		writeMermaidEntity(sb, stub, true)
	}

	omitted := writeDiagramForeignKeys(sb, primaryTables, inDiagram)
	sb.WriteString("```\n\n")
	writeOmittedCrossFKNote(sb, omitted)
}

func selectDiagramStubs(catalog *SchemaCatalog, primaryTables []*TableSchema) ([]*TableSchema, map[string]bool) {
	inPrimary := make(map[string]bool, len(primaryTables))
	for _, t := range primaryTables {
		inPrimary[t.QualifiedName()] = true
	}

	stubRefs := make(map[string]int)
	stubLookup := make(map[string]*TableSchema)
	for _, src := range primaryTables {
		for _, cs := range src.Constraints {
			if cs.Kind != ConstraintForeignKey {
				continue
			}
			targetKey := cs.RefSchema + "." + cs.RefTable
			if inPrimary[targetKey] {
				continue
			}
			if targetTbl := catalog.Tables[targetKey]; targetTbl != nil && !targetTbl.IsPartitionChild {
				stubRefs[targetKey]++
				stubLookup[targetKey] = targetTbl
			}
		}
	}

	stubKeys := make([]string, 0, len(stubRefs))
	for k := range stubRefs {
		stubKeys = append(stubKeys, k)
	}
	slices.SortFunc(stubKeys, func(a, b string) int {
		if stubRefs[a] != stubRefs[b] {
			return stubRefs[b] - stubRefs[a]
		}
		return strings.Compare(stubLookup[a].Name, stubLookup[b].Name)
	})

	remainingSlots := max(0, maxDiagramEntities-len(primaryTables))
	var stubTables []*TableSchema
	inDiagram := make(map[string]bool, len(primaryTables)+remainingSlots)
	for k := range inPrimary {
		inDiagram[k] = true
	}
	for _, k := range stubKeys {
		if len(stubTables) >= remainingSlots {
			break
		}
		stubTables = append(stubTables, stubLookup[k])
		inDiagram[k] = true
	}
	return stubTables, inDiagram
}

func writeDiagramForeignKeys(sb *strings.Builder, primaryTables []*TableSchema, inDiagram map[string]bool) []omittedCrossFK {
	var omitted []omittedCrossFK
	for _, src := range primaryTables {
		for _, fk := range sortedForeignKeys(src) {
			targetKey := fk.RefSchema + "." + fk.RefTable
			if !inDiagram[targetKey] {
				omitted = append(omitted, omittedCrossFK{
					srcTable: src.Name,
					srcCols:  fk.Columns,
					refTable: fk.RefTable,
					refCols:  fk.RefColumns,
				})
				continue
			}
			parentCard := "||"
			if isAnyColumnNullable(src, fk.Columns) {
				parentCard = "|o"
			}
			childCard := "o{"
			if isColumnSetUnique(src, fk.Columns) {
				childCard = "o|"
			}
			label := sanitizeMermaidComment(strings.Join(fk.Columns, ", "))
			fmt.Fprintf(sb, "    %s %s--%s %s : %q\n",
				mermaidIdent(fk.RefTable),
				parentCard,
				childCard,
				mermaidIdent(src.Name),
				label,
			)
		}
	}
	return omitted
}

func writeOmittedCrossFKNote(sb *strings.Builder, omitted []omittedCrossFK) {
	if len(omitted) == 0 {
		return
	}
	parts := make([]string, 0, len(omitted))
	for _, om := range omitted {
		ref := om.refTable
		if len(om.refCols) > 0 {
			ref += "(" + strings.Join(om.refCols, ", ") + ")"
		}
		parts = append(parts, fmt.Sprintf("`%s(%s)` -> `%s`", om.srcTable, strings.Join(om.srcCols, ", "), ref))
	}
	sb.WriteString("> **Additional Cross-Cluster Foreign Keys:** ")
	sb.WriteString(strings.Join(parts, "; "))
	sb.WriteString("\n\n")
}

func writeMermaidEntity(sb *strings.Builder, tbl *TableSchema, isStub bool) {
	fmt.Fprintf(sb, "    %s {\n", mermaidIdent(tbl.Name))
	if isStub {
		pkCols := primaryKeyColumns(tbl)
		if len(pkCols) == 0 && len(tbl.Columns) > 0 {
			pkCols = []*ColumnSchema{tbl.Columns[0]}
		}
		for _, col := range pkCols {
			fmt.Fprintf(sb, "        %s %s PK \"FK stub\"\n", mermaidType(col.Type), mermaidIdent(col.Name))
		}
		sb.WriteString("    }\n")
		return
	}

	pkSet, fkSet, ukSet := columnKeySets(tbl)
	for _, col := range tbl.Columns {
		var keys []string
		if pkSet[col.Name] {
			keys = append(keys, "PK")
		}
		if fkSet[col.Name] {
			keys = append(keys, "FK")
		}
		if ukSet[col.Name] && !pkSet[col.Name] {
			keys = append(keys, "UK")
		}

		keyPart := ""
		if len(keys) > 0 {
			keyPart = " " + strings.Join(keys, ",")
		}
		commentPart := ""
		if col.NotNull {
			commentPart = ` "NOT NULL"`
		}
		fmt.Fprintf(sb, "        %s %s%s%s\n", mermaidType(col.Type), mermaidIdent(col.Name), keyPart, commentPart)
	}
	sb.WriteString("    }\n")
}

func primaryKeyColumns(tbl *TableSchema) []*ColumnSchema {
	pkNames := make(map[string]bool)
	for _, cs := range tbl.Constraints {
		if cs.Kind == ConstraintPrimaryKey {
			for _, name := range cs.Columns {
				pkNames[name] = true
			}
		}
	}
	var out []*ColumnSchema
	for _, col := range tbl.Columns {
		if pkNames[col.Name] {
			out = append(out, col)
		}
	}
	return out
}

func columnKeySets(tbl *TableSchema) (map[string]bool, map[string]bool, map[string]bool) {
	pkSet := make(map[string]bool)
	fkSet := make(map[string]bool)
	ukSet := make(map[string]bool)

	for _, cs := range tbl.Constraints {
		switch cs.Kind {
		case ConstraintPrimaryKey:
			for _, col := range cs.Columns {
				pkSet[col] = true
			}
		case ConstraintForeignKey:
			for _, col := range cs.Columns {
				fkSet[col] = true
			}
		case ConstraintUnique:
			if len(cs.Columns) == 1 {
				ukSet[cs.Columns[0]] = true
			}
		case ConstraintCheck, ConstraintExclude, ConstraintNotNull:
		}
	}
	for _, ix := range tbl.Indexes {
		if ix.Unique && ix.Where == "" && len(ix.Expressions) == 1 {
			expr := ix.Expressions[0]
			if findColumn(tbl, expr) != nil {
				ukSet[expr] = true
			}
		}
	}
	return pkSet, fkSet, ukSet
}

func isAnyColumnNullable(tbl *TableSchema, cols []string) bool {
	for _, cName := range cols {
		col := findColumn(tbl, cName)
		if col == nil || !col.NotNull {
			return true
		}
	}
	return false
}

func isColumnSetUnique(tbl *TableSchema, fkCols []string) bool {
	if len(fkCols) == 0 {
		return false
	}
	sortedFK := slices.Clone(fkCols)
	slices.Sort(sortedFK)

	matches := func(candidate []string) bool {
		if len(candidate) != len(sortedFK) {
			return false
		}
		sortedCand := slices.Clone(candidate)
		slices.Sort(sortedCand)
		return slices.Equal(sortedFK, sortedCand)
	}

	for _, cs := range tbl.Constraints {
		if (cs.Kind == ConstraintPrimaryKey || cs.Kind == ConstraintUnique) && matches(cs.Columns) {
			return true
		}
	}
	for _, ix := range tbl.Indexes {
		if ix.Unique && ix.Where == "" && matches(ix.Expressions) {
			return true
		}
	}
	return false
}

func sortedForeignKeys(tbl *TableSchema) []*ConstraintSchema {
	var fks []*ConstraintSchema
	for _, cs := range tbl.Constraints {
		if cs.Kind == ConstraintForeignKey {
			fks = append(fks, cs)
		}
	}
	slices.SortFunc(fks, func(a, b *ConstraintSchema) int {
		if cmp := strings.Compare(a.RefTable, b.RefTable); cmp != 0 {
			return cmp
		}
		return strings.Compare(strings.Join(a.Columns, ","), strings.Join(b.Columns, ","))
	})
	return fks
}

func mermaidIdent(raw string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(raw) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	res := strings.Trim(sb.String(), "_")
	if res == "" {
		return "col"
	}
	if res[0] >= '0' && res[0] <= '9' {
		return "_" + res
	}
	return res
}

func mermaidType(sqlType string) string {
	s, isArray := stripSQLTypeSuffixes(sqlType)
	s = canonicalMermaidSQLAlias(s)
	base := sanitizeMermaidTypeIdent(s)
	if isArray {
		base += "_array"
	}
	return base
}

func stripSQLTypeSuffixes(sqlType string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(sqlType))
	isArray := false
	for strings.HasSuffix(s, "[]") {
		isArray = true
		s = strings.TrimSpace(strings.TrimSuffix(s, "[]"))
	}
	if parenIdx := strings.IndexByte(s, '('); parenIdx >= 0 {
		s = strings.TrimSpace(s[:parenIdx])
	}
	return s, isArray
}

func canonicalMermaidSQLAlias(s string) string {
	switch s {
	case "integer":
		return "int"
	case "timestamp with time zone":
		return "timestamptz"
	case "timestamp without time zone":
		return "timestamp"
	case "double precision":
		return "float8"
	case "character varying":
		return "varchar"
	default:
		return s
	}
}

func sanitizeMermaidTypeIdent(s string) string {
	var sb strings.Builder
	prevUnderscore := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore {
			sb.WriteByte('_')
			prevUnderscore = true
		}
	}
	base := strings.Trim(sb.String(), "_")
	if base == "" {
		return "text"
	}
	if base[0] >= '0' && base[0] <= '9' {
		return "t_" + base
	}
	return base
}

func sanitizeMermaidComment(s string) string {
	s = strings.ReplaceAll(s, `"`, "'")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}
