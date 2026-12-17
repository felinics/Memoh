package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

func writeTableIndexSection(sb *strings.Builder, tables []*TableSchema) {
	sb.WriteString("## Table Index\n\n")
	sb.WriteString("| Table | RLS | Columns | Indexes |\n")
	sb.WriteString("| --- | --- | --- | --- |\n")

	seen := make(map[string]int, len(tables))
	for _, tbl := range tables {
		qname := tbl.QualifiedName()
		anchor := uniqueHeadingAnchor(githubHeadingAnchor(qname), seen)
		fmt.Fprintf(sb, "| [`%s`](#%s) | `%s` | %d | %d |\n",
			escapeMarkdownCell(qname),
			anchor,
			formatRLSState(tbl),
			len(tbl.Columns),
			len(tbl.Indexes),
		)
	}
	sb.WriteString("\n")
}

func formatRLSState(tbl *TableSchema) string {
	switch {
	case tbl.RLSEnabled && tbl.RLSForced:
		return "ENABLED, FORCED"
	case tbl.RLSEnabled:
		return "ENABLED"
	default:
		return "DISABLED"
	}
}

func githubHeadingAnchor(raw string) string {
	text := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, "`", "")))
	var sb strings.Builder
	sb.Grow(len(text))
	for _, r := range text {
		switch {
		case unicode.IsLetter(r), unicode.IsMark(r), unicode.IsNumber(r), r == '-', r == '_':
			sb.WriteRune(r)
		case r == ' ':
			sb.WriteByte('-')
		}
	}
	return sb.String()
}

func uniqueHeadingAnchor(base string, seen map[string]int) string {
	count := seen[base]
	seen[base] = count + 1
	if count == 0 {
		return base
	}
	return base + "-" + strconv.Itoa(count)
}

func writeTableDictionarySection(sb *strings.Builder, tbl *TableSchema) {
	fmt.Fprintf(sb, "### `%s`\n\n", tbl.QualifiedName())
	writeTableMetaBullets(sb, tbl)
	writeTableColumnsMarkdown(sb, tbl)
	writeTableConstraintsSection(sb, tbl)
	writeTableIndexesSection(sb, tbl)
	writeTableTriggersSection(sb, tbl)
	writeTablePoliciesSection(sb, tbl)
	writeTableGrantsSection(sb, tbl)
}

func writeTableMetaBullets(sb *strings.Builder, tbl *TableSchema) {
	fmt.Fprintf(sb, "- **Row-Level Security:** `%s`\n", formatRLSState(tbl))

	if tbl.PartitionBy != "" || len(tbl.Partitions) > 0 {
		partLine := tbl.PartitionBy
		if partLine == "" {
			partLine = "PARTITIONED"
		}
		fmt.Fprintf(sb, "- **Partitioning:** `PARTITION BY %s`", partLine)
		writeChildPartitionsSummary(sb, tbl.Partitions)
		sb.WriteString("\n")
	}
	sb.WriteString("\n")
}

func writeChildPartitionsSummary(sb *strings.Builder, partitions []PartitionChild) {
	if len(partitions) == 0 {
		return
	}
	parts := slices.Clone(partitions)
	slices.SortFunc(parts, func(a, b PartitionChild) int {
		return strings.Compare(a.Name, b.Name)
	})
	childDesc := make([]string, 0, len(parts))
	for _, ch := range parts {
		if ch.BoundSpec != "" {
			childDesc = append(childDesc, fmt.Sprintf("`%s` (%s)", ch.Name, ch.BoundSpec))
		} else {
			childDesc = append(childDesc, fmt.Sprintf("`%s`", ch.Name))
		}
	}
	fmt.Fprintf(sb, " — Child partitions: %s", strings.Join(childDesc, ", "))
}

func writeTableColumnsMarkdown(sb *strings.Builder, tbl *TableSchema) {
	pkSet, fkSet, ukSet := columnKeySets(tbl)
	fkTargetsByCol := singleColFKTargets(tbl)

	sb.WriteString("| Column | Type | Nullable | Default | Keys |\n")
	sb.WriteString("| --- | --- | --- | --- | --- |\n")
	for _, col := range tbl.Columns {
		nullable := "YES"
		if col.NotNull {
			nullable = "NO"
		}
		defVal := "—"
		if col.Default != "" {
			defVal = "`" + escapeMarkdownCell(col.Default) + "`"
		}

		var keyBadges []string
		if pkSet[col.Name] {
			keyBadges = append(keyBadges, "`PK`")
		}
		if ukSet[col.Name] && !pkSet[col.Name] {
			keyBadges = append(keyBadges, "`UK`")
		}
		if fkSet[col.Name] {
			if target, ok := fkTargetsByCol[col.Name]; ok {
				keyBadges = append(keyBadges, fmt.Sprintf("`FK -> %s`", escapeMarkdownCell(target)))
			} else {
				keyBadges = append(keyBadges, "`FK`")
			}
		}
		keysCell := "—"
		if len(keyBadges) > 0 {
			keysCell = strings.Join(keyBadges, ", ")
		}

		fmt.Fprintf(sb, "| `%s` | `%s` | %s | %s | %s |\n",
			escapeMarkdownCell(col.Name),
			escapeMarkdownCell(col.Type),
			nullable,
			defVal,
			keysCell,
		)
	}
}

func writeTableConstraintsSection(sb *strings.Builder, tbl *TableSchema) {
	if len(tbl.Constraints) == 0 {
		return
	}
	sb.WriteString("\n#### Constraints\n\n")
	sortedCs := slices.Clone(tbl.Constraints)
	slices.SortFunc(sortedCs, compareConstraints)
	for _, cs := range sortedCs {
		sb.WriteString("- ")
		sb.WriteString(formatConstraintBullet(cs))
		sb.WriteString("\n")
	}
}

func writeTableIndexesSection(sb *strings.Builder, tbl *TableSchema) {
	if len(tbl.Indexes) == 0 {
		return
	}
	sb.WriteString("\n#### Indexes\n\n")
	sortedIdx := slices.Clone(tbl.Indexes)
	slices.SortFunc(sortedIdx, func(a, b *IndexSchema) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, ix := range sortedIdx {
		kind := "INDEX"
		if ix.Unique {
			kind = "UNIQUE INDEX"
		}
		methodPart := ""
		if ix.Method != "" && ix.Method != "btree" {
			methodPart = " USING " + ix.Method
		}
		fmt.Fprintf(sb, "- `%s`: %s%s (`%s`)", ix.Name, kind, methodPart, strings.Join(ix.Expressions, "`, `"))
		if len(ix.Include) > 0 {
			fmt.Fprintf(sb, " INCLUDE (`%s`)", strings.Join(ix.Include, "`, `"))
		}
		if ix.Where != "" {
			fmt.Fprintf(sb, " WHERE `%s`", ix.Where)
		}
		sb.WriteString("\n")
	}
}

func writeTableTriggersSection(sb *strings.Builder, tbl *TableSchema) {
	if len(tbl.Triggers) == 0 {
		return
	}
	sb.WriteString("\n#### Triggers\n\n")
	sortedTrg := slices.Clone(tbl.Triggers)
	slices.SortFunc(sortedTrg, func(a, b *TriggerSchema) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, trg := range sortedTrg {
		prefix := privTrigger
		if trg.IsConstraint {
			prefix = "CONSTRAINT " + privTrigger
		}
		fmt.Fprintf(sb, "- `%s`: %s %s %s", trg.Name, prefix, trg.Timing, strings.Join(trg.Events, " OR "))
		if trg.Deferrable != "" {
			fmt.Fprintf(sb, " %s", trg.Deferrable)
		}
		if trg.ForEach != "" {
			fmt.Fprintf(sb, " %s", trg.ForEach)
		}
		if trg.When != "" {
			fmt.Fprintf(sb, " WHEN (`%s`)", trg.When)
		}
		if trg.Function != "" {
			fmt.Fprintf(sb, " EXECUTE FUNCTION `%s`", trg.Function)
		}
		sb.WriteString("\n")
	}
}

func writeTablePoliciesSection(sb *strings.Builder, tbl *TableSchema) {
	if len(tbl.Policies) == 0 {
		return
	}
	sb.WriteString("\n#### RLS Policies\n\n")
	sortedPol := slices.Clone(tbl.Policies)
	slices.SortFunc(sortedPol, func(a, b *PolicySchema) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, pol := range sortedPol {
		permPart := ""
		if pol.Permissive == "RESTRICTIVE" {
			permPart = " AS RESTRICTIVE"
		}
		fmt.Fprintf(sb, "- `%s` (%sFOR %s TO `%s`):",
			pol.Name,
			permPart,
			pol.Command,
			strings.Join(pol.Roles, "`, `"),
		)
		if pol.UsingExpr != "" {
			fmt.Fprintf(sb, " USING (`%s`)", pol.UsingExpr)
		}
		if pol.CheckExpr != "" {
			fmt.Fprintf(sb, " WITH CHECK (`%s`)", pol.CheckExpr)
		}
		sb.WriteString("\n")
	}
}

func writeTableGrantsSection(sb *strings.Builder, tbl *TableSchema) {
	if len(tbl.Grants) == 0 {
		return
	}
	sb.WriteString("\n#### Role Grants\n\n")
	roles := make([]string, 0, len(tbl.Grants))
	for r := range tbl.Grants {
		roles = append(roles, r)
	}
	slices.Sort(roles)
	for _, r := range roles {
		fmt.Fprintf(sb, "- `%s`: `%s`\n", r, tbl.Grants[r].FormatPrivileges())
	}
}

func singleColFKTargets(tbl *TableSchema) map[string]string {
	out := make(map[string]string)
	for _, cs := range tbl.Constraints {
		if cs.Kind == ConstraintForeignKey && len(cs.Columns) == 1 {
			target := cs.RefTable
			if len(cs.RefColumns) > 0 {
				target += "(" + strings.Join(cs.RefColumns, ", ") + ")"
			}
			out[cs.Columns[0]] = target
		}
	}
	return out
}

func constraintSortRank(k ConstraintKind) int {
	switch k {
	case ConstraintPrimaryKey:
		return 1
	case ConstraintForeignKey:
		return 2
	case ConstraintUnique:
		return 3
	case ConstraintCheck:
		return 4
	case ConstraintExclude:
		return 5
	case ConstraintNotNull:
		return 6
	default:
		return 7
	}
}

func compareConstraints(a, b *ConstraintSchema) int {
	if rA, rB := constraintSortRank(a.Kind), constraintSortRank(b.Kind); rA != rB {
		return rA - rB
	}
	return strings.Compare(a.Name, b.Name)
}

func formatConstraintBullet(cs *ConstraintSchema) string {
	base := formatConstraintBulletBase(cs)
	if cs.NotEnforced {
		return base + " NOT ENFORCED"
	}
	return base
}

func formatConstraintBulletBase(cs *ConstraintSchema) string {
	switch cs.Kind {
	case ConstraintPrimaryKey:
		return fmt.Sprintf("`%s`: PRIMARY KEY (`%s`)", cs.Name, strings.Join(cs.Columns, "`, `"))
	case ConstraintUnique:
		return fmt.Sprintf("`%s`: UNIQUE (`%s`)", cs.Name, strings.Join(cs.Columns, "`, `"))
	case ConstraintForeignKey:
		target := cs.RefTable
		if cs.RefSchema != "" && cs.RefSchema != schemaPublic {
			target = cs.RefSchema + "." + cs.RefTable
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "`%s`: FOREIGN KEY (`%s`) REFERENCES `%s`", cs.Name, strings.Join(cs.Columns, "`, `"), target)
		if len(cs.RefColumns) > 0 {
			fmt.Fprintf(&sb, " (`%s`)", strings.Join(cs.RefColumns, "`, `"))
		}
		if cs.OnDelete != "" {
			fmt.Fprintf(&sb, " ON DELETE %s", cs.OnDelete)
		}
		if cs.OnUpdate != "" {
			fmt.Fprintf(&sb, " ON UPDATE %s", cs.OnUpdate)
		}
		return sb.String()
	case ConstraintCheck:
		return fmt.Sprintf("`%s`: CHECK (`%s`)", cs.Name, cs.CheckExpr)
	case ConstraintExclude:
		return fmt.Sprintf("`%s`: EXCLUDE `%s`", cs.Name, cs.CheckExpr)
	case ConstraintNotNull:
		return fmt.Sprintf("`%s`: NOT NULL (`%s`)", cs.Name, strings.Join(cs.Columns, "`, `"))
	default:
		return fmt.Sprintf("`%s`: %s", cs.Name, cs.Kind)
	}
}

func escapeMarkdownCell(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return s
}
