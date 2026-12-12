package bootstrap_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

var (
	reCreateRoleStmt      = regexp.MustCompile(`(?i)CREATE\s+ROLE\s+([a-z_][a-z0-9_]*)\s+([^;]+);`)
	reGrantRoleMemberStmt = regexp.MustCompile(`(?i)GRANT\s+([a-z_][a-z0-9_]*)\s+TO\s+([a-z_][a-z0-9_]*)([^;]*);`)
	reGrantDBCreateStmt   = regexp.MustCompile(`(?i)GRANT\s+CREATE\s+ON\s+DATABASE\s+[a-z_][a-z0-9_]*\s+TO\s+([a-z_][a-z0-9_]*)\s*;`)
	reGrantSchemaAllStmt  = regexp.MustCompile(`(?i)GRANT\s+ALL\s+ON\s+SCHEMA\s+public\s+TO\s+([a-z_][a-z0-9_]*)\s*;`)
	reGrantSchemaUseStmt  = regexp.MustCompile(`(?i)GRANT\s+USAGE\s+ON\s+SCHEMA\s+public\s+TO\s+([^;]+);`)
)

func TestDevInitRolesSQLParity(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "dev", "postgres", "init-roles.sql"))
	if err != nil {
		t.Fatalf("read deploy/dev/postgres/init-roles.sql: %v", err)
	}
	sqlText := string(raw)

	specs := dbtest.DefaultRoleSpecs()
	byName := make(map[string]dbtest.RoleSpec, len(specs))
	for _, spec := range specs {
		byName[spec.Name] = spec
	}

	assertInitRolesCreateParity(t, sqlText, byName)
	assertInitRolesMembershipParity(t, sqlText, byName)
	assertInitRolesPrivilegeParity(t, sqlText, byName)
}

func assertInitRolesCreateParity(t *testing.T, sqlText string, want map[string]dbtest.RoleSpec) {
	t.Helper()

	matches := reCreateRoleStmt.FindAllStringSubmatch(sqlText, -1)
	if len(matches) != len(want) {
		t.Fatalf("init-roles.sql defines %d roles, DefaultRoleSpecs defines %d", len(matches), len(want))
	}
	seen := make(map[string]bool, len(matches))
	for _, m := range matches {
		roleName := strings.ToLower(m[1])
		seen[roleName] = true
		spec, ok := want[roleName]
		if !ok {
			t.Fatalf("init-roles.sql defines unexpected role %q not in dbtest.DefaultRoleSpecs()", roleName)
		}
		tokens := uppercaseWords(m[2])
		hasLogin := slices.Contains(tokens, "LOGIN")
		hasNoLogin := slices.Contains(tokens, "NOLOGIN")
		if spec.Login && (!hasLogin || hasNoLogin) {
			t.Fatalf("role %s: expected LOGIN in init-roles.sql, got %q", roleName, m[2])
		}
		if !spec.Login && (!hasNoLogin || hasLogin) {
			t.Fatalf("role %s: expected NOLOGIN in init-roles.sql, got %q", roleName, m[2])
		}
		for _, flagCheck := range []struct {
			required bool
			keyword  string
		}{
			{spec.NoSuperuser, "NOSUPERUSER"},
			{spec.NoBypassRLS, "NOBYPASSRLS"},
			{spec.NoCreateDB, "NOCREATEDB"},
			{spec.NoCreateRole, "NOCREATEROLE"},
		} {
			if flagCheck.required && !slices.Contains(tokens, flagCheck.keyword) {
				t.Fatalf("role %s: init-roles.sql missing required attribute %s in %q", roleName, flagCheck.keyword, m[2])
			}
		}
	}
	for roleName := range want {
		if !seen[roleName] {
			t.Fatalf("role %s from DefaultRoleSpecs() is missing from init-roles.sql", roleName)
		}
	}
}

func assertInitRolesMembershipParity(t *testing.T, sqlText string, want map[string]dbtest.RoleSpec) {
	t.Helper()

	gotGrants := make(map[string][]dbtest.RoleMembershipGrant)
	for _, m := range reGrantRoleMemberStmt.FindAllStringSubmatch(sqlText, -1) {
		parent := strings.ToLower(m[1])
		member := strings.ToLower(m[2])
		tail := strings.ToUpper(strings.Join(strings.Fields(m[3]), " "))
		gotGrants[member] = append(gotGrants[member], dbtest.RoleMembershipGrant{
			Role:         parent,
			InheritFalse: strings.Contains(tail, "WITH INHERIT FALSE"),
		})
	}
	for roleName, spec := range want {
		if !slices.Equal(gotGrants[roleName], spec.GrantMemberships) {
			t.Fatalf("role %s membership grants mismatch: init-roles.sql=%+v, DefaultRoleSpecs=%+v",
				roleName, gotGrants[roleName], spec.GrantMemberships)
		}
	}
}

func assertInitRolesPrivilegeParity(t *testing.T, sqlText string, want map[string]dbtest.RoleSpec) {
	t.Helper()

	gotDBCreate := make(map[string]bool)
	for _, m := range reGrantDBCreateStmt.FindAllStringSubmatch(sqlText, -1) {
		gotDBCreate[strings.ToLower(m[1])] = true
	}
	gotSchemaAll := make(map[string]bool)
	for _, m := range reGrantSchemaAllStmt.FindAllStringSubmatch(sqlText, -1) {
		gotSchemaAll[strings.ToLower(m[1])] = true
	}
	gotSchemaUsage := make(map[string]bool)
	for _, m := range reGrantSchemaUseStmt.FindAllStringSubmatch(sqlText, -1) {
		for item := range strings.SplitSeq(m[1], ",") {
			if trimmed := strings.ToLower(strings.TrimSpace(item)); trimmed != "" {
				gotSchemaUsage[trimmed] = true
			}
		}
	}

	for roleName, spec := range want {
		if gotDBCreate[roleName] != spec.DatabaseCreate {
			t.Fatalf("role %s CREATE ON DATABASE mismatch: init-roles.sql=%t, DefaultRoleSpecs=%t",
				roleName, gotDBCreate[roleName], spec.DatabaseCreate)
		}
		if gotSchemaAll[roleName] != spec.SchemaPublicAll {
			t.Fatalf("role %s ALL ON SCHEMA public mismatch: init-roles.sql=%t, DefaultRoleSpecs=%t",
				roleName, gotSchemaAll[roleName], spec.SchemaPublicAll)
		}
		if gotSchemaUsage[roleName] != spec.SchemaPublicUsage {
			t.Fatalf("role %s USAGE ON SCHEMA public mismatch: init-roles.sql=%t, DefaultRoleSpecs=%t",
				roleName, gotSchemaUsage[roleName], spec.SchemaPublicUsage)
		}
	}
}

func uppercaseWords(s string) []string {
	fields := strings.Fields(s)
	out := make([]string, len(fields))
	for i, f := range fields {
		out[i] = strings.ToUpper(f)
	}
	return out
}
