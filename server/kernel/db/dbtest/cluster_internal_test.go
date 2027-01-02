package dbtest

import (
	"net/url"
	"testing"
)

func TestAgentEventsLoginDSNs(t *testing.T) {
	t.Parallel()

	cluster := TemplateCluster{rolePasswords: deriveRolePasswords("test", AgentEventsRoleSpecs())}
	for _, role := range []string{RoleMigrator, RoleWorker, RoleSystemRO, RoleAppTenant, RoleAdminRO, RoleAdminRW} {
		want := role == RoleMigrator || role == RoleWorker || role == RoleAppTenant
		if got := cluster.optionalRoleDSN(role, "events") != ""; got != want {
			t.Errorf("events DSN present for %s = %t, want %t", role, got, want)
		}
	}
}

func TestEmptyTemplateNamesSeparateRoleGrants(t *testing.T) {
	t.Parallel()

	emptyName := func(roles []RoleSpec) string {
		t.Helper()
		spec := ClusterSpec{RoleSpecs: roles}
		name, ephemeral, err := resolveTemplateName(spec, spec.emptyTemplateName())
		if err != nil || ephemeral || name == "" {
			t.Fatalf("expected a reusable empty template, got (%q, %t, %v)", name, ephemeral, err)
		}
		return name
	}
	if got := emptyName(nil); got != EmptyTemplateDBName {
		t.Fatalf("default empty template = %q, want %q", got, EmptyTemplateDBName)
	}
	events := emptyName(AgentEventsRoleSpecs())
	withAdmin := emptyName(append(AgentEventsRoleSpecs(), RoleSpec{Name: RoleAdminRO, Login: true, SchemaPublicUsage: true}))
	if events == EmptyTemplateDBName || events == withAdmin || events != emptyName(AgentEventsRoleSpecs()) {
		t.Fatalf("events empty template must be stable and isolated: events=%q withAdmin=%q", events, withAdmin)
	}
}

func TestParseAndValidateExternalPostgresDSNNormalizesEmptyDatabasePath(t *testing.T) {
	t.Parallel()

	for _, rawDSN := range []string{
		"postgres://admin:secret@127.0.0.1:25432",
		"postgres://admin:secret@127.0.0.1:25432/",
		"postgres://admin:secret@127.0.0.1:25432?sslmode=disable",
	} {
		parsed, err := parseAndValidateExternalPostgresDSN(PostgresDSNEnv, rawDSN)
		if err != nil {
			t.Fatalf("parseAndValidateExternalPostgresDSN(%q) unexpected error: %v", rawDSN, err)
		}
		if parsed.database != defaultPostgresName {
			t.Fatalf("parsed.database = %q, want %q", parsed.database, defaultPostgresName)
		}
		u, err := url.Parse(parsed.raw)
		if err != nil {
			t.Fatalf("url.Parse(parsed.raw=%q): %v", parsed.raw, err)
		}
		if u.Path != "/"+defaultPostgresName {
			t.Fatalf("normalized raw DSN %q path = %q, want /%s", parsed.raw, u.Path, defaultPostgresName)
		}
		if u.Query().Get("sslmode") != "disable" {
			t.Fatalf("normalized raw DSN %q sslmode = %q, want disable", parsed.raw, u.Query().Get("sslmode"))
		}
	}
}
