// Package main implements the Memoh 2.0 SQL migration and cross-domain query boundary linter.
package main

import (
	"fmt"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"
)

// Violation represents a single SQL migration or query lint error.
type Violation struct {
	Check   string
	File    string
	Message string
}

func (v Violation) String() string {
	return fmt.Sprintf("[%s] %s: %s", v.Check, v.File, v.Message)
}

// Lint runs all migration and domain query checks across migrationsDir and domainsDir.
func Lint(migrationsDir, domainsDir string, cfg Config) ([]Violation, error) {
	var all []Violation

	if migrationsDir != "" {
		migViolations, err := LintMigrations(migrationsDir, cfg)
		if err != nil {
			return nil, err
		}
		all = append(all, migViolations...)
	}

	if domainsDir != "" {
		domViolations, err := LintDomains(domainsDir, cfg)
		if err != nil {
			return nil, err
		}
		all = append(all, domViolations...)
	}

	return all, nil
}

func checkWildcardRowSerializationAST(stmt *pg_query.Node, displayPath string) []Violation {
	var violations []Violation
	walkAST(stmt, func(n any) bool {
		fc, ok := n.(*pg_query.FuncCall)
		if !ok || len(fc.GetArgs()) != 1 {
			return true
		}
		schema, name := funcCallParts(fc)
		if (schema != "" && schema != schemaPGCatalog) || (name != "to_jsonb" && name != "row_to_json") {
			return true
		}
		if label, ok := matchWildcardOldNewArg(fc.GetArgs()[0]); ok {
			violations = append(violations, Violation{
				Check:   "check3_no_wildcard_row_json",
				File:    displayPath,
				Message: fmt.Sprintf("wildcard row serialization %q is forbidden; project explicit column lists in RETURNING", name+"("+label+")"),
			})
		}
		return true
	})
	return violations
}

func matchWildcardOldNewArg(arg *pg_query.Node) (string, bool) {
	cr := arg.GetColumnRef()
	if cr == nil {
		return "", false
	}
	fields := cr.GetFields()
	if len(fields) == 1 {
		if s := fields[0].GetString_(); s != nil {
			lower := strings.ToLower(s.GetSval())
			if lower == "old" || lower == "new" {
				return strings.ToUpper(lower), true
			}
		}
		return "", false
	}
	if len(fields) == 2 && fields[1].GetAStar() != nil {
		if s := fields[0].GetString_(); s != nil {
			lower := strings.ToLower(s.GetSval())
			if lower == "old" || lower == "new" {
				return strings.ToUpper(lower) + ".*", true
			}
		}
	}
	return "", false
}
