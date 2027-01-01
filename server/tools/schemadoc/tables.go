package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

// TableSchema describes the accumulated DDL metadata of a single PostgreSQL table.
type TableSchema struct {
	Schema            string
	Name              string
	Columns           []*ColumnSchema
	Constraints       []*ConstraintSchema
	Indexes           []*IndexSchema
	Triggers          []*TriggerSchema
	Policies          []*PolicySchema
	Grants            map[string]*RoleGrant
	RLSEnabled        bool
	RLSForced         bool
	PartitionBy       string
	Partitions        []PartitionChild
	IsPartitionChild  bool
	PartitionParentID string
}

// PartitionChild records a declarative child partition attached via PARTITION OF.
type PartitionChild struct {
	Schema    string
	Name      string
	BoundSpec string
}

// QualifiedName returns "<schema>.<name>".
func (t *TableSchema) QualifiedName() string {
	return t.Schema + "." + t.Name
}

func (c *SchemaCatalog) applyCreateTable(stmt []sqllex.Token, idx int) {
	if sqllex.IsWord(stmt, idx, "if") && sqllex.IsWord(stmt, idx+1, "not") && sqllex.IsWord(stmt, idx+2, "exists") {
		idx += 3
	}
	ref, nextIdx, ok := sqllex.ReadTableRef(stmt, idx)
	if !ok {
		return
	}
	idx = nextIdx

	// Declarative partition child: CREATE TABLE child PARTITION OF parent <bound_spec>
	if sqllex.IsWord(stmt, idx, "partition") && sqllex.IsWord(stmt, idx+1, "of") {
		c.applyCreatePartitionChild(ref, stmt[idx+2:])
		return
	}

	// CREATE TABLE <name> AS SELECT ... or CREATE TABLE <name> OF <type>
	if sqllex.IsWord(stmt, idx, "as") || sqllex.IsWord(stmt, idx, "of") {
		c.ensureTable(ref)
		return
	}

	if idx >= len(stmt) || stmt[idx].Text != "(" {
		return
	}
	closeIdx := sqllex.FindMatchingParen(stmt, idx)
	if closeIdx < 0 {
		return
	}

	tbl := c.ensureTable(ref)
	for _, item := range sqllex.SplitTopLevelComma(stmt[idx+1 : closeIdx]) {
		applyTableBodyItem(tbl, item)
	}
	syncPrimaryKeyNotNull(tbl)
	if partBy := parsePartitionByClause(stmt[closeIdx+1:]); partBy != "" {
		tbl.PartitionBy = partBy
	}
}

func parsePartitionByClause(tail []sqllex.Token) string {
	for k := 0; k+1 < len(tail); k++ {
		if sqllex.IsWord(tail, k, "partition") && sqllex.IsWord(tail, k+1, "by") {
			return sqllex.FormatTokens(tail[k+2:])
		}
	}
	return ""
}

func (c *SchemaCatalog) applyCreatePartitionChild(ref sqllex.TableRef, rest []sqllex.Token) {
	parentRef, boundIdx, hasParent := sqllex.ReadTableRef(rest, 0)
	if !hasParent {
		return
	}
	boundSpec := sqllex.FormatTokens(rest[boundIdx:])
	parentTbl := c.ensureTable(parentRef)
	parentTbl.Partitions = append(parentTbl.Partitions, PartitionChild{
		Schema:    ref.NormSchema(),
		Name:      ref.Table,
		BoundSpec: boundSpec,
	})
	childTbl := c.ensureTable(ref)
	childTbl.IsPartitionChild = true
	childTbl.PartitionParentID = parentRef.QualifiedKey()
}

func applyTableBodyItem(tbl *TableSchema, item []sqllex.Token) {
	if len(item) == 0 {
		return
	}
	if isTableConstraintStart(item) {
		if cs := parseTableConstraint(tbl, item, ""); cs != nil {
			addOrReplaceConstraint(tbl, cs)
		}
		return
	}
	col, colConstraints := parseColumnDefinition(tbl, item)
	if col != nil {
		upsertColumn(tbl, col)
		for _, cs := range colConstraints {
			addOrReplaceConstraint(tbl, cs)
		}
	}
}

func syncPrimaryKeyNotNull(tbl *TableSchema) {
	for _, cs := range tbl.Constraints {
		if cs.Kind != ConstraintPrimaryKey && cs.Kind != ConstraintNotNull {
			continue
		}
		for _, colName := range cs.Columns {
			if col := findColumn(tbl, colName); col != nil {
				col.NotNull = true
			}
		}
	}
}

func upsertColumn(tbl *TableSchema, col *ColumnSchema) {
	for i, existing := range tbl.Columns {
		if existing.Name == col.Name {
			tbl.Columns[i] = col
			return
		}
	}
	tbl.Columns = append(tbl.Columns, col)
}

func addOrReplaceConstraint(tbl *TableSchema, cs *ConstraintSchema) {
	for i, existing := range tbl.Constraints {
		if existing.Name != "" && existing.Name == cs.Name {
			tbl.Constraints[i] = cs
			return
		}
	}
	tbl.Constraints = append(tbl.Constraints, cs)
}

func nextAutoConstraintName(tbl *TableSchema, base string) string {
	exists := func(candidate string) bool {
		for _, cs := range tbl.Constraints {
			if cs.Name == candidate {
				return true
			}
		}
		return false
	}
	if !exists(base) {
		return base
	}
	for seq := 1; ; seq++ {
		candidate := fmt.Sprintf("%s%d", base, seq)
		if !exists(candidate) {
			return candidate
		}
	}
}

func (c *SchemaCatalog) applyAlterTable(stmt []sqllex.Token) {
	i := 2
	if sqllex.IsWord(stmt, i, "if") && sqllex.IsWord(stmt, i+1, "exists") {
		i += 2
	}
	if sqllex.IsWord(stmt, i, "only") {
		i++
	}
	ref, nextIdx, ok := sqllex.ReadTableRef(stmt, i)
	if !ok || nextIdx >= len(stmt) {
		return
	}
	tbl := c.ensureTable(ref)
	actions := sqllex.SplitTopLevelComma(stmt[nextIdx:])

	for _, act := range actions {
		if len(act) == 0 {
			continue
		}
		c.applyAlterTableAction(tbl, act)
	}
	syncPrimaryKeyNotNull(tbl)
}

func (c *SchemaCatalog) applyAlterTableAction(tbl *TableSchema, act []sqllex.Token) {
	if applyAlterTableRLS(tbl, act) {
		return
	}
	switch {
	case sqllex.IsWord(act, 0, "add"):
		applyAlterTableAdd(tbl, act[1:])
	case sqllex.IsWord(act, 0, "drop") && sqllex.IsWord(act, 1, "constraint"):
		applyAlterTableDropConstraint(tbl, act[2:])
	case sqllex.IsWord(act, 0, "drop"):
		applyAlterTableDropColumn(tbl, act[1:])
	case sqllex.IsWord(act, 0, "alter") && sqllex.IsWord(act, 1, "constraint"):
		applyAlterTableAlterConstraint(tbl, act[2:])
	case sqllex.IsWord(act, 0, "alter"):
		applyAlterTableAlterColumn(tbl, act[1:])
	case sqllex.IsWord(act, 0, "rename"):
		c.applyAlterTableRename(tbl, act[1:])
	case sqllex.IsWord(act, 0, "set") && sqllex.IsWord(act, 1, "schema"):
		c.applyAlterTableSetSchema(tbl, act[2:])
	}
}

func applyAlterTableRLS(tbl *TableSchema, act []sqllex.Token) bool {
	switch {
	case sqllex.IsWord(act, 0, "enable") && isRowLevelSecurityTail(act[1:]):
		tbl.RLSEnabled = true
		return true
	case sqllex.IsWord(act, 0, "disable") && isRowLevelSecurityTail(act[1:]):
		tbl.RLSEnabled = false
		return true
	case sqllex.IsWord(act, 0, "force") && isRowLevelSecurityTail(act[1:]):
		tbl.RLSForced = true
		return true
	case sqllex.IsWord(act, 0, "no") && sqllex.IsWord(act, 1, "force") && isRowLevelSecurityTail(act[2:]):
		tbl.RLSForced = false
		return true
	default:
		return false
	}
}

func isRowLevelSecurityTail(tokens []sqllex.Token) bool {
	return sqllex.IsWord(tokens, 0, "row") && sqllex.IsWord(tokens, 1, "level") && sqllex.IsWord(tokens, 2, "security")
}

func applyAlterTableAdd(tbl *TableSchema, rest []sqllex.Token) {
	// ADD UNIQUE USING INDEX adopts an existing unique index. Its key is
	// already in the catalog; "unique" is not a new column of type "using".
	if sqllex.IsWord(rest, 0, "unique") && sqllex.IsWord(rest, 1, "using") && sqllex.IsWord(rest, 2, "index") {
		return
	}
	if isTableConstraintStart(rest) {
		if cs := parseTableConstraint(tbl, rest, ""); cs != nil {
			addOrReplaceConstraint(tbl, cs)
		}
		return
	}
	if sqllex.IsWord(rest, 0, "column") {
		rest = rest[1:]
	}
	if sqllex.IsWord(rest, 0, "if") && sqllex.IsWord(rest, 1, "not") && sqllex.IsWord(rest, 2, "exists") {
		rest = rest[3:]
	}
	col, colConstraints := parseColumnDefinition(tbl, rest)
	if col != nil {
		upsertColumn(tbl, col)
		for _, cs := range colConstraints {
			addOrReplaceConstraint(tbl, cs)
		}
	}
}

func applyAlterTableDropConstraint(tbl *TableSchema, tokens []sqllex.Token) {
	idx := 0
	if sqllex.IsWord(tokens, idx, "if") && sqllex.IsWord(tokens, idx+1, "exists") {
		idx += 2
	}
	if idx < len(tokens) && tokens[idx].IsIdent() {
		target := strings.ToLower(tokens[idx].Text)
		var droppedNotNullCols []string
		tbl.Constraints = slices.DeleteFunc(tbl.Constraints, func(cs *ConstraintSchema) bool {
			if cs.Name != target {
				return false
			}
			if cs.Kind == ConstraintNotNull {
				droppedNotNullCols = append(droppedNotNullCols, cs.Columns...)
			}
			return true
		})
		for _, colName := range droppedNotNullCols {
			if col := findColumn(tbl, colName); col != nil {
				col.NotNull = false
			}
		}
	}
}

func applyAlterTableAlterConstraint(tbl *TableSchema, tokens []sqllex.Token) {
	if len(tokens) < 2 || !tokens[0].IsIdent() {
		return
	}
	target := strings.ToLower(tokens[0].Text)
	var cs *ConstraintSchema
	for _, existing := range tbl.Constraints {
		if existing.Name == target {
			cs = existing
			break
		}
	}
	if cs == nil {
		return
	}
	for idx := 1; idx < len(tokens); idx++ {
		if sqllex.IsWord(tokens, idx, "not") && sqllex.IsWord(tokens, idx+1, "enforced") {
			cs.NotEnforced = true
			idx++
		} else if sqllex.IsWord(tokens, idx, "enforced") {
			cs.NotEnforced = false
		}
	}
}

func applyAlterTableDropColumn(tbl *TableSchema, tokens []sqllex.Token) {
	idx := 0
	if sqllex.IsWord(tokens, idx, "column") {
		idx++
	}
	if sqllex.IsWord(tokens, idx, "if") && sqllex.IsWord(tokens, idx+1, "exists") {
		idx += 2
	}
	if idx < len(tokens) && tokens[idx].IsIdent() {
		colName := strings.ToLower(tokens[idx].Text)
		tbl.Columns = slices.DeleteFunc(tbl.Columns, func(col *ColumnSchema) bool {
			return col.Name == colName
		})
		tbl.Constraints = slices.DeleteFunc(tbl.Constraints, func(cs *ConstraintSchema) bool {
			return len(cs.Columns) == 1 && cs.Columns[0] == colName
		})
		for role, grant := range tbl.Grants {
			for priv := range grant.ColPrivs {
				grant.revokePrivilege(priv, []string{colName})
			}
			if grant.isEmpty() {
				delete(tbl.Grants, role)
			}
		}
	}
}

func applyAlterTableAlterColumn(tbl *TableSchema, tokens []sqllex.Token) {
	idx := 0
	if sqllex.IsWord(tokens, idx, "column") {
		idx++
	}
	if idx >= len(tokens) || !tokens[idx].IsIdent() {
		return
	}
	col := findColumn(tbl, strings.ToLower(tokens[idx].Text))
	if col == nil {
		return
	}
	idx++
	if applyAlterColumnNullability(col, tokens, idx) {
		return
	}
	switch {
	case sqllex.IsWord(tokens, idx, "set") && sqllex.IsWord(tokens, idx+1, "default"):
		col.Default = sqllex.FormatTokens(tokens[idx+2:])
	case sqllex.IsWord(tokens, idx, "drop") && sqllex.IsWord(tokens, idx+1, "default"):
		col.Default = ""
	default:
		applyAlterColumnType(col, tokens, idx)
	}
}

func applyAlterColumnNullability(col *ColumnSchema, tokens []sqllex.Token, idx int) bool {
	if !sqllex.IsWord(tokens, idx+1, "not") || !sqllex.IsWord(tokens, idx+2, "null") {
		return false
	}
	if sqllex.IsWord(tokens, idx, "set") {
		col.NotNull = true
		return true
	}
	if sqllex.IsWord(tokens, idx, "drop") {
		col.NotNull = false
		return true
	}
	return false
}

func applyAlterColumnType(col *ColumnSchema, tokens []sqllex.Token, idx int) {
	start := -1
	switch {
	case sqllex.IsWord(tokens, idx, "set") && sqllex.IsWord(tokens, idx+1, "data") && sqllex.IsWord(tokens, idx+2, "type"):
		start = idx + 3
	case sqllex.IsWord(tokens, idx, "type"):
		start = idx + 1
	}
	if start >= 0 {
		if newType, _ := parseDataType(tokens, start, true); newType != "" {
			col.Type = newType
		}
	}
}

func (c *SchemaCatalog) applyAlterTableRename(tbl *TableSchema, tokens []sqllex.Token) {
	if sqllex.IsWord(tokens, 0, "to") && len(tokens) >= 2 && tokens[1].IsIdent() {
		oldKey := tbl.QualifiedName()
		tbl.Name = strings.ToLower(tokens[1].Text)
		newKey := tbl.QualifiedName()
		if oldKey != newKey {
			delete(c.Tables, oldKey)
			c.Tables[newKey] = tbl
			for i, k := range c.tableOrder {
				if k == oldKey {
					c.tableOrder[i] = newKey
					break
				}
			}
		}
		return
	}
	idx := 0
	if sqllex.IsWord(tokens, idx, "column") {
		idx++
	}
	if idx+2 < len(tokens) && tokens[idx].IsIdent() && sqllex.IsWord(tokens, idx+1, "to") && tokens[idx+2].IsIdent() {
		oldName := strings.ToLower(tokens[idx].Text)
		newName := strings.ToLower(tokens[idx+2].Text)
		if col := findColumn(tbl, oldName); col != nil {
			col.Name = newName
		}
	}
}

func (c *SchemaCatalog) applyAlterTableSetSchema(tbl *TableSchema, tokens []sqllex.Token) {
	if len(tokens) < 1 || !tokens[0].IsIdent() {
		return
	}
	oldKey := tbl.QualifiedName()
	tbl.Schema = strings.ToLower(tokens[0].Text)
	newKey := tbl.QualifiedName()
	if oldKey != newKey {
		delete(c.Tables, oldKey)
		c.Tables[newKey] = tbl
		for i, k := range c.tableOrder {
			if k == oldKey {
				c.tableOrder[i] = newKey
				break
			}
		}
	}
}

func findColumn(tbl *TableSchema, name string) *ColumnSchema {
	for _, col := range tbl.Columns {
		if col.Name == name {
			return col
		}
	}
	return nil
}
