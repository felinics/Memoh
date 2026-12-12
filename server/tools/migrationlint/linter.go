// Package main implements the Memoh 2.0 SQL migration and cross-domain query boundary linter.
package main

import (
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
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

func checkWildcardRowSerialization(sqlText, displayPath string) []Violation {
	sanitized := sqllex.SanitizeKeepDollarBodies(sqlText)
	found := reWildcardRowJSON.FindAllString(sanitized, -1)
	if len(found) == 0 {
		return nil
	}
	var violations []Violation
	for _, expr := range found {
		violations = append(violations, Violation{
			Check:   "check3_no_wildcard_row_json",
			File:    displayPath,
			Message: fmt.Sprintf("wildcard row serialization %q is forbidden; project explicit column lists in RETURNING", strings.TrimSpace(expr)),
		})
	}
	return violations
}
