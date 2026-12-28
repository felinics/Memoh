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
	reExecuteFormatSQL    = regexp.MustCompile(`(?is)EXECUTE\s+format\(\s*'([^']+)'[^;]*;`)
	reCreateRoleStmt      = regexp.MustCompile(`(?i)CREATE\s+ROLE\s+([a-z_][a-z0-9_]*)\s+([^;]+);`)
	reGrantRoleMemberStmt = regexp.MustCompile(`(?i)GRANT\s+([a-z_][a-z0-9_]*)\s+TO\s+([a-z_][a-z0-9_]*)([^;]*);`)
	reGrantDBCreateStmt   = regexp.MustCompile(`(?i)GRANT\s+(?:CONNECT\s*,\s*)?CREATE\s+ON\s+DATABASE\s+(?:[a-z_][a-z0-9_]*|%I)\s+TO\s+([a-z_][a-z0-9_]*)\s*;`)
	reGrantSchemaAllStmt  = regexp.MustCompile(`(?i)GRANT\s+ALL\s+ON\s+SCHEMA\s+public\s+TO\s+([a-z_][a-z0-9_]*)\s*;`)
	reGrantSchemaUseStmt  = regexp.MustCompile(`(?i)GRANT\s+USAGE\s+ON\s+SCHEMA\s+public\s+TO\s+([^;]+);`)
)

func TestDevInitRolesSQLParity(t *testing.T) {
	t.Parallel()

	assertInitRolesFileParity(t, filepath.Join("..", "..", "deploy", "dev", "postgres", "init-roles.sql"), dbtest.DefaultRoleSpecs())
}

func TestDeployInitRolesShParity(t *testing.T) {
	t.Parallel()

	shPath := filepath.Join("..", "..", "deploy", "postgres", "init-roles.sh")
	info, err := os.Stat(shPath)
	if err != nil {
		t.Fatalf("stat %s: %v", shPath, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("%s must be executable (mode=%o)", shPath, info.Mode())
	}
	assertInitRolesFileParity(t, shPath, dbtest.DefaultRoleSpecs())
}

func TestAgentEventsInitRolesSQLParity(t *testing.T) {
	t.Parallel()

	assertInitRolesFileParity(t, filepath.Join("..", "db", "agentevents", "roles", "init-roles.sql"), dbtest.AgentEventsRoleSpecs())
}

func TestDeployAgentEventsInitRolesShParity(t *testing.T) {
	t.Parallel()

	shPath := filepath.Join("..", "..", "deploy", "postgres", "init-agent-events-roles.sh")
	info, err := os.Stat(shPath)
	if err != nil {
		t.Fatalf("stat %s: %v", shPath, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("%s must be executable (mode=%o)", shPath, info.Mode())
	}
	assertInitRolesFileParity(t, shPath, dbtest.AgentEventsRoleSpecs())
}

func assertInitRolesFileParity(t *testing.T, scriptPath string, specs []dbtest.RoleSpec) {
	t.Helper()

	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read %s: %v", scriptPath, err)
	}
	sqlText := reExecuteFormatSQL.ReplaceAllString(string(raw), "$1;")

	byName := make(map[string]dbtest.RoleSpec, len(specs))
	for _, spec := range specs {
		byName[spec.Name] = spec
	}

	assertInitRolesCreateParity(t, scriptPath, sqlText, byName)
	assertInitRolesMembershipParity(t, scriptPath, sqlText, byName)
	assertInitRolesPrivilegeParity(t, scriptPath, sqlText, byName)
}

func assertInitRolesCreateParity(t *testing.T, scriptPath, sqlText string, want map[string]dbtest.RoleSpec) {
	t.Helper()

	matches := reCreateRoleStmt.FindAllStringSubmatch(sqlText, -1)
	if len(matches) != len(want) {
		t.Fatalf("%s defines %d roles, DefaultRoleSpecs defines %d", scriptPath, len(matches), len(want))
	}
	seen := make(map[string]bool, len(matches))
	for _, m := range matches {
		roleName := strings.ToLower(m[1])
		seen[roleName] = true
		spec, ok := want[roleName]
		if !ok {
			t.Fatalf("%s defines unexpected role %q not in dbtest.DefaultRoleSpecs()", scriptPath, roleName)
		}
		tokens := uppercaseWords(m[2])
		hasLogin := slices.Contains(tokens, "LOGIN")
		hasNoLogin := slices.Contains(tokens, "NOLOGIN")
		if spec.Login && (!hasLogin || hasNoLogin) {
			t.Fatalf("%s role %s: expected LOGIN, got %q", scriptPath, roleName, m[2])
		}
		if !spec.Login && (!hasNoLogin || hasLogin) {
			t.Fatalf("%s role %s: expected NOLOGIN, got %q", scriptPath, roleName, m[2])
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
				t.Fatalf("%s role %s: missing required attribute %s in %q", scriptPath, roleName, flagCheck.keyword, m[2])
			}
		}
	}
	for roleName := range want {
		if !seen[roleName] {
			t.Fatalf("role %s from DefaultRoleSpecs() is missing from %s", roleName, scriptPath)
		}
	}
}

func assertInitRolesMembershipParity(t *testing.T, scriptPath, sqlText string, want map[string]dbtest.RoleSpec) {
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
			t.Fatalf("%s role %s membership grants mismatch: script=%+v, DefaultRoleSpecs=%+v",
				scriptPath, roleName, gotGrants[roleName], spec.GrantMemberships)
		}
	}
}

func assertInitRolesPrivilegeParity(t *testing.T, scriptPath, sqlText string, want map[string]dbtest.RoleSpec) {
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
			t.Fatalf("%s role %s CREATE ON DATABASE mismatch: script=%t, DefaultRoleSpecs=%t",
				scriptPath, roleName, gotDBCreate[roleName], spec.DatabaseCreate)
		}
		if gotSchemaAll[roleName] != spec.SchemaPublicAll {
			t.Fatalf("%s role %s ALL ON SCHEMA public mismatch: script=%t, DefaultRoleSpecs=%t",
				scriptPath, roleName, gotSchemaAll[roleName], spec.SchemaPublicAll)
		}
		if gotSchemaUsage[roleName] != spec.SchemaPublicUsage {
			t.Fatalf("%s role %s USAGE ON SCHEMA public mismatch: script=%t, DefaultRoleSpecs=%t",
				scriptPath, roleName, gotSchemaUsage[roleName], spec.SchemaPublicUsage)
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
