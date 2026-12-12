package main

import (
	"fmt"

	pg_query "github.com/pganalyze/pg_query_go/v18"
)

const (
	checkCodeRLSInitPlan             = "check_rls_initplan"
	allowBareCurrentSettingDirective = "migrationlint:allow-bare-current-setting"
)

func checkMigrationRLSInitPlanAST(stmts []parsedMigrationStmt, displayPath string) []Violation {
	var violations []Violation
	for _, s := range stmts {
		if s.node == nil || hasWhitelistDirective(s.comments, allowBareCurrentSettingDirective) {
			continue
		}
		if cp := s.node.GetCreatePolicyStmt(); cp != nil {
			violations = append(violations, checkPolicyClausesInitPlan(cp.GetPolicyName(), cp.GetQual(), cp.GetWithCheck(), displayPath, s.dynamic)...)
			continue
		}
		if ap := s.node.GetAlterPolicyStmt(); ap != nil {
			violations = append(violations, checkPolicyClausesInitPlan(ap.GetPolicyName(), ap.GetQual(), ap.GetWithCheck(), displayPath, s.dynamic)...)
		}
	}
	return violations
}

func checkPolicyClausesInitPlan(policyName string, qual, withCheck *pg_query.Node, displayPath string, dynamic bool) []Violation {
	if policyName == "" {
		policyName = "<unnamed>"
	}
	var violations []Violation
	if qual != nil {
		violations = append(violations, checkPolicyExprInitPlanAST(qual, policyName, "USING", displayPath, dynamic, false)...)
	}
	if withCheck != nil {
		violations = append(violations, checkPolicyExprInitPlanAST(withCheck, policyName, "WITH CHECK", displayPath, dynamic, false)...)
	}
	return violations
}

func checkPolicyExprInitPlanAST(
	expr *pg_query.Node,
	policyName, clause, displayPath string,
	dynamic, insideScalarInitPlan bool,
) []Violation {
	var violations []Violation
	walkAST(expr, func(n any) bool {
		switch v := n.(type) {
		case *pg_query.SubLink:
			childInInitPlan := isScalarInitPlanSubLink(v)
			violations = append(violations, checkPolicyExprInitPlanAST(v.GetTestexpr(), policyName, clause, displayPath, dynamic, insideScalarInitPlan)...)
			violations = append(violations, checkPolicyExprInitPlanAST(v.GetSubselect(), policyName, clause, displayPath, dynamic, childInInitPlan)...)
			return false
		case *pg_query.FuncCall:
			schema, name := funcCallParts(v)
			if (schema == "" || schema == schemaPGCatalog) && name == "current_setting" && !insideScalarInitPlan {
				scope := "policy"
				if dynamic {
					scope = "dynamic policy"
				}
				violations = append(violations, Violation{
					Check: checkCodeRLSInitPlan,
					File:  displayPath,
					Message: fmt.Sprintf(
						"%s %q %s clause calls current_setting(...) outside a scalar (SELECT ...) InitPlan subquery (wrap in (SELECT ...) or annotate with \"-- %s <reason>\")",
						scope, policyName, clause, allowBareCurrentSettingDirective,
					),
				})
			}
		}
		return true
	})
	return violations
}

func isScalarInitPlanSubLink(sl *pg_query.SubLink) bool {
	if sl.GetSubLinkType() != pg_query.SubLinkType_EXPR_SUBLINK {
		return false
	}
	sel := sl.GetSubselect().GetSelectStmt()
	if sel == nil {
		return false
	}
	return sel.GetOp() == pg_query.SetOperation_SETOP_NONE && len(sel.GetFromClause()) == 0
}
