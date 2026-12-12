package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

var canonicalSQLPrivileges = []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", privTrigger}

// RoleGrant accumulates table-level and column-level SQL privileges granted to a database role.
type RoleGrant struct {
	Role       string
	TablePrivs map[string]bool
	ColPrivs   map[string]map[string]bool
}

type parsedPriv struct {
	name string
	cols []string
}

func newRoleGrant(role string) *RoleGrant {
	return &RoleGrant{
		Role:       role,
		TablePrivs: make(map[string]bool),
		ColPrivs:   make(map[string]map[string]bool),
	}
}

// FormatPrivileges renders privileges in canonical SQL order.
func (g *RoleGrant) FormatPrivileges() string {
	seen := make(map[string]bool, len(canonicalSQLPrivileges))
	var parts []string

	appendPriv := func(p string) {
		seen[p] = true
		if g.TablePrivs[p] {
			parts = append(parts, p)
			return
		}
		if colSet := g.ColPrivs[p]; len(colSet) > 0 {
			cols := make([]string, 0, len(colSet))
			for col := range colSet {
				cols = append(cols, col)
			}
			slices.Sort(cols)
			parts = append(parts, fmt.Sprintf("%s (%s)", p, strings.Join(cols, ", ")))
		}
	}

	for _, p := range canonicalSQLPrivileges {
		appendPriv(p)
	}

	var extra []string
	for p := range g.TablePrivs {
		if !seen[p] {
			extra = append(extra, p)
		}
	}
	for p := range g.ColPrivs {
		if !seen[p] && !slices.Contains(extra, p) {
			extra = append(extra, p)
		}
	}
	slices.Sort(extra)
	for _, p := range extra {
		appendPriv(p)
	}
	return strings.Join(parts, ", ")
}

func (g *RoleGrant) addPrivilege(priv string, cols []string) {
	priv = strings.ToUpper(priv)
	if priv == privAll || priv == "ALL PRIVILEGES" {
		for _, p := range canonicalSQLPrivileges {
			g.TablePrivs[p] = true
			delete(g.ColPrivs, p)
		}
		return
	}
	if len(cols) == 0 {
		g.TablePrivs[priv] = true
		delete(g.ColPrivs, priv)
		return
	}
	if g.TablePrivs[priv] {
		return
	}
	if g.ColPrivs[priv] == nil {
		g.ColPrivs[priv] = make(map[string]bool)
	}
	for _, c := range cols {
		g.ColPrivs[priv][c] = true
	}
}

func (g *RoleGrant) revokePrivilege(priv string, cols []string) {
	priv = strings.ToUpper(priv)
	if priv == privAll || priv == "ALL PRIVILEGES" {
		clear(g.TablePrivs)
		clear(g.ColPrivs)
		return
	}
	if len(cols) == 0 {
		delete(g.TablePrivs, priv)
		delete(g.ColPrivs, priv)
		return
	}
	if set := g.ColPrivs[priv]; set != nil {
		for _, c := range cols {
			delete(set, c)
		}
		if len(set) == 0 {
			delete(g.ColPrivs, priv)
		}
	}
}

func (g *RoleGrant) isEmpty() bool {
	return len(g.TablePrivs) == 0 && len(g.ColPrivs) == 0
}

func (c *SchemaCatalog) applyGrantOrRevoke(stmt []sqllex.Token, isRevoke bool) {
	i := 1
	if isRevoke && sqllex.IsWord(stmt, i, "grant") && sqllex.IsWord(stmt, i+1, "option") && sqllex.IsWord(stmt, i+2, "for") {
		i += 3
	}
	onIdx := findTopLevelWordIndex(stmt, i, "on")
	if onIdx < 0 {
		return
	}
	privs := parseGrantPrivs(stmt[i:onIdx])
	if len(privs) == 0 {
		return
	}

	idx, ok := advancePastGrantTableObject(stmt, onIdx+1)
	if !ok {
		return
	}

	targetKeyword := "to"
	if isRevoke {
		targetKeyword = "from"
	}
	toIdx := findTopLevelWordIndex(stmt, idx, targetKeyword)
	if toIdx < 0 {
		return
	}

	targets := parseGrantTableTargets(stmt[idx:toIdx])
	roles := parseGrantRoles(stmt[toIdx+1:])
	c.applyPrivilegesToTables(targets, roles, privs, isRevoke)
}

func findTopLevelWordIndex(stmt []sqllex.Token, start int, wantLower string) int {
	for k := start; k < len(stmt); k++ {
		if sqllex.IsWord(stmt, k, wantLower) {
			return k
		}
	}
	return -1
}

func parseGrantPrivs(tokens []sqllex.Token) []parsedPriv {
	var privs []parsedPriv
	for _, item := range sqllex.SplitTopLevelComma(tokens) {
		if len(item) == 0 {
			continue
		}
		if sqllex.IsWord(item, 0, "all") {
			privs = append(privs, parsedPriv{name: privAll})
			continue
		}
		if !item[0].IsIdent() {
			continue
		}
		pName := strings.ToUpper(item[0].Text)
		var cols []string
		if len(item) >= 2 && item[1].Text == "(" {
			if closeIdx := sqllex.FindMatchingParen(item, 1); closeIdx > 1 {
				cols = sqllex.ParseIdentList(item[2:closeIdx])
			}
		}
		privs = append(privs, parsedPriv{name: pName, cols: cols})
	}
	return privs
}

func advancePastGrantTableObject(stmt []sqllex.Token, idx int) (int, bool) {
	if idx >= len(stmt) || stmt[idx].Kind != sqllex.KindWord {
		return idx, true
	}
	switch strings.ToLower(stmt[idx].Text) {
	case "schema", "sequence", "function", "procedure", "database", "role", "type", "domain", "tablespace", "language":
		return idx, false
	case "all":
		if sqllex.IsWord(stmt, idx+1, "sequences") || sqllex.IsWord(stmt, idx+1, "functions") || sqllex.IsWord(stmt, idx+1, "procedures") {
			return idx, false
		}
	case "table":
		idx++
	}
	return idx, true
}

func parseGrantTableTargets(tokens []sqllex.Token) []sqllex.TableRef {
	var targets []sqllex.TableRef
	for _, item := range sqllex.SplitTopLevelComma(tokens) {
		if ref, _, ok := sqllex.ReadTableRef(item, 0); ok {
			targets = append(targets, ref)
		}
	}
	return targets
}

func parseGrantRoles(tokens []sqllex.Token) []string {
	var roles []string
	for _, item := range sqllex.SplitTopLevelComma(tokens) {
		if len(item) == 0 {
			continue
		}
		if sqllex.IsWord(item, 0, "with") || sqllex.IsWord(item, 0, "cascade") || sqllex.IsWord(item, 0, "restrict") {
			break
		}
		if item[0].IsIdent() {
			roles = append(roles, strings.ToLower(item[0].Text))
		}
	}
	return roles
}

func (c *SchemaCatalog) applyPrivilegesToTables(targets []sqllex.TableRef, roles []string, privs []parsedPriv, isRevoke bool) {
	for _, ref := range targets {
		tbl := c.Tables[ref.QualifiedKey()]
		if tbl == nil {
			continue
		}
		for _, role := range roles {
			applyPrivilegesToRole(tbl, role, privs, isRevoke)
		}
	}
}

func applyPrivilegesToRole(tbl *TableSchema, role string, privs []parsedPriv, isRevoke bool) {
	grant := tbl.Grants[role]
	if grant == nil {
		if isRevoke {
			return
		}
		grant = newRoleGrant(role)
		tbl.Grants[role] = grant
	}
	for _, p := range privs {
		if isRevoke {
			grant.revokePrivilege(p.name, p.cols)
		} else {
			grant.addPrivilege(p.name, p.cols)
		}
	}
	if grant.isEmpty() {
		delete(tbl.Grants, role)
	}
}
