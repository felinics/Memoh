package main

import (
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

// IndexSchema describes a CREATE [UNIQUE] INDEX statement on a table.
type IndexSchema struct {
	Name        string
	Unique      bool
	Method      string
	Expressions []string
	Include     []string
	Where       string
}

// TriggerSchema describes a CREATE [CONSTRAINT] TRIGGER on a table.
type TriggerSchema struct {
	Name         string
	IsConstraint bool
	Timing       string
	Events       []string
	Deferrable   string
	ForEach      string
	When         string
	Function     string
}

// PolicySchema describes a PostgreSQL RLS policy on a table.
type PolicySchema struct {
	Name       string
	Permissive string
	Command    string
	Roles      []string
	UsingExpr  string
	CheckExpr  string
}

func (c *SchemaCatalog) applyCreate(stmt []sqllex.Token) error {
	i := 1
	if sqllex.IsWord(stmt, i, "or") && sqllex.IsWord(stmt, i+1, "replace") {
		i += 2
	}

	if sqllex.IsWord(stmt, i, "unlogged") && sqllex.IsWord(stmt, i+1, "table") {
		c.applyCreateTable(stmt, i+2)
		return nil
	}
	if sqllex.IsWord(stmt, i, "table") {
		c.applyCreateTable(stmt, i+1)
		return nil
	}

	if sqllex.IsWord(stmt, i, "unique") && sqllex.IsWord(stmt, i+1, "index") {
		c.applyCreateIndex(stmt, i+2, true)
		return nil
	}
	if sqllex.IsWord(stmt, i, "index") {
		c.applyCreateIndex(stmt, i+1, false)
		return nil
	}

	if sqllex.IsWord(stmt, i, "constraint") && sqllex.IsWord(stmt, i+1, "trigger") {
		c.applyCreateTrigger(stmt, i+2, true)
		return nil
	}
	if sqllex.IsWord(stmt, i, "trigger") {
		c.applyCreateTrigger(stmt, i+1, false)
		return nil
	}

	if sqllex.IsWord(stmt, i, "policy") {
		c.applyCreatePolicy(stmt, i+1)
		return nil
	}

	return nil
}

func (c *SchemaCatalog) applyCreateIndex(stmt []sqllex.Token, idx int, unique bool) {
	idxName, ref, method, parenIdx, ok := parseCreateIndexHeader(stmt, idx)
	if !ok {
		return
	}
	closeIdx := sqllex.FindMatchingParen(stmt, parenIdx)
	if closeIdx < 0 {
		return
	}
	exprItems := sqllex.SplitTopLevelComma(stmt[parenIdx+1 : closeIdx])
	exprs := make([]string, 0, len(exprItems))
	for _, item := range exprItems {
		if len(item) > 0 {
			exprs = append(exprs, sqllex.FormatTokens(item))
		}
	}
	includeCols, whereExpr := parseCreateIndexTail(stmt, closeIdx+1)
	upsertIndex(c.ensureTable(ref), &IndexSchema{
		Name:        idxName,
		Unique:      unique,
		Method:      method,
		Expressions: exprs,
		Include:     includeCols,
		Where:       whereExpr,
	})
}

func parseCreateIndexHeader(stmt []sqllex.Token, idx int) (string, sqllex.TableRef, string, int, bool) {
	if sqllex.IsWord(stmt, idx, "concurrently") {
		idx++
	}
	if sqllex.IsWord(stmt, idx, "if") && sqllex.IsWord(stmt, idx+1, "not") && sqllex.IsWord(stmt, idx+2, "exists") {
		idx += 3
	}
	if idx >= len(stmt) || !stmt[idx].IsIdent() || !sqllex.IsWord(stmt, idx+1, "on") {
		return "", sqllex.TableRef{}, "", 0, false
	}
	idxName := strings.ToLower(stmt[idx].Text)
	idx += 2
	if sqllex.IsWord(stmt, idx, "only") {
		idx++
	}
	ref, nextIdx, ok := sqllex.ReadTableRef(stmt, idx)
	if !ok {
		return "", sqllex.TableRef{}, "", 0, false
	}
	idx = nextIdx
	method := "btree"
	if sqllex.IsWord(stmt, idx, "using") && idx+1 < len(stmt) && stmt[idx+1].IsIdent() {
		method = strings.ToLower(stmt[idx+1].Text)
		idx += 2
	}
	if idx >= len(stmt) || stmt[idx].Text != "(" {
		return "", sqllex.TableRef{}, "", 0, false
	}
	return idxName, ref, method, idx, true
}

func parseCreateIndexTail(stmt []sqllex.Token, idx int) ([]string, string) {
	var includeCols []string
	if sqllex.IsWord(stmt, idx, "include") && idx+1 < len(stmt) && stmt[idx+1].Text == "(" {
		if incClose := sqllex.FindMatchingParen(stmt, idx+1); incClose > idx+1 {
			includeCols = sqllex.ParseIdentList(stmt[idx+2 : incClose])
			idx = incClose + 1
		}
	}
	for idx < len(stmt) {
		if sqllex.IsWord(stmt, idx, "where") {
			return includeCols, sqllex.FormatTokens(stmt[idx+1:])
		}
		idx++
	}
	return includeCols, ""
}

func upsertIndex(tbl *TableSchema, entry *IndexSchema) {
	for i, existing := range tbl.Indexes {
		if existing.Name == entry.Name {
			tbl.Indexes[i] = entry
			return
		}
	}
	tbl.Indexes = append(tbl.Indexes, entry)
}

func (c *SchemaCatalog) applyCreateTrigger(stmt []sqllex.Token, idx int, isConstraint bool) {
	if idx >= len(stmt) || !stmt[idx].IsIdent() {
		return
	}
	trgName := strings.ToLower(stmt[idx].Text)
	idx++

	timing, idx := parseTriggerTiming(stmt, idx)
	events, idx := parseTriggerEvents(stmt, idx)
	if !sqllex.IsWord(stmt, idx, "on") {
		return
	}
	ref, nextIdx, ok := sqllex.ReadTableRef(stmt, idx+1)
	if !ok {
		return
	}

	deferrable, forEach, whenExpr, fnCall := parseTriggerOptions(stmt, nextIdx)
	upsertTrigger(c.ensureTable(ref), &TriggerSchema{
		Name:         trgName,
		IsConstraint: isConstraint,
		Timing:       timing,
		Events:       events,
		Deferrable:   deferrable,
		ForEach:      forEach,
		When:         whenExpr,
		Function:     fnCall,
	})
}

func parseTriggerTiming(stmt []sqllex.Token, idx int) (string, int) {
	switch {
	case sqllex.IsWord(stmt, idx, "before") || sqllex.IsWord(stmt, idx, "after"):
		return strings.ToUpper(stmt[idx].Text), idx + 1
	case sqllex.IsWord(stmt, idx, "instead") && sqllex.IsWord(stmt, idx+1, "of"):
		return "INSTEAD OF", idx + 2
	default:
		return "", idx
	}
}

func parseTriggerEvents(stmt []sqllex.Token, idx int) ([]string, int) {
	var events []string
	for idx < len(stmt) && !sqllex.IsWord(stmt, idx, "on") {
		if sqllex.IsWord(stmt, idx, "or") {
			idx++
			continue
		}
		if sqllex.IsWord(stmt, idx, "update") && sqllex.IsWord(stmt, idx+1, "of") {
			idx += 2
			var cols []string
			for idx < len(stmt) && !sqllex.IsWord(stmt, idx, "or") && !sqllex.IsWord(stmt, idx, "on") {
				if stmt[idx].IsIdent() {
					cols = append(cols, strings.ToLower(stmt[idx].Text))
				}
				idx++
			}
			events = append(events, "UPDATE OF "+strings.Join(cols, ", "))
			continue
		}
		if stmt[idx].IsIdent() {
			events = append(events, strings.ToUpper(stmt[idx].Text))
		}
		idx++
	}
	return events, idx
}

func parseTriggerOptions(stmt []sqllex.Token, idx int) (string, string, string, string) {
	var deferParts []string
	forEach := "FOR EACH STATEMENT"
	var whenExpr, fnCall string
	for idx < len(stmt) {
		if part, nextIdx, ok := parseTriggerDeferrable(stmt, idx); ok {
			deferParts = append(deferParts, part)
			idx = nextIdx
			continue
		}
		switch {
		case sqllex.IsWord(stmt, idx, "from"):
			idx = skipOptionalTableRef(stmt, idx+1)
		case sqllex.IsWord(stmt, idx, "for"):
			forEach, idx = parseTriggerForEach(stmt, idx+1, forEach)
		case sqllex.IsWord(stmt, idx, "when") && idx+1 < len(stmt) && stmt[idx+1].Text == "(":
			whenExpr, idx = parseParenBodyOrAdvance(stmt, idx)
		case sqllex.IsWord(stmt, idx, "execute") && (sqllex.IsWord(stmt, idx+1, "function") || sqllex.IsWord(stmt, idx+1, "procedure")):
			fnCall = sqllex.FormatTokens(stmt[idx+2:])
			idx = len(stmt)
		default:
			idx++
		}
	}
	return strings.Join(deferParts, " "), forEach, whenExpr, fnCall
}

func skipOptionalTableRef(stmt []sqllex.Token, idx int) int {
	if _, afterRef, hasRef := sqllex.ReadTableRef(stmt, idx); hasRef {
		return afterRef
	}
	return idx + 1
}

func parseTriggerDeferrable(stmt []sqllex.Token, idx int) (string, int, bool) {
	switch {
	case sqllex.IsWord(stmt, idx, "not") && sqllex.IsWord(stmt, idx+1, "deferrable"):
		return "NOT DEFERRABLE", idx + 2, true
	case sqllex.IsWord(stmt, idx, "deferrable"):
		return "DEFERRABLE", idx + 1, true
	case sqllex.IsWord(stmt, idx, "initially") && (sqllex.IsWord(stmt, idx+1, "deferred") || sqllex.IsWord(stmt, idx+1, "immediate")):
		return "INITIALLY " + strings.ToUpper(stmt[idx+1].Text), idx + 2, true
	default:
		return "", idx, false
	}
}

func parseTriggerForEach(stmt []sqllex.Token, idx int, fallback string) (string, int) {
	if sqllex.IsWord(stmt, idx, "each") {
		idx++
	}
	if sqllex.IsWord(stmt, idx, "row") || sqllex.IsWord(stmt, idx, "statement") {
		return "FOR EACH " + strings.ToUpper(stmt[idx].Text), idx + 1
	}
	return fallback, idx
}

func parseParenBodyOrAdvance(stmt []sqllex.Token, idx int) (string, int) {
	if closeIdx := sqllex.FindMatchingParen(stmt, idx+1); closeIdx > idx+1 {
		return sqllex.FormatTokens(stmt[idx+2 : closeIdx]), closeIdx + 1
	}
	return "", idx + 1
}

func upsertTrigger(tbl *TableSchema, entry *TriggerSchema) {
	for i, existing := range tbl.Triggers {
		if existing.Name == entry.Name {
			tbl.Triggers[i] = entry
			return
		}
	}
	tbl.Triggers = append(tbl.Triggers, entry)
}

func (c *SchemaCatalog) applyCreatePolicy(stmt []sqllex.Token, idx int) {
	if idx >= len(stmt) || !stmt[idx].IsIdent() {
		return
	}
	polName := strings.ToLower(stmt[idx].Text)
	idx++
	if !sqllex.IsWord(stmt, idx, "on") {
		return
	}
	idx++
	ref, nextIdx, ok := sqllex.ReadTableRef(stmt, idx)
	if !ok {
		return
	}
	idx = nextIdx

	entry := parsePolicyDefinition(polName, stmt[idx:])
	upsertPolicy(c.ensureTable(ref), entry)
}

func parsePolicyDefinition(polName string, tokens []sqllex.Token) *PolicySchema {
	policy := &PolicySchema{
		Name:       polName,
		Permissive: "PERMISSIVE",
		Command:    privAll,
	}
	for idx := 0; idx < len(tokens); {
		idx = applyPolicyTokenClause(policy, tokens, idx)
	}
	if len(policy.Roles) == 0 {
		policy.Roles = []string{"PUBLIC"}
	} else {
		slices.Sort(policy.Roles)
	}
	return policy
}

func applyPolicyTokenClause(policy *PolicySchema, tokens []sqllex.Token, idx int) int {
	switch {
	case sqllex.IsWord(tokens, idx, "as") && isPolicyPermissiveness(tokens, idx+1):
		policy.Permissive = strings.ToUpper(tokens[idx+1].Text)
		return idx + 2
	case sqllex.IsWord(tokens, idx, "for") && idx+1 < len(tokens) && tokens[idx+1].IsIdent():
		policy.Command = strings.ToUpper(tokens[idx+1].Text)
		return idx + 2
	case sqllex.IsWord(tokens, idx, "to"):
		var nextIdx int
		policy.Roles, nextIdx = parsePolicyRoles(tokens, idx+1)
		return nextIdx
	case sqllex.IsWord(tokens, idx, "using") && hasParenAfter(tokens, idx):
		var nextIdx int
		policy.UsingExpr, nextIdx = parseParenBodyOrAdvance(tokens, idx)
		return nextIdx
	case sqllex.IsWord(tokens, idx, "with") && sqllex.IsWord(tokens, idx+1, kwCheck) && hasParenAfter(tokens, idx+1):
		var nextIdx int
		policy.CheckExpr, nextIdx = parseParenBodyOrAdvance(tokens, idx+1)
		return nextIdx
	default:
		return idx + 1
	}
}

func isPolicyPermissiveness(tokens []sqllex.Token, idx int) bool {
	return sqllex.IsWord(tokens, idx, "permissive") || sqllex.IsWord(tokens, idx, "restrictive")
}

func hasParenAfter(tokens []sqllex.Token, idx int) bool {
	return idx+1 < len(tokens) && tokens[idx+1].Text == "("
}

func parsePolicyRoles(tokens []sqllex.Token, idx int) ([]string, int) {
	var roles []string
	for idx < len(tokens) {
		if sqllex.IsWord(tokens, idx, "using") || (sqllex.IsWord(tokens, idx, "with") && sqllex.IsWord(tokens, idx+1, kwCheck)) {
			break
		}
		if tokens[idx].IsIdent() {
			roles = append(roles, strings.ToLower(tokens[idx].Text))
		}
		idx++
	}
	return roles, idx
}

func upsertPolicy(tbl *TableSchema, entry *PolicySchema) {
	for i, existing := range tbl.Policies {
		if existing.Name == entry.Name {
			tbl.Policies[i] = entry
			return
		}
	}
	tbl.Policies = append(tbl.Policies, entry)
}

func (c *SchemaCatalog) applyDrop(stmt []sqllex.Token) {
	i := 1
	switch {
	case sqllex.IsWord(stmt, i, "table"):
		c.applyDropTables(stmt[i+1:])
	case sqllex.IsWord(stmt, i, "index"):
		c.applyDropIndex(stmt[i+1:])
	case sqllex.IsWord(stmt, i, "policy"):
		c.applyDropTableChild(stmt[i+1:], func(tbl *TableSchema, name string) {
			tbl.Policies = slices.DeleteFunc(tbl.Policies, func(p *PolicySchema) bool { return p.Name == name })
		})
	case sqllex.IsWord(stmt, i, "trigger"):
		c.applyDropTableChild(stmt[i+1:], func(tbl *TableSchema, name string) {
			tbl.Triggers = slices.DeleteFunc(tbl.Triggers, func(t *TriggerSchema) bool { return t.Name == name })
		})
	}
}

func (c *SchemaCatalog) applyDropTables(tokens []sqllex.Token) {
	i := 0
	if sqllex.IsWord(tokens, i, "if") && sqllex.IsWord(tokens, i+1, "exists") {
		i += 2
	}
	for i < len(tokens) {
		if sqllex.IsWord(tokens, i, "cascade") || sqllex.IsWord(tokens, i, "restrict") {
			break
		}
		if tokens[i].Text == "," {
			i++
			continue
		}
		ref, nextIdx, ok := sqllex.ReadTableRef(tokens, i)
		if !ok {
			break
		}
		key := ref.QualifiedKey()
		if dropped := c.Tables[key]; dropped != nil && dropped.PartitionParentID != "" {
			if parent := c.Tables[dropped.PartitionParentID]; parent != nil {
				parent.Partitions = slices.DeleteFunc(parent.Partitions, func(p PartitionChild) bool {
					return p.Schema == dropped.Schema && p.Name == dropped.Name
				})
			}
		}
		delete(c.Tables, key)
		c.tableOrder = slices.DeleteFunc(c.tableOrder, func(k string) bool { return k == key })
		i = nextIdx
	}
}

func (c *SchemaCatalog) applyDropIndex(tokens []sqllex.Token) {
	i := 0
	if sqllex.IsWord(tokens, i, "concurrently") {
		i++
	}
	if sqllex.IsWord(tokens, i, "if") && sqllex.IsWord(tokens, i+1, "exists") {
		i += 2
	}
	ref, _, ok := sqllex.ReadTableRef(tokens, i)
	if !ok {
		return
	}
	for _, tbl := range c.Tables {
		if ref.Schema != "" && tbl.Schema != ref.NormSchema() {
			continue
		}
		tbl.Indexes = slices.DeleteFunc(tbl.Indexes, func(ix *IndexSchema) bool {
			return ix.Name == ref.Table
		})
	}
}

func (c *SchemaCatalog) applyDropTableChild(tokens []sqllex.Token, removeFn func(tbl *TableSchema, name string)) {
	i := 0
	if sqllex.IsWord(tokens, i, "if") && sqllex.IsWord(tokens, i+1, "exists") {
		i += 2
	}
	if i >= len(tokens) || !tokens[i].IsIdent() {
		return
	}
	name := strings.ToLower(tokens[i].Text)
	if !sqllex.IsWord(tokens, i+1, "on") {
		return
	}
	ref, _, ok := sqllex.ReadTableRef(tokens, i+2)
	if !ok {
		return
	}
	if tbl := c.Tables[ref.QualifiedKey()]; tbl != nil {
		removeFn(tbl, name)
	}
}
