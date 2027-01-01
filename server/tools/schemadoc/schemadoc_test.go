package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	reMermaidEntityStart = regexp.MustCompile(`^    ([a-z_][a-z0-9_]*) \{$`)
	reMermaidAttrLine    = regexp.MustCompile(`^        ([a-z][a-z0-9_]*) ([a-z_][a-z0-9_]*)(?: ((?:PK|FK|UK)(?:,(?:PK|FK|UK))*))?(?: "([^"\r\n]*)")?$`)
	reMermaidRelLine     = regexp.MustCompile(`^    ([a-z_][a-z0-9_]*) (\|\||\|o|\}o|\}\|)--(\|\||o\||o\{|\|\{) ([a-z_][a-z0-9_]*) : "([^"\r\n]+)"$`)
	reTOCRow             = regexp.MustCompile("^\\| \\[`([^`]+)`\\]\\(#([^)]+)\\) \\| `([^`]+)` \\| ([0-9]+) \\| ([0-9]+) \\|$")
	reDictTableHeading   = regexp.MustCompile("^### `([^`]+)`$")
	reDictRLSBullet      = regexp.MustCompile("^- \\*\\*Row-Level Security:\\*\\* `([^`]+)`$")
)

func TestSyntheticSchemaEvolutionAndFallbackSlicing(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	ossMig := filepath.Join(tmp, "db", "migrations")
	extraMig := filepath.Join(tmp, "extra", "migrations")
	ossDocs := filepath.Join(tmp, "docs")
	extraDoc := filepath.Join(tmp, "extra", "schema.gen.md")

	writeTestFiles(t, ossMig, map[string]string{
		"001_init.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE sys_feature_flags (
    key TEXT PRIMARY KEY,
    allow_tenant_ids UUID[] NOT NULL DEFAULT '{}'
);

CREATE TABLE sys_event_inbox (
    consumer_name TEXT NOT NULL,
    event_id UUID NOT NULL,
    PRIMARY KEY (consumer_name, event_id)
);

CREATE TABLE iam_users (
    id UUID PRIMARY KEY,
    email TEXT NOT NULL UNIQUE,
    legacy_col TEXT
);
GRANT SELECT (email, legacy_col) ON iam_users TO role_reader;
GRANT UPDATE (legacy_col) ON iam_users TO role_legacy;

CREATE TABLE iam_tenants (
    id UUID PRIMARY KEY,
    created_by UUID NOT NULL REFERENCES iam_users(id) ON DELETE RESTRICT,
    status TEXT NOT NULL DEFAULT 'DRAFT' CHECK (status IN ('DRAFT', 'ACTIVE'))
);
ALTER TABLE iam_tenants ENABLE ROW LEVEL SECURITY;
ALTER TABLE iam_tenants FORCE ROW LEVEL SECURITY;
CREATE POLICY iam_tenants_old_pol ON iam_tenants USING (true);

CREATE TABLE iam_sessions (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES iam_users(id)
);

-- Unclassified future iam_* table must land in Cluster 3 fallback bucket.
CREATE TABLE iam_future_scim_tokens (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL REFERENCES iam_tenants(id),
    pattern TEXT NOT NULL CHECK (pattern ~ '^(A|B):.+$')
);

CREATE TABLE notif_deliveries (
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    id UUID NOT NULL,
    PRIMARY KEY (created_at, id)
) PARTITION BY RANGE (created_at);

CREATE TABLE notif_deliveries_default PARTITION OF notif_deliveries DEFAULT;
CREATE TABLE notif_deliveries_2026_12 PARTITION OF notif_deliveries
    FOR VALUES FROM ('2026-12-01') TO ('2027-01-01');

CREATE TABLE audit_tenant_events (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
);
CREATE TRIGGER trg_audit_immutable
    BEFORE UPDATE OR DELETE ON audit_tenant_events
    FOR EACH ROW EXECUTE FUNCTION audit_forbid_mutation();

-- +goose Down
DROP TABLE audit_tenant_events;
`,
		"002_alter_and_grants.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE iam_users
    DROP COLUMN legacy_col,
    ADD COLUMN locale TEXT NOT NULL DEFAULT 'en-US';

ALTER TABLE iam_tenants DROP CONSTRAINT iam_tenants_status_check;
ALTER TABLE iam_tenants ADD CONSTRAINT iam_tenants_status_check
    CHECK (status IN ('DRAFT', 'ACTIVE', 'SUSPENDED'));

DROP POLICY iam_tenants_old_pol ON iam_tenants;
CREATE POLICY iam_tenants_read ON iam_tenants FOR SELECT TO role_app_tenant USING (true);

CREATE UNIQUE INDEX uq_iam_users_locale_email ON iam_users (locale, email) WHERE locale <> '';

-- +goose StatementBegin
DO $$
DECLARE
    r TEXT;
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT ON iam_users, iam_tenants TO role_app_tenant;
        GRANT UPDATE (locale) ON iam_users TO role_app_tenant;
    END IF;
    FOR r IN SELECT rolname FROM pg_roles WHERE rolname IN ('role_admin_ro', 'role_system_ro') LOOP
        EXECUTE format('GRANT SELECT (id, email) ON iam_users TO %I', r);
    END LOOP;
END
$$;
-- +goose StatementEnd
`,
	})

	// Populate >15 synthetic fallback ext_* tables to test automatic 15-entity cap splitting too.
	var extraDDL strings.Builder
	extraDDL.WriteString("-- +goose Up\nCREATE SCHEMA IF NOT EXISTS extra;\n")
	extraDDL.WriteString(`CREATE TABLE extra.ext_plans (
    plan_id UUID PRIMARY KEY,
    code TEXT NOT NULL UNIQUE
);
CREATE CONSTRAINT TRIGGER trg_ext_plans_verify
    AFTER INSERT ON extra.ext_plans
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION extra.verify_plans();
`)
	for idx := range 17 {
		fmt.Fprintf(&extraDDL, "CREATE TABLE extra.ext_custom_ext_%02d (\n    id UUID PRIMARY KEY,\n    plan_id UUID REFERENCES extra.ext_plans(plan_id)\n);\n", idx+1)
	}
	extraDDL.WriteString(`-- +goose StatementBegin
DO $$
DECLARE tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['ext_custom_ext_01', 'ext_custom_ext_02'] LOOP
        EXECUTE format('GRANT SELECT ON extra.%I TO role_worker', tbl);
        IF tbl <> 'ext_custom_ext_02' THEN
            EXECUTE format('GRANT UPDATE ON extra.%I TO role_worker', tbl);
        END IF;
    END LOOP;
END $$;
-- +goose StatementEnd
`)

	writeTestFiles(t, extraMig, map[string]string{
		"001_extension.sql":       extraDDL.String() + "\nCREATE TABLE extra.unrelated (id UUID PRIMARY KEY);\nCREATE TABLE public.ext_unrelated (id UUID PRIMARY KEY);\n",
		"schemadoc.clusters.json": `[{"title":"Catalog","tableNames":["ext_plans"]},{"title":"Other tables","isFallback":true}]`,
	})

	cfg := Config{MigrationsDir: ossMig, DocsDir: ossDocs}
	if err := Run(cfg); err != nil {
		t.Fatalf("Run write mode failed: %v", err)
	}
	if _, err := os.Stat(extraDoc); !os.IsNotExist(err) {
		t.Fatalf("default generation must not write the extra target: %v", err)
	}

	// Verify -check passes immediately after generation.
	checkCfg := cfg
	checkCfg.Check = true
	if err := Run(checkCfg); err != nil {
		t.Fatalf("Run -check failed after write: %v", err)
	}

	iamDocBytes, err := os.ReadFile(filepath.Join(ossDocs, "domains", "iam", "schema.gen.md"))
	if err != nil {
		t.Fatalf("read iam schema.gen.md: %v", err)
	}
	iamDoc := string(iamDocBytes)
	assertValidGeneratedDoc(t, "domains/iam/schema.gen.md", iamDoc)

	if strings.Contains(iamDoc, "legacy_col") {
		t.Errorf("dropped column legacy_col must not appear in generated IAM doc")
	}
	if strings.Contains(iamDoc, "role_legacy") || !strings.Contains(iamDoc, "- `role_reader`: `SELECT (email)`") {
		t.Errorf("dropping a column must remove only its grants:\n%s", iamDoc)
	}
	if strings.Contains(iamDoc, "iam_tenants_old_pol") {
		t.Errorf("dropped policy iam_tenants_old_pol must not appear in generated IAM doc")
	}
	if !strings.Contains(iamDoc, "'SUSPENDED'") || strings.Contains(iamDoc, "CHECK (`status IN ('DRAFT', 'ACTIVE')`)") {
		t.Errorf("replaced CHECK constraint iam_tenants_status_check did not update cleanly:\n%s", iamDoc)
	}
	if !strings.Contains(iamDoc, "iam_future_scim_tokens") {
		t.Errorf("fallback iam_future_scim_tokens table missing from IAM doc")
	}
	if !strings.Contains(iamDoc, "- `role_admin_ro`: `SELECT (email, id)`") {
		t.Errorf("expected DO FOR-loop column grant for role_admin_ro in IAM doc:\n%s", iamDoc)
	}

	notifDocBytes, err := os.ReadFile(filepath.Join(ossDocs, "domains", "notifications", "schema.gen.md"))
	if err != nil {
		t.Fatalf("read notifications schema.gen.md: %v", err)
	}
	notifDoc := string(notifDocBytes)
	assertValidGeneratedDoc(t, "domains/notifications/schema.gen.md", notifDoc)
	if strings.Contains(notifDoc, "### `public.notif_deliveries_default`") {
		t.Errorf("partition child notif_deliveries_default should be collapsed into parent table section")
	}
	if !strings.Contains(notifDoc, "`notif_deliveries_default` (DEFAULT)") || !strings.Contains(notifDoc, "`notif_deliveries_2026_12`") {
		t.Errorf("parent table notif_deliveries missing collapsed child partition summary:\n%s", notifDoc)
	}

	args := []string{"-migrations", extraMig, "-schema", "extra", "-prefix", "ext_", "-title", "Extension schema", "-out", extraDoc}
	for _, options := range [][]string{args, append([]string{"-check"}, args...)} {
		singleCfg, parseErr := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), options)
		if parseErr != nil {
			t.Fatalf("parse single target: %v", parseErr)
		}
		if runErr := Run(singleCfg); runErr != nil {
			t.Fatalf("run single target: %v", runErr)
		}
	}
	extraBytes, err := os.ReadFile(extraDoc)
	if err != nil {
		t.Fatalf("read single target: %v", err)
	}
	extraText := string(extraBytes)
	assertValidGeneratedDoc(t, extraDoc, extraText)
	if !strings.Contains(extraText, "# Extension schema") || strings.Contains(extraText, "unrelated") {
		t.Errorf("expected custom title and schema/prefix filtering")
	}
	if !strings.Contains(extraText, "Other tables (Part 1/2)") || !strings.Contains(extraText, "Other tables (Part 2/2)") {
		t.Errorf("expected >15 overflow cluster to split into Part 1/2 and Part 2/2")
	}
	if !strings.Contains(extraText, "CONSTRAINT TRIGGER AFTER INSERT DEFERRABLE INITIALLY DEFERRED") {
		t.Errorf("expected constraint trigger details")
	}
}

func TestSingleTargetWholeSchema(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"001_init.sql": `-- +goose Up
CREATE TABLE public.pending_events (id INT);
CREATE TABLE public.another_fixture (id INT);
CREATE TABLE other.unrelated (id INT);
`,
	})
	cfg, err := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), []string{
		"-migrations", dir, "-schema", "public", "-prefix", "*", "-title", "Events", "-out", "events.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := Generate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(docs[0].Content)
	if !strings.Contains(doc, "`public.*`") || !strings.Contains(doc, "### `public.pending_events`") ||
		!strings.Contains(doc, "### `public.another_fixture`") || strings.Contains(doc, "unrelated") {
		t.Errorf("expected all and only public tables:\n%s", doc)
	}
}

func TestParseDefaultAndIncompleteTarget(t *testing.T) {
	t.Parallel()
	cfg, err := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), []string{"-check"})
	if err != nil || cfg.MigrationsDir != "server/db/migrations" || cfg.DocsDir != "docs" || cfg.Target != nil || !cfg.Check {
		t.Fatalf("unexpected default configuration: %+v, %v", cfg, err)
	}
	custom, err := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), []string{"-migrations", "custom/mig", "-docs-dir", "../docs", "-check", "-verify-coverage"})
	if err != nil || custom.MigrationsDir != "custom/mig" || custom.DocsDir != "../docs" || custom.Target != nil || !custom.Check || !custom.VerifyCoverage {
		t.Fatalf("unexpected -docs-dir configuration: %+v, %v", custom, err)
	}
	if _, err := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), []string{"-schema", "extra"}); err == nil {
		t.Fatal("expected an incomplete target to fail")
	}
	if _, err := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), []string{"-docs-dir", "../docs", "-schema", "extra"}); err == nil {
		t.Fatal("expected combining -docs-dir with single-target flags to fail")
	}
	if _, err := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), []string{"-verify-coverage", "-migrations", "m", "-schema", "s", "-prefix", "p_", "-title", "T", "-out", "out.md"}); err == nil {
		t.Fatal("expected combining -verify-coverage with single-target flags to fail")
	}
	if _, err := parseConfig(flag.NewFlagSet("schemadoc", flag.ContinueOnError), []string{"-docs-dir", "   "}); err == nil {
		t.Fatal("expected blank -docs-dir to fail")
	}
}

func TestCheckModeDetectsMissingAndStaleFiles(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	ossMig := filepath.Join(tmp, "db", "migrations")
	ossDocs := filepath.Join(tmp, "docs")

	writeTestFiles(t, ossMig, map[string]string{
		"001_sys.sql": `-- +goose Up
CREATE TABLE sys_feature_flags (key TEXT PRIMARY KEY);
`,
	})

	cfg := Config{MigrationsDir: ossMig, DocsDir: ossDocs, Check: true}

	kernelPath := filepath.Join(ossDocs, "platform", "schema-kernel.gen.md")
	assertSchemaDrift(t, Run(cfg), driftMissing, kernelPath)
	if _, statErr := os.Stat(ossDocs); !os.IsNotExist(statErr) {
		t.Fatalf("-check mode must not create missing docs directory")
	}

	cfg.Check = false
	if writeErr := Run(cfg); writeErr != nil {
		t.Fatalf("write Run failed: %v", writeErr)
	}
	cfg.Check = true
	if checkErr := Run(cfg); checkErr != nil {
		t.Fatalf("-check after write failed: %v", checkErr)
	}

	platformRoot, rootErr := os.OpenRoot(filepath.Join(ossDocs, "platform"))
	if rootErr != nil {
		t.Fatalf("open platform docs root: %v", rootErr)
	}
	defer func() { _ = platformRoot.Close() }()

	orig, readErr := platformRoot.ReadFile("schema-kernel.gen.md")
	if readErr != nil {
		t.Fatalf("read %s: %v", kernelPath, readErr)
	}
	mutated := append(bytes.Clone(orig), []byte("\n<!-- manual edit -->\n")...)
	if writeErr := platformRoot.WriteFile("schema-kernel.gen.md", mutated, 0o600); writeErr != nil {
		t.Fatalf("corrupt %s: %v", kernelPath, writeErr)
	}
	assertSchemaDrift(t, Run(cfg), driftStale, kernelPath)

	if rmErr := os.Remove(kernelPath); rmErr != nil {
		t.Fatalf("remove %s: %v", kernelPath, rmErr)
	}
	assertSchemaDrift(t, Run(cfg), driftMissing, kernelPath)
}

func assertSchemaDrift(t *testing.T, err error, kind driftKind, path string) {
	t.Helper()
	drift, ok := errors.AsType[*schemaDriftError](err)
	if ok {
		for _, file := range drift.files {
			if file.path == filepath.ToSlash(path) && file.kind == kind {
				return
			}
		}
	}
	t.Fatalf("expected drift kind %d for %s, got %v", kind, path, err)
}

func TestLiveRepositoryMigrationsDeterminismAndMermaidValidity(t *testing.T) {
	t.Parallel()

	ossMig := filepath.Join("..", "..", "db", "migrations")
	if _, err := os.Stat(ossMig); err != nil {
		t.Skipf("live OSS migrations not found at %s: %v", ossMig, err)
	}
	cfg := Config{MigrationsDir: ossMig, DocsDir: t.TempDir()}

	docsRun1, err := Generate(cfg)
	if err != nil {
		t.Fatalf("Generate run 1 failed: %v", err)
	}
	docsRun2, err := Generate(cfg)
	if err != nil {
		t.Fatalf("Generate run 2 failed: %v", err)
	}
	if len(docsRun1) != 5 || len(docsRun2) != 5 {
		t.Fatalf("expected five default targets, got %d and %d", len(docsRun1), len(docsRun2))
	}

	catalog := NewSchemaCatalog()
	if loadErr := catalog.LoadMigrationsDir(ossMig); loadErr != nil {
		t.Fatalf("load live OSS catalog: %v", loadErr)
	}
	if uncovered := FindUncoveredPublicTables(catalog); len(uncovered) > 0 {
		t.Fatalf("live OSS public tables missing from schemadoc targets: %v", uncovered)
	}

	byPath := make(map[string]string, len(docsRun1))
	for i := range docsRun1 {
		if !bytes.Equal(docsRun1[i].Content, docsRun2[i].Content) {
			t.Fatalf("non-deterministic output for %s:\n%s", docsRun1[i].RelPath, firstDiffSummary(docsRun1[i].Content, docsRun2[i].Content))
		}
		text := string(docsRun1[i].Content)
		diagramCount := assertValidGeneratedDoc(t, docsRun1[i].RelPath, text)
		byPath[docsRun1[i].RelPath] = text

		switch docsRun1[i].RelPath {
		case "platform/schema-kernel.gen.md":
			if diagramCount != 1 {
				t.Errorf("expected 1 erDiagram in schema-kernel.gen.md, got %d", diagramCount)
			}
		case "domains/iam/schema.gen.md":
			if diagramCount != 3 {
				t.Errorf("expected 3 bounded erDiagrams in iam/schema.gen.md, got %d", diagramCount)
			}
		case "domains/notifications/schema.gen.md":
			if diagramCount != 1 {
				t.Errorf("expected 1 erDiagram in notifications/schema.gen.md, got %d", diagramCount)
			}
		case "domains/workspace/schema.gen.md":
			if diagramCount != 1 {
				t.Errorf("expected 1 erDiagram in workspace/schema.gen.md, got %d", diagramCount)
			}
		case "domains/agentsession/schema.gen.md":
			if diagramCount != 1 {
				t.Errorf("expected 1 erDiagram in agentsession/schema.gen.md, got %d", diagramCount)
			}
		}
	}

	agentText := byPath["domains/agentsession/schema.gen.md"]
	for _, want := range []string{"### `public.agent_sessions`", "### `public.agent_session_commits`", "### `public.llm_providers`"} {
		if !strings.Contains(agentText, want) {
			t.Errorf("expected %s in live AgentSession schema doc", want)
		}
	}

	// Verify key live schema invariants across OSS domains.
	iamText := byPath["domains/iam/schema.gen.md"]
	if strings.Contains(iamText, "iam_tenants_isolation") {
		t.Errorf("dropped policy iam_tenants_isolation should not appear in live IAM doc")
	}
	if !strings.Contains(iamText, "### `public.iam_passkey_credentials`") || !strings.Contains(iamText, "### `public.iam_email_change_requests`") {
		t.Errorf("expected passkey and email-change tables in the IAM schema")
	}

	notifText := byPath["domains/notifications/schema.gen.md"]
	if strings.Contains(notifText, "### `public.notif_deliveries_default`") || strings.Contains(notifText, "### `public.notif_inbox_items_default`") {
		t.Errorf("partition children must be collapsed into parent notes in live Notifications doc")
	}

	assertWorkspaceDictionary(t, byPath["domains/workspace/schema.gen.md"])

	// Write to temp dir and verify -check succeeds against live output.
	if err := Run(cfg); err != nil {
		t.Fatalf("Run write to temp dir failed: %v", err)
	}
	cfg.Check = true
	if err := Run(cfg); err != nil {
		t.Fatalf("Run -check on temp dir failed: %v", err)
	}
}

func assertWorkspaceDictionary(t *testing.T, doc string) {
	t.Helper()

	const tenant = "(`tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)`)"
	const isolation = "USING " + tenant + " WITH CHECK " + tenant
	want := map[string][]string{
		"ws_workspaces": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"| `access_revision` | `BIGINT` | NO |",
			"`uq_ws_workspaces_tenant_id`: UNIQUE (`tenant_id`, `id`)",
			"| `owner_scope` | `TEXT` | NO | `'user'` |",
			"| `owner_user_id` | `UUID` | YES |",
			"`idx_ws_workspaces_user_page`: INDEX (`tenant_id`, `owner_user_id`, `id`) INCLUDE (`registered_at`, `lifecycle`, `access_revision`, `name`, `owner_scope`) WHERE `lifecycle <> 'deleted' AND owner_scope = 'user'`",
			"`idx_ws_workspaces_tenant_page`: INDEX (`tenant_id`, `id`) INCLUDE (`registered_at`, `lifecycle`, `access_revision`, `name`, `owner_scope`, `owner_user_id`) WHERE `lifecycle <> 'deleted' AND owner_scope = 'tenant'`",
			"`ws_workspaces_tenant_isolation` (FOR ALL TO `PUBLIC`): " + isolation,
		},
		"ws_workspace_runtime": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"`pk_ws_workspace_runtime`: PRIMARY KEY (`tenant_id`, `workspace_id`)",
			"`fk_ws_workspace_runtime_workspace`: FOREIGN KEY (`tenant_id`, `workspace_id`) REFERENCES `ws_workspaces` (`tenant_id`, `id`)",
			"`ws_workspace_runtime_tenant_isolation` (FOR ALL TO `PUBLIC`): " + isolation,
		},
		"ws_daemon_instances": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"`pk_ws_daemon_instances`: PRIMARY KEY (`tenant_id`, `workspace_id`, `instance_id`)",
			"`uq_ws_daemon_instances_boot`: UNIQUE (`tenant_id`, `workspace_id`, `boot_sequence`)",
			"`fk_ws_daemon_instances_workspace`: FOREIGN KEY (`tenant_id`, `workspace_id`) REFERENCES `ws_workspaces` (`tenant_id`, `id`)",
			"`ws_daemon_instances_tenant_isolation` (FOR ALL TO `PUBLIC`): " + isolation,
		},
		"ws_workspace_credentials": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"`ws_workspace_credentials_pkey`: PRIMARY KEY (`id`)",
			"| `native_session_id` | `UUID` | NO |",
			"`chk_ws_workspace_credentials_native_session_id`: CHECK (`native_session_id IS NOT NULL AND native_session_id <> '00000000-0000-0000-0000-000000000000'::uuid`)",
			"`uq_ws_workspace_credentials_active_native_session`: UNIQUE INDEX (`native_session_id`)",
			"`uq_ws_workspace_credentials_active`: UNIQUE INDEX (`tenant_id`, `workspace_id`) WHERE `revoked_at IS NULL`",
			"`fk_ws_workspace_credentials_workspace`: FOREIGN KEY (`tenant_id`, `workspace_id`) REFERENCES `ws_workspaces` (`tenant_id`, `id`)",
			"`ws_active_machine_credential` (AS RESTRICTIVE FOR INSERT TO `role_app_tenant`)",
		},
		"ws_workspace_enrollments": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"`ws_workspace_enrollments_pkey`: PRIMARY KEY (`id`)",
			"`uq_ws_workspace_enrollments_token`: UNIQUE (`token_sha256`)",
			"`fk_ws_workspace_enrollments_workspace`: FOREIGN KEY (`tenant_id`, `workspace_id`) REFERENCES `ws_workspaces` (`tenant_id`, `id`)",
			"`ws_workspace_enrollments_read` (FOR SELECT TO `role_app_tenant`)",
		},
		"ws_workspace_portal_approvals": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"`ws_workspace_portal_approvals_pkey`: PRIMARY KEY (`enrollment_id`)",
			"`ws_workspace_portal_approvals_poll_proof_sha256_key`: UNIQUE (`poll_proof_sha256`)",
			"`ws_workspace_portal_approvals_app_read` (FOR SELECT TO `role_app_tenant`)",
			"`ws_workspace_portal_approvals_tenant_write` (FOR ALL TO `role_app_tenant`): " + isolation,
		},
		"ws_workspace_scripts": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"`pk_ws_workspace_scripts`: PRIMARY KEY (`tenant_id`, `workspace_id`, `name`)",
			"`fk_ws_workspace_scripts_workspace`: FOREIGN KEY (`tenant_id`, `workspace_id`) REFERENCES `ws_workspaces` (`tenant_id`, `id`) ON DELETE CASCADE",
			"`ws_workspace_scripts_tenant_isolation` (FOR ALL TO `PUBLIC`): " + isolation,
		},
		"ws_installation": {
			"- **Row-Level Security:** `ENABLED, FORCED`",
			"`ws_installation_pkey`: PRIMARY KEY (`singleton`)",
			"`ws_installation_read` (FOR SELECT TO `PUBLIC`): USING (`true`)",
		},
	}
	if strings.Contains(doc, "ws_executions") {
		t.Errorf("retired public.ws_executions must not appear in live Workspace schema doc")
	}
	if got := strings.Count(doc, "\n### `public.ws_"); got != len(want) {
		t.Errorf("expected %d Workspace tables, got %d", len(want), got)
	}
	for name, entries := range want {
		_, rest, found := strings.Cut(doc, "\n### `public."+name+"`\n")
		if !found {
			t.Errorf("missing public.%s in live Workspace schema doc", name)
			continue
		}
		section, _, _ := strings.Cut(rest, "\n### ")
		for _, entry := range entries {
			if !strings.Contains(section, entry) {
				t.Errorf("public.%s: missing %q in live Workspace schema doc", name, entry)
			}
		}
	}
}

func TestFindUncoveredPublicTables(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	migDir := filepath.Join(tmp, "migrations")
	writeTestFiles(t, migDir, map[string]string{
		"20261225000001_all_covered.sql": `-- +goose Up
CREATE TABLE public.sys_event_inbox (id UUID PRIMARY KEY);
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
CREATE TABLE public.notif_inbox_items (id UUID PRIMARY KEY);
CREATE TABLE public.ws_workspaces (id UUID PRIMARY KEY);
CREATE TABLE public.agent_sessions (id UUID PRIMARY KEY);
CREATE TABLE public.agent_session_commits (id UUID PRIMARY KEY);
CREATE TABLE public.llm_providers (id UUID PRIMARY KEY);
CREATE TABLE public.river_job (id BIGINT PRIMARY KEY);
`,
	})
	cat := NewSchemaCatalog()
	if err := cat.LoadMigrationsDir(migDir); err != nil {
		t.Fatalf("load covered catalog: %v", err)
	}
	if uncovered := FindUncoveredPublicTables(cat); len(uncovered) != 0 {
		t.Fatalf("expected 0 uncovered tables, got %v", uncovered)
	}

	writeTestFiles(t, migDir, map[string]string{
		"20261225000002_unregistered_domain.sql": `-- +goose Up
CREATE TABLE public.zz_orphan (id UUID PRIMARY KEY);
CREATE TABLE public.zz_snapshot AS SELECT 1 AS id;
`,
	})
	cat2 := NewSchemaCatalog()
	if err := cat2.LoadMigrationsDir(migDir); err != nil {
		t.Fatalf("load uncovered catalog: %v", err)
	}
	uncovered := FindUncoveredPublicTables(cat2)
	if len(uncovered) != 2 || uncovered[0] != "public.zz_orphan" || uncovered[1] != "public.zz_snapshot" {
		t.Fatalf("expected [public.zz_orphan public.zz_snapshot], got %v", uncovered)
	}

	docsDir := filepath.Join(tmp, "docs")
	err := Run(Config{MigrationsDir: migDir, DocsDir: docsDir, VerifyCoverage: true})
	if err == nil || !strings.Contains(err.Error(), "public.zz_orphan") || !strings.Contains(err.Error(), "public.zz_snapshot") {
		t.Fatalf("expected Run with VerifyCoverage=true to fail on uncovered tables, got %v", err)
	}
}

func TestPG18VirtualColumnsAndConstraints(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	migDir := filepath.Join(tmp, "db", "migrations")
	docsDir := filepath.Join(tmp, "docs")

	writeTestFiles(t, migDir, map[string]string{
		"001_pg18_features.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE iam_schedules (
    tenant_id UUID NOT NULL,
    valid_range TSTZRANGE NOT NULL,
    code TEXT,
    stored_label TEXT GENERATED ALWAYS AS (upper(code)) STORED NOT NULL,
    virtual_explicit TEXT GENERATED ALWAYS AS (lower(code)) VIRTUAL NOT NULL,
    virtual_default TEXT GENERATED ALWAYS AS (trim(code)) NOT NULL,
    score INT CHECK (score >= 0) NOT ENFORCED NOT NULL,
    rank INT CHECK (rank > 0) ENFORCED,
    PRIMARY KEY (tenant_id, valid_range WITHOUT OVERLAPS),
    CONSTRAINT iam_schedules_code_not_null NOT NULL code NO INHERIT,
    CONSTRAINT chk_score_cap CHECK (score <= 100) NOT ENFORCED
);

CREATE TABLE iam_schedule_slots (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    valid_range TSTZRANGE NOT NULL,
    parent_tenant_id UUID REFERENCES iam_schedules(tenant_id) NOT ENFORCED NOT NULL,
    note TEXT,
    CONSTRAINT fk_slots_schedule FOREIGN KEY (tenant_id, PERIOD valid_range)
        REFERENCES iam_schedules (tenant_id, PERIOD valid_range) ON DELETE CASCADE NOT ENFORCED,
    CONSTRAINT chk_slots_enforced CHECK (note <> '') ENFORCED
);

ALTER TABLE iam_schedule_slots ADD CONSTRAINT iam_schedule_slots_note_nn NOT NULL note;
ALTER TABLE iam_schedules ALTER CONSTRAINT chk_score_cap ENFORCED;
ALTER TABLE iam_schedule_slots ALTER CONSTRAINT chk_slots_enforced NOT ENFORCED;
`,
		"002_drop_not_null.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE iam_schedule_slots DROP CONSTRAINT iam_schedule_slots_note_nn;
`,
	})

	cfg := Config{MigrationsDir: migDir, DocsDir: docsDir}
	if err := Run(cfg); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	iamBytes, err := os.ReadFile(filepath.Join(docsDir, "domains", "iam", "schema.gen.md"))
	if err != nil {
		t.Fatalf("read iam schema.gen.md: %v", err)
	}
	iamDoc := string(iamBytes)
	assertValidGeneratedDoc(t, "domains/iam/schema.gen.md", iamDoc)

	// Virtual and stored generated columns.
	for _, want := range []string{
		"| `stored_label` | `TEXT` | NO | `GENERATED (upper(code))` | — |",
		"| `virtual_explicit` | `TEXT` | NO | `GENERATED (lower(code)) VIRTUAL` | — |",
		"| `virtual_default` | `TEXT` | NO | `GENERATED (trim(code)) VIRTUAL` | — |",
		// Table-level NOT NULL marks code as Nullable=NO and emits the named constraint.
		"| `code` | `TEXT` | NO | — | — |",
		"- `iam_schedules_code_not_null`: NOT NULL (`code`)",
		// Column-level CHECK NOT ENFORCED + trailing NOT NULL.
		"| `score` | `INT` | NO | — | — |",
		"- `iam_schedules_score_check`: CHECK (`score >= 0`) NOT ENFORCED",
		// Column-level REFERENCES NOT ENFORCED + trailing NOT NULL.
		"| `parent_tenant_id` | `UUID` | NO | — | `FK -> iam_schedules(tenant_id)` |",
		"- `iam_schedule_slots_parent_tenant_id_fkey`: FOREIGN KEY (`parent_tenant_id`) REFERENCES `iam_schedules` (`tenant_id`) NOT ENFORCED",
		// Temporal FK extracts (tenant_id, valid_range) on both sides without capturing "period".
		"- `fk_slots_schedule`: FOREIGN KEY (`tenant_id`, `valid_range`) REFERENCES `iam_schedules` (`tenant_id`, `valid_range`) ON DELETE CASCADE NOT ENFORCED",
		`    iam_schedules ||--o{ iam_schedule_slots : "tenant_id, valid_range"`,
		// ALTER CONSTRAINT updated enforcement flags accurately.
		"- `chk_score_cap`: CHECK (`score <= 100`)\n",
		"- `chk_slots_enforced`: CHECK (`note <> ''`) NOT ENFORCED",
		// Dropped table-level NOT NULL constraint restored note to Nullable=YES.
		"| `note` | `TEXT` | YES | — | — |",
	} {
		if !strings.Contains(iamDoc, want) {
			t.Errorf("expected generated IAM doc to contain %q\nfull doc:\n%s", want, iamDoc)
		}
	}

	for _, forbidden := range []string{
		"`period`",
		`"period"`,
		"iam_schedule_slots_note_nn",
		"- `iam_schedules_rank_check`: CHECK (`rank > 0`) NOT ENFORCED",
	} {
		if strings.Contains(iamDoc, forbidden) {
			t.Errorf("generated IAM doc must not contain %q\nfull doc:\n%s", forbidden, iamDoc)
		}
	}
}

func TestTableIndexTOCAndAnchors(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	migDir := filepath.Join(tmp, "migrations")
	outDoc := filepath.Join(tmp, "schema.gen.md")
	emptyDoc := filepath.Join(tmp, "empty.gen.md")

	// Declare tables intentionally out of alphabetical order to verify deterministic sorting.
	writeTestFiles(t, migDir, map[string]string{
		"001_toc.sql": `-- +goose Up
CREATE SCHEMA IF NOT EXISTS demo;

CREATE TABLE demo.app_zeta (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    legacy_col TEXT
);
ALTER TABLE demo.app_zeta ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo.app_zeta FORCE ROW LEVEL SECURITY;
CREATE INDEX idx_app_zeta_tenant ON demo.app_zeta (tenant_id);
CREATE INDEX idx_app_zeta_drop ON demo.app_zeta (legacy_col);

CREATE TABLE demo.app_alpha (
    id UUID PRIMARY KEY,
    name TEXT NOT NULL
);
ALTER TABLE demo.app_alpha ENABLE ROW LEVEL SECURITY;

CREATE TABLE demo.app_middle (
    created_at TIMESTAMPTZ NOT NULL,
    id UUID NOT NULL,
    PRIMARY KEY (created_at, id)
) PARTITION BY RANGE (created_at);
CREATE TABLE demo.app_middle_default PARTITION OF demo.app_middle DEFAULT;
`,
		"002_alter.sql": `-- +goose Up
ALTER TABLE demo.app_zeta DROP COLUMN legacy_col;
DROP INDEX demo.idx_app_zeta_drop;
CREATE UNIQUE INDEX uq_app_alpha_name ON demo.app_alpha (name);
`,
	})

	cfg := Config{
		MigrationsDir: migDir,
		Target: &Target{
			Schema: "demo",
			Prefix: "app_",
			Title:  "Demo Schema",
			Out:    outDoc,
		},
	}
	if err := Run(cfg); err != nil {
		t.Fatalf("Run demo target failed: %v", err)
	}
	raw, err := os.ReadFile(outDoc)
	if err != nil {
		t.Fatalf("read %s: %v", outDoc, err)
	}
	doc := string(raw)
	assertValidGeneratedDoc(t, outDoc, doc)

	wantTOC := strings.Join([]string{
		"## Table Index",
		"",
		"| Table | RLS | Columns | Indexes |",
		"| --- | --- | --- | --- |",
		"| [`demo.app_alpha`](#demoapp_alpha) | `ENABLED` | 2 | 1 |",
		"| [`demo.app_middle`](#demoapp_middle) | `DISABLED` | 2 | 0 |",
		"| [`demo.app_zeta`](#demoapp_zeta) | `ENABLED, FORCED` | 2 | 1 |",
	}, "\n")
	if !strings.Contains(doc, wantTOC) {
		t.Fatalf("expected deterministic TOC block:\n%s\n\ngot doc:\n%s", wantTOC, doc)
	}
	if strings.Contains(doc, "demo.app_middle_default") {
		t.Errorf("partition child must not appear as a separate TOC row:\n%s", doc)
	}

	// Verify empty target omits the Table Index section.
	emptyCfg := Config{
		MigrationsDir: migDir,
		Target: &Target{
			Schema: "demo",
			Prefix: "none_",
			Title:  "Empty Schema",
			Out:    emptyDoc,
		},
	}
	if runErr := Run(emptyCfg); runErr != nil {
		t.Fatalf("Run empty target failed: %v", runErr)
	}
	emptyRaw, readErr := os.ReadFile(emptyDoc)
	if readErr != nil {
		t.Fatalf("read %s: %v", emptyDoc, readErr)
	}
	if strings.Contains(string(emptyRaw), "## Table Index") {
		t.Errorf("empty doc must not include Table Index:\n%s", string(emptyRaw))
	}

	// Verify GitHub heading anchor normalization rules.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "`public.iam_users`", want: "publiciam_users"},
		{in: "extra.ext_plans", want: "extraext_plans"},
		{in: "Table Index", want: "table-index"},
		{in: "Upper.Case_Name 1", want: "uppercase_name-1"},
	} {
		if got := githubHeadingAnchor(tc.in); got != tc.want {
			t.Errorf("githubHeadingAnchor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func assertValidGeneratedDoc(t *testing.T, relPath, content string) int {
	t.Helper()

	if !strings.HasPrefix(content, generatedHeaderComment+"\n") {
		t.Fatalf("%s missing required generated header on line 1", relPath)
	}

	assertValidMarkdownTables(t, relPath, content)
	assertValidTableIndexTOC(t, relPath, content)
	return assertValidMermaidERDiagrams(t, relPath, content)
}

func assertValidTableIndexTOC(t *testing.T, relPath, content string) {
	t.Helper()

	if strings.Contains(content, "_No tables defined._") {
		if strings.Contains(content, "## Table Index") {
			t.Fatalf("%s: empty schema doc must not contain Table Index", relPath)
		}
		return
	}

	tocPos := strings.Index(content, "## Table Index\n")
	erdPos := strings.Index(content, "## Entity-Relationship Diagram")
	dictPos := strings.Index(content, "## Table Dictionary\n")
	if tocPos < 0 || erdPos < 0 || dictPos < 0 {
		t.Fatalf("%s: missing expected sections (toc=%d, erd=%d, dict=%d)", relPath, tocPos, erdPos, dictPos)
	}
	if tocPos >= erdPos || erdPos >= dictPos {
		t.Fatalf("%s: expected Table Index before ERD and Table Dictionary (toc=%d, erd=%d, dict=%d)", relPath, tocPos, erdPos, dictPos)
	}

	type tocEntry struct {
		table  string
		anchor string
		rls    string
	}
	var tocEntries []tocEntry
	inTOC := false
	for line := range strings.SplitSeq(content[tocPos:erdPos], "\n") {
		if line == "| --- | --- | --- | --- |" {
			inTOC = true
			continue
		}
		if !inTOC {
			continue
		}
		if !strings.HasPrefix(line, "|") {
			break
		}
		m := reTOCRow.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("%s: malformed Table Index row: %q", relPath, line)
		}
		tocEntries = append(tocEntries, tocEntry{table: m[1], anchor: m[2], rls: m[3]})
	}

	type dictEntry struct {
		table  string
		anchor string
		rls    string
	}
	var dictEntries []dictEntry
	seenAnchors := make(map[string]int)
	for line := range strings.SplitSeq(content[dictPos:], "\n") {
		if m := reDictTableHeading.FindStringSubmatch(line); m != nil {
			dictEntries = append(dictEntries, dictEntry{
				table:  m[1],
				anchor: uniqueHeadingAnchor(githubHeadingAnchor(m[1]), seenAnchors),
			})
			continue
		}
		if len(dictEntries) > 0 && dictEntries[len(dictEntries)-1].rls == "" {
			if m := reDictRLSBullet.FindStringSubmatch(line); m != nil {
				dictEntries[len(dictEntries)-1].rls = m[1]
			}
		}
	}

	if len(tocEntries) == 0 {
		t.Fatalf("%s: Table Index contains 0 entries", relPath)
	}
	if len(tocEntries) != len(dictEntries) {
		t.Fatalf("%s: Table Index count (%d) != Table Dictionary count (%d)", relPath, len(tocEntries), len(dictEntries))
	}
	for i := range tocEntries {
		if tocEntries[i].table != dictEntries[i].table {
			t.Errorf("%s: TOC row %d table = %q, want %q", relPath, i, tocEntries[i].table, dictEntries[i].table)
		}
		if tocEntries[i].anchor != dictEntries[i].anchor {
			t.Errorf("%s: TOC row %d anchor = #%s, want #%s", relPath, i, tocEntries[i].anchor, dictEntries[i].anchor)
		}
		if tocEntries[i].rls != dictEntries[i].rls {
			t.Errorf("%s: TOC row %d RLS = %q, want %q", relPath, i, tocEntries[i].rls, dictEntries[i].rls)
		}
	}
}

func assertValidMermaidERDiagrams(t *testing.T, relPath, content string) int {
	t.Helper()

	lines := strings.Split(content, "\n")
	diagramCount := 0

	for i := 0; i < len(lines); i++ {
		if lines[i] != "```mermaid" {
			continue
		}
		diagramCount++
		i++
		if i >= len(lines) || lines[i] != "erDiagram" {
			t.Fatalf("%s: mermaid block #%d must begin with 'erDiagram'", relPath, diagramCount)
		}
		i++

		entities := make(map[string]bool)
		inEntity := false

		for ; i < len(lines) && lines[i] != "```"; i++ {
			line := lines[i]
			if strings.TrimSpace(line) == "" {
				continue
			}
			if inEntity {
				if line == "    }" {
					inEntity = false
					continue
				}
				if !reMermaidAttrLine.MatchString(line) {
					t.Fatalf("%s: mermaid block #%d invalid erDiagram attribute line %d: %q", relPath, diagramCount, i+1, line)
				}
				continue
			}

			if m := reMermaidEntityStart.FindStringSubmatch(line); m != nil {
				entityName := m[1]
				if entities[entityName] {
					t.Fatalf("%s: mermaid block #%d duplicate entity block %q", relPath, diagramCount, entityName)
				}
				entities[entityName] = true
				inEntity = true
				continue
			}

			m := reMermaidRelLine.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("%s: mermaid block #%d invalid erDiagram line %d: %q", relPath, diagramCount, i+1, line)
			}
			leftEnt, rightEnt := m[1], m[4]
			if !entities[leftEnt] {
				t.Fatalf("%s: mermaid block #%d relationship references undeclared entity %q in %q", relPath, diagramCount, leftEnt, line)
			}
			if !entities[rightEnt] {
				t.Fatalf("%s: mermaid block #%d relationship references undeclared entity %q in %q", relPath, diagramCount, rightEnt, line)
			}
		}

		if inEntity {
			t.Fatalf("%s: mermaid block #%d has unclosed entity brace", relPath, diagramCount)
		}
		if len(entities) == 0 {
			t.Fatalf("%s: mermaid block #%d has 0 entities", relPath, diagramCount)
		}
		if len(entities) > maxDiagramEntities {
			t.Fatalf("%s: mermaid block #%d has %d entities, exceeding strict cap of %d", relPath, diagramCount, len(entities), maxDiagramEntities)
		}
	}

	return diagramCount
}

func assertValidMarkdownTables(t *testing.T, relPath, content string) {
	t.Helper()

	lines := strings.Split(content, "\n")
	inFence := false
	expectedPipes := 0

	for lineNo, line := range lines {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			expectedPipes = 0
			continue
		}
		if inFence {
			continue
		}
		if !strings.HasPrefix(line, "|") {
			expectedPipes = 0
			continue
		}
		pipes := countUnescapedPipes(line)
		if expectedPipes == 0 {
			expectedPipes = pipes
			continue
		}
		if pipes != expectedPipes {
			t.Fatalf("%s: broken GFM table row at line %d (got %d unescaped pipes, want %d): %s", relPath, lineNo+1, pipes, expectedPipes, line)
		}
	}
}

func countUnescapedPipes(s string) int {
	count := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '|' {
			count++
		}
	}
	return count
}

func writeTestFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}
