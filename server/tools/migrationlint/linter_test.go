package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAllowedTablePrefixMapping(t *testing.T) {
	t.Parallel()
	cfg := defaultConfig(t)

	want := map[string]string{
		"iam":           "iam_",
		"audit":         "audit_",
		"subscriptions": "subscriptions_",
		"llm":           "llm_",
		"webhook":       "wh_",
		"notifications": "notif_",
		"analytics":     "analytics_",
		"bot":           "bot_",
		"conversation":  "conversation_",
	}
	for domain, prefix := range want {
		if got := cfg.domain(domain).Prefix; got != prefix {
			t.Errorf("domain(%q).Prefix = %q, want %q", domain, got, prefix)
		}
	}
}

func TestAgentSessionForeignKeys(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig(t)
	for _, tc := range []struct{ source, target, wantCheck string }{
		{"public.agent_session_commits", "public.agent_sessions", ""},
		{"public.agent_sessions", "public.llm_providers", ""},
		{"public.agent_tasks", "public.agent_sessions", "check4_cross_domain_fk"},
		{"public.llm_providers", "public.llm_models", "check4_cross_domain_fk"},
		{"extension.agent_tasks", "extension.agent_sessions", ""},
		{"extension.agent_sessions", "public.agent_sessions", "check4_cross_domain_fk"},
	} {
		t.Run(tc.source+"_to_"+tc.target, func(t *testing.T) {
			t.Parallel()
			sql := "CREATE TABLE " + tc.source + " (id UUID REFERENCES " + tc.target + "(id));"
			_, stmts, violations := parseMigrationSection(sql, "fk.sql")
			assertViolationMatch(t, violations, "")
			assertViolationMatch(t, checkCrossDomainForeignKeysAST(stmts, "fk.sql", cfg), tc.wantCheck)
		})
	}
}

func TestDeclarativeTablesForeignKeysAndQueries(t *testing.T) {
	t.Parallel()

	cfg := fixtureConfig(t, `{"domains":{"customdom":{"tables":["alpha_items","alpha_events","beta_configs","sessions","commits"]},"hybrid":{"prefix":"hyb_","tables":["legacy_items"]}}}`)

	for _, tc := range []struct {
		source, target, wantCheck string
		wantMsgSubstr             string
	}{
		{"public.alpha_events", "public.alpha_items", "", ""},
		{"public.alpha_items", "public.beta_configs", "", ""},
		{"public.sessions", "public.commits", "", ""},
		{"public.hyb_records", "public.legacy_items", "", ""},
		{"public.alpha_other", "public.alpha_items", "check4_cross_domain_fk", `(owner "alpha_") must not reference "alpha_items" (owner "customdom")`},
		{"public.beta_configs", "public.beta_other", "check4_cross_domain_fk", `(owner "customdom") must not reference "beta_other" (owner "beta_")`},
		{"public.sessions", "public.legacy_items", "check4_cross_domain_fk", `(owner "customdom") must not reference "legacy_items" (owner "hybrid")`},
		{"extension.alpha_other", "extension.alpha_items", "", ""},
	} {
		t.Run("fk/"+tc.source+"_to_"+tc.target, func(t *testing.T) {
			t.Parallel()
			sql := "CREATE TABLE " + tc.source + " (id UUID REFERENCES " + tc.target + "(id));"
			_, stmts, violations := parseMigrationSection(sql, "fk.sql")
			assertViolationMatch(t, violations, "")
			got := checkCrossDomainForeignKeysAST(stmts, "fk.sql", cfg)
			assertViolationMatch(t, got, tc.wantCheck)
			if tc.wantMsgSubstr != "" && (len(got) != 1 || !strings.Contains(got[0].Message, tc.wantMsgSubstr)) {
				t.Fatalf("FK violation = %v, want message containing %q", got, tc.wantMsgSubstr)
			}
		})
	}

	for _, tc := range []struct{ domain, table, wantCheck string }{
		{"customdom", "public.alpha_items", ""},
		{"customdom", "public.alpha_events", ""},
		{"customdom", "public.beta_configs", ""},
		{"alpha", "public.alpha_items", "check2_cross_domain_table"},
		{"beta", "public.beta_configs", "check2_cross_domain_table"},
		{"customdom", "public.alpha_other", "check2_cross_domain_table"},
		{"customdom", "public.customdom_extra", "check2_cross_domain_table"},
	} {
		t.Run("query/"+tc.domain+"/"+tc.table, func(t *testing.T) {
			t.Parallel()
			got := lintDomainQueryFile(tc.domain, "SELECT id FROM "+tc.table, "query.sql", true, cfg)
			assertViolationMatch(t, got, tc.wantCheck)
		})
	}
}

func TestLintMigrationsCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		files          map[string]string
		wantCheckMatch string
		config         string
		referenceTime  time.Time
	}{
		{
			name: "valid_tenant_rls_exempt_sys_tables_and_append_only_audit_grants",
			files: map[string]string{
				"platform/20261201000001_init.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sys_event_inbox (
    consumer_name TEXT NOT NULL,
    event_id UUID NOT NULL,
    tenant_id UUID,
    PRIMARY KEY (consumer_name, event_id)
);

CREATE TABLE public.river_job (
    id BIGINT PRIMARY KEY,
    tenant_id UUID
);

CREATE TABLE public.iam_members (
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    PRIMARY KEY (tenant_id, user_id)
);

ALTER TABLE public.iam_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_members FORCE ROW LEVEL SECURITY;

CREATE TABLE public.audit_tenant_events (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
);

ALTER TABLE public.audit_tenant_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.audit_tenant_events FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT ON public.audit_tenant_events TO role_app_tenant;
    END IF;
END
$$;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.audit_tenant_events;
`,
			},
		},
		{
			name: "valid_rls_enabled_in_follow_up_migration_same_db_dir",
			files: map[string]string{
				"product/20261201000001_create_bots.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.bot_agents (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
);
`,
				"product/20261201000002_rls_bots.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.bot_agents ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.bot_agents FORCE ROW LEVEL SECURITY;
`,
			},
		},
		{
			name: "valid_migration_timeouts_down_comment_only_and_ms_integer",
			files: map[string]string{
				"platform/20261201000001_timeouts_ok.sql": `-- +goose Up
SET lock_timeout = 2000;
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);

-- +goose Down
-- irreversible migration
`,
			},
		},
		{
			name: "valid_migration_timeouts_down_with_1500ms_and_30s",
			files: map[string]string{
				"platform/20261201000001_down_timeouts_ok.sql": `-- +goose Up
SET lock_timeout = '1500ms';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP TABLE IF EXISTS public.iam_users;
`,
			},
		},
		{
			name: "invalid_missing_timeouts_in_non_empty_down_section",
			files: map[string]string{
				"platform/20261201000001_bad_down_timeout.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);

-- +goose Down
DROP TABLE IF EXISTS public.iam_users;
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_lock_timeout_exceeds_2s_in_up",
			files: map[string]string{
				"platform/20261201000001_slow_lock_timeout.sql": `-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_lock_timeout_exceeds_2s_in_down",
			files: map[string]string{
				"platform/20261201000001_slow_down_lock_timeout.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);

-- +goose Down
SET lock_timeout = '2500ms';
SET statement_timeout = '30s';
DROP TABLE IF EXISTS public.iam_users;
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_lock_timeout_zero_or_default_or_set_config_over_2s",
			files: map[string]string{
				"platform/20261201000001_zero_lock_timeout.sql": `-- +goose Up
SET lock_timeout = '0';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_lock_timeout_default_reset",
			files: map[string]string{
				"platform/20261201000001_default_lock_timeout.sql": `-- +goose Up
SET lock_timeout = DEFAULT;
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_lock_timeout_set_config_exceeds_2s",
			files: map[string]string{
				"platform/20261201000001_set_config_slow.sql": `-- +goose Up
SELECT set_config('lock_timeout', '3s', true);
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_missing_lock_timeout_in_up_section",
			files: map[string]string{
				"platform/20261201000001_bad_timeout.sql": `-- +goose Up
-- SET lock_timeout = '2s'; (commented out must not count!)
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);

-- +goose Down
SET lock_timeout = '2s';
`,
			},
			wantCheckMatch: "check1_migration_timeouts",
		},
		{
			name: "invalid_missing_statement_timeout_in_up_section",
			files: map[string]string{
				"platform/20261201000001_no_stmt_timeout.sql": `-- +goose Up
SET lock_timeout = '2s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_timeouts",
		},
		{
			name: "invalid_tenant_table_missing_force_rls",
			files: map[string]string{
				"platform/20261201000001_no_force_rls.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sub_wallets (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    balance BIGINT NOT NULL DEFAULT 0
);

ALTER TABLE public.sub_wallets ENABLE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check1_tenant_force_rls",
		},
		{
			name: "valid_user_scoped_table_with_optional_scope_tenant_id_uuid",
			files: map[string]string{
				"platform/20261201000001_user_inbox.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.notif_inbox_items (
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    id UUID NOT NULL,
    recipient_user_id UUID NOT NULL,
    scope_tenant_id UUID,
    PRIMARY KEY (created_at, id)
);
`,
			},
		},
		{
			name: "invalid_audit_grant_update",
			files: map[string]string{
				"platform/20261201000001_bad_audit_update.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

GRANT SELECT, INSERT, UPDATE ON public.audit_tenant_events TO role_app_tenant;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_audit_grant_delete_inside_do_block",
			files: map[string]string{
				"platform/20261201000001_bad_audit_delete.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    GRANT DELETE ON TABLE public.audit_staff_events TO role_worker;
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_audit_grant_truncate_or_all",
			files: map[string]string{
				"platform/20261201000001_bad_audit_all.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

GRANT ALL PRIVILEGES ON public.audit_security_events TO role_migrator;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_wildcard_to_jsonb_old_in_migration_trigger",
			files: map[string]string{
				"20261201000001_bad_trigger.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE FUNCTION public.bad_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM to_jsonb(OLD.*);
    RETURN NEW;
END
$$;
`,
			},
			wantCheckMatch: "check3_no_wildcard_row_json",
		},
		{
			name: "valid_same_domain_foreign_keys_in_create_and_alter_table",
			files: map[string]string{
				"20261201000001_iam_same_domain_fk.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.iam_users (
    id UUID PRIMARY KEY
);

CREATE TABLE public.iam_tenants (
    id UUID PRIMARY KEY,
    created_by UUID NOT NULL REFERENCES public.iam_users(id)
);

CREATE TABLE public.iam_tenant_members (
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    PRIMARY KEY (tenant_id, user_id),
    CONSTRAINT fk_member_tenant FOREIGN KEY (tenant_id) REFERENCES public.iam_tenants(id)
);

ALTER TABLE public.iam_tenant_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_tenant_members FORCE ROW LEVEL SECURITY;
ALTER TABLE public.iam_tenant_members ADD CONSTRAINT fk_member_user FOREIGN KEY (user_id) REFERENCES public.iam_users(id);
`,
			},
		},
		{
			name: "invalid_cross_domain_fk_sub_referencing_iam_in_create_table",
			files: map[string]string{
				"20261201000001_bad_sub_fk.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sub_subscriptions (
    tenant_id UUID PRIMARY KEY REFERENCES public.iam_tenants(id),
    plan_code TEXT NOT NULL DEFAULT 'free'
);

ALTER TABLE public.sub_subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.sub_subscriptions FORCE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check4_cross_domain_fk",
		},
		{
			name: "invalid_cross_domain_fk_agt_referencing_iam_in_table_constraint",
			files: map[string]string{
				"20261201000001_bad_agt_fk.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.agt_sessions (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    actor_id UUID NOT NULL,
    FOREIGN KEY (actor_id) REFERENCES public.iam_users(id)
);

ALTER TABLE public.agt_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agt_sessions FORCE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check4_cross_domain_fk",
		},
		{
			name: "invalid_cross_domain_fk_in_alter_table",
			files: map[string]string{
				"20261201000001_bad_alter_fk.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sub_invoices (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
);

ALTER TABLE public.sub_invoices ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.sub_invoices FORCE ROW LEVEL SECURITY;
ALTER TABLE public.sub_invoices ADD CONSTRAINT fk_sub_tenant FOREIGN KEY (tenant_id) REFERENCES public.iam_tenants(id);
`,
			},
			wantCheckMatch: "check4_cross_domain_fk",
		},
		{
			name:   "valid_extension_main_schema_qualified_tenant_table",
			config: `{"migrationSchemas":{"main":"extension"}}`,
			files: map[string]string{
				"main/20261201000001_extension_subscriptions.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE SCHEMA IF NOT EXISTS extension;

CREATE TABLE extension.sub_subscriptions (
    tenant_id UUID PRIMARY KEY,
    plan_code TEXT NOT NULL DEFAULT 'free'
);

ALTER TABLE extension.sub_subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE extension.sub_subscriptions FORCE ROW LEVEL SECURITY;
`,
			},
		},
		{
			name:   "invalid_extension_main_unqualified_public_table",
			config: `{"migrationSchemas":{"main":"extension"}}`,
			files: map[string]string{
				"main/20261201000001_unqualified_bill.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE sub_subscriptions (
    tenant_id UUID PRIMARY KEY
);

ALTER TABLE sub_subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE sub_subscriptions FORCE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_oss_migration_creating_extension_schema_object",
			files: map[string]string{
				"20261201000001_oss_extension_leak.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE extension.sub_subscriptions (
    tenant_id UUID PRIMARY KEY
);

ALTER TABLE extension.sub_subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE extension.sub_subscriptions FORCE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:          "valid_migration_filename_post_2029",
			referenceTime: time.Date(2030, 12, 2, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"20301201000001_post_2029.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
		},
		{
			name:          "invalid_migration_filename_typo_year_2199",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"21991201000001_future_typo.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_filename",
		},
		{
			name:          "invalid_migration_filename_year_2019",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"20191201000001_old_year.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_filename",
		},
		{
			name:          "invalid_migration_filename_bad_calendar_feb_30",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"20260230000001_bad_feb.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_filename",
		},
		{
			name:          "invalid_migration_filename_bad_hour",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"20261201240000_bad_hour.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_filename",
		},
		{
			name:          "invalid_migration_filename_bad_minute",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"20261201006000_bad_min.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_filename",
		},
		{
			name:          "invalid_migration_filename_future_year_beyond_48h",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"20281201000001_future_year.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_filename",
		},
		{
			name:          "invalid_duplicate_migration_timestamp_in_same_group",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"20261201000001_first.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
				"20261201000001_second.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_tenants (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_filename",
		},
		{
			name:          "valid_same_migration_timestamp_across_different_groups",
			referenceTime: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			files: map[string]string{
				"group_a/20261201000001_first.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
				"group_b/20261201000001_second.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_tenants (id UUID PRIMARY KEY);
`,
			},
		},
		{
			name: "valid_no_transaction_concurrent_index_with_drop_prefix",
			files: map[string]string{
				"20261202000001_iam_concurrent_indexes.sql": `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '5min';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_iam_users_created_at;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_iam_users_created_at ON public.iam_users (created_at);

DROP INDEX CONCURRENTLY IF EXISTS public.uq_iam_users_handle;
CREATE UNIQUE INDEX CONCURRENTLY uq_iam_users_handle ON public.iam_users (handle);
`,
			},
		},
		{
			name: "invalid_no_transaction_concurrent_index_if_not_exists_without_drop",
			files: map[string]string{
				"20261202000001_bad_if_not_exists_only.sql": `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '5min';

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_iam_users_created_at ON public.iam_users (created_at);
`,
			},
			wantCheckMatch: "check6_concurrent_index_idempotency",
		},
		{
			name: "invalid_no_transaction_unnamed_concurrent_index",
			files: map[string]string{
				"20261202000001_unnamed_concurrent_idx.sql": `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '5min';

CREATE INDEX CONCURRENTLY ON public.iam_users (created_at);
`,
			},
			wantCheckMatch: "check6_concurrent_index_idempotency",
		},
		{
			name: "invalid_no_transaction_concurrent_index_drop_wrong_schema",
			files: map[string]string{
				"20261202000001_wrong_schema_drop.sql": `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '5min';

DROP INDEX CONCURRENTLY IF EXISTS other_schema.idx_iam_users_created_at;
CREATE INDEX CONCURRENTLY idx_iam_users_created_at ON public.iam_users (created_at);
`,
			},
			wantCheckMatch: "check6_concurrent_index_idempotency",
		},
		{
			name: "invalid_no_transaction_concurrent_index_missing_idempotency_guard",
			files: map[string]string{
				"20261202000002_bad_concurrent_idx.sql": `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '5min';

CREATE UNIQUE INDEX CONCURRENTLY uq_iam_users_unsafe ON public.iam_users (email);
`,
			},
			wantCheckMatch: "check6_concurrent_index_idempotency",
		},
		{
			name: "invalid_concurrent_index_without_goose_no_transaction",
			files: map[string]string{
				"20261202000003_missing_no_tx.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '5min';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_iam_users_bad_tx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_iam_users_bad_tx ON public.iam_users (created_at);
`,
			},
			wantCheckMatch: "check6_concurrent_index_idempotency",
		},
		{
			name: "invalid_public_migration_unqualified_create_table",
			files: map[string]string{
				"20261201000001_unqualified_table.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_public_migration_unqualified_create_index",
			files: map[string]string{
				"20261201000001_unqualified_index.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE INDEX idx_iam_users_email ON iam_users (email);
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_public_migration_unqualified_create_policy",
			files: map[string]string{
				"20261201000001_unqualified_policy.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE POLICY iam_users_read ON iam_users FOR SELECT USING (true);
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_public_migration_unqualified_create_trigger",
			files: map[string]string{
				"20261201000001_unqualified_trigger.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TRIGGER trg_iam_guard BEFORE UPDATE OR DELETE ON iam_users FOR EACH ROW EXECUTE FUNCTION public.iam_guard();
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_public_migration_unqualified_drop_table",
			files: map[string]string{
				"20261201000001_unqualified_drop_table.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS iam_users;
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_public_migration_unqualified_grant_in_do_block",
			files: map[string]string{
				"20261201000001_unqualified_grant.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT ON iam_users TO role_app_tenant;
    END IF;
END
$$;
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_public_migration_unqualified_references_fk",
			files: map[string]string{
				"20261201000001_unqualified_fk.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.iam_tenants (
    id UUID PRIMARY KEY,
    created_by UUID NOT NULL REFERENCES iam_users(id)
);
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_domain_migration_creates_policy_on_sys_table",
			files: map[string]string{
				"20261201000007_iam_erasure.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    CREATE POLICY sys_event_inbox_custom ON public.sys_event_inbox FOR INSERT TO role_app_tenant
        WITH CHECK (true);
END
$$;
`,
			},
			wantCheckMatch: "check7_kernel_table_ownership",
		},
		{
			name: "invalid_domain_migration_alters_or_grants_kernel_table",
			files: map[string]string{
				"20261201000008_bad_sys_grant.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

GRANT SELECT ON public.sys_event_inbox TO role_app_tenant;
`,
			},
			wantCheckMatch: "check7_kernel_table_ownership",
		},
		{
			name: "valid_sys_core_kernel_ownership",
			files: map[string]string{
				"main/20261201000001_sys_core.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sys_kernel_state (id UUID PRIMARY KEY, tenant_id UUID NOT NULL);
ALTER TABLE public.sys_kernel_state ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.sys_kernel_state FORCE ROW LEVEL SECURITY;
CREATE POLICY sys_kernel_state_global_insert ON public.sys_kernel_state FOR INSERT WITH CHECK (true);
GRANT SELECT, INSERT ON public.sys_kernel_state TO role_app_tenant;

CREATE TABLE public.sys_event_inbox (consumer_name TEXT NOT NULL, event_id UUID NOT NULL, PRIMARY KEY (consumer_name, event_id));
GRANT SELECT, INSERT ON public.sys_event_inbox TO role_worker;
`,
			},
		},
		{
			name:   "invalid_cloud_migration_function_body_references_public_iam_table",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000003_bad_cloud_fn.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE FUNCTION cloud.bill_bad_lookup(p_tenant_id uuid) RETURNS boolean LANGUAGE plpgsql AS $$
BEGIN
    RETURN EXISTS (SELECT 1 FROM public.iam_tenant_members m WHERE m.tenant_id = p_tenant_id);
END;
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name:   "invalid_cloud_migration_references_public_notif_and_iam_tables",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000004_bad_cloud_notif.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    PERFORM 1 FROM public.notif_inbox_items LIMIT 1;
    PERFORM 1 FROM iam_users LIMIT 1;
END;
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name:   "invalid_cloud_migration_references_wh_table",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000005_bad_cloud_wh.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    PERFORM 1 FROM wh_endpoints LIMIT 1;
END;
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_alter_table_add_column_tenant_id_missing_force_rls",
			files: map[string]string{
				"platform/20261201000001_iam_create_items.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.iam_items (
    id UUID PRIMARY KEY
);
`,
				"platform/20261201000002_iam_add_tenant_id.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_items ADD COLUMN tenant_id UUID NOT NULL;
ALTER TABLE public.iam_items ENABLE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check1_tenant_force_rls",
		},
		{
			name: "valid_alter_table_add_column_tenant_id_with_force_rls",
			files: map[string]string{
				"platform/20261201000001_iam_create_items.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.iam_items (
    id UUID PRIMARY KEY
);
`,
				"platform/20261201000002_iam_add_tenant_id.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_items ADD COLUMN IF NOT EXISTS tenant_id UUID NOT NULL;
ALTER TABLE public.iam_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_items FORCE ROW LEVEL SECURITY;
`,
			},
		},
		{
			name: "invalid_grant_all_on_all_tables_in_schema",
			files: map[string]string{
				"platform/20261201000001_bad_grant_all_tables.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO role_app_tenant;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_grant_update_on_all_tables_in_schema_kernel_ownership",
			files: map[string]string{
				"platform/20261201000002_bad_grant_update_all_tables.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    GRANT UPDATE ON ALL TABLES IN SCHEMA public TO role_app_tenant;
END
$$;
`,
			},
			wantCheckMatch: "check7_kernel_table_ownership",
		},
		{
			name: "valid_grant_select_on_all_tables_in_schema",
			files: map[string]string{
				"platform/20261201000003_readonly_grant.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

GRANT SELECT ON ALL TABLES IN SCHEMA public TO role_readonly;
`,
			},
		},
		{
			name:   "invalid_extension_migration_unqualified_view",
			config: `{"migrationSchemas":{"main":"extension"}}`,
			files: map[string]string{
				"main/20261201000001_bad_view.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE OR REPLACE VIEW sub_active_view AS SELECT 1;
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_extension_migration_unqualified_function",
			config: `{"migrationSchemas":{"main":"extension"}}`,
			files: map[string]string{
				"main/20261201000001_bad_fn.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE OR REPLACE FUNCTION sub_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RETURN NEW;
END;
$$;
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_extension_migration_unqualified_alter_table",
			config: `{"migrationSchemas":{"main":"extension"}}`,
			files: map[string]string{
				"main/20261201000001_bad_alter.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE sub_subscriptions ADD COLUMN note TEXT;
`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "valid_extension_migration_qualified_view_function_alter_table",
			config: `{"migrationSchemas":{"main":"extension"}}`,
			files: map[string]string{
				"main/20261201000001_good_objects.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE SCHEMA IF NOT EXISTS extension;
CREATE TABLE extension.sub_subscriptions (id UUID PRIMARY KEY);
ALTER TABLE extension.sub_subscriptions ADD COLUMN note TEXT;
CREATE OR REPLACE VIEW extension.sub_active_view AS SELECT id FROM extension.sub_subscriptions;
CREATE OR REPLACE FUNCTION extension.sub_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RETURN NEW;
END;
$$;
`,
			},
		},
		{
			name: "invalid_lock_timeout_only_in_string_literal",
			files: map[string]string{
				"platform/20261201000001_fake_timeout_lit.sql": `-- +goose Up
SET statement_timeout = '30s';
SELECT 'SET lock_timeout = ''2s''';
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
			wantCheckMatch: "check1_migration_timeouts",
		},
		{
			name: "invalid_statement_timeout_only_in_escape_string_and_column_name",
			files: map[string]string{
				"platform/20261201000001_fake_stmt_timeout.sql": `-- +goose Up
SET lock_timeout = '2s';
CREATE TABLE public.iam_cfg (
    id UUID PRIMARY KEY,
    statement_timeout TEXT NOT NULL DEFAULT E'it\'s SET statement_timeout = 30s'
);
`,
			},
			wantCheckMatch: "check1_migration_timeouts",
		},
		{
			name: "invalid_lock_timeout_only_inside_function_body",
			files: map[string]string{
				"platform/20261201000001_fn_timeout_only.sql": `-- +goose Up
SET statement_timeout = '30s';
CREATE FUNCTION public.iam_noop() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    SET lock_timeout = '2s';
END;
$$;
`,
			},
			wantCheckMatch: "check1_migration_timeouts",
		},
		{
			name: "valid_set_local_to_and_set_config_timeouts",
			files: map[string]string{
				"platform/20261201000001_set_config_timeouts.sql": `-- +goose Up
SET LOCAL lock_timeout TO '2s';
SELECT pg_catalog.set_config('statement_timeout', '30s', true);
CREATE TABLE public.iam_users (id UUID PRIMARY KEY);
`,
			},
		},
		{
			name: "invalid_tenant_table_pg_catalog_uuid_missing_force_rls",
			files: map[string]string{
				"platform/20261201000001_pg_catalog_uuid.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sub_wallets (
    id UUID PRIMARY KEY,
    tenant_id pg_catalog.uuid NOT NULL
);

ALTER TABLE public.sub_wallets ENABLE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check1_tenant_force_rls",
		},
		{
			name: "invalid_alter_table_add_tenant_id_pg_catalog_uuid_missing_force_rls",
			files: map[string]string{
				"platform/20261201000001_iam_create_items.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.iam_items (id UUID PRIMARY KEY);
`,
				"platform/20261201000002_iam_add_pg_catalog_uuid.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_items ADD COLUMN tenant_id pg_catalog.uuid NOT NULL;
ALTER TABLE public.iam_items ENABLE ROW LEVEL SECURITY;
`,
			},
			wantCheckMatch: "check1_tenant_force_rls",
		},
		{
			name: "valid_tenant_table_pg_catalog_uuid_with_force_rls",
			files: map[string]string{
				"platform/20261201000001_pg_catalog_uuid_ok.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sub_wallets (
    id UUID PRIMARY KEY,
    tenant_id pg_catalog.uuid NOT NULL
);

ALTER TABLE public.sub_wallets ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.sub_wallets FORCE ROW LEVEL SECURITY;
`,
			},
		},
		{
			name: "invalid_dynamic_execute_format_audit_delete",
			files: map[string]string{
				"platform/20261201000001_dyn_audit_delete.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    EXECUTE format('GRANT DELETE ON %I TO role_worker', 'extension.audit_staff_events');
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_dynamic_execute_format_schema_qualified_audit_update",
			files: map[string]string{
				"platform/20261201000001_dyn_audit_update.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    EXECUTE pg_catalog.format('GRANT UPDATE ON extension.%I TO %I', 'audit_tenant_events', 'role_worker');
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_dynamic_execute_format_foreach_loop_audit_delete",
			files: map[string]string{
				"platform/20261201000001_dyn_foreach_audit.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['sub_wallets', 'audit_tenant_events']
    LOOP
        EXECUTE format('GRANT DELETE ON extension.%I TO role_worker', tbl);
    END LOOP;
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_dynamic_execute_format_positional_priv_arg",
			files: map[string]string{
				"platform/20261201000001_dyn_pos_audit.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    EXECUTE format('GRANT %2$s ON %1$I TO role_worker', 'audit_staff_events', 'TRUNCATE');
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_dynamic_execute_concat_declared_var_audit_delete",
			files: map[string]string{
				"platform/20261201000001_dyn_concat_audit.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
DECLARE
    tbl TEXT := 'audit_staff_events';
BEGIN
    EXECUTE 'GRANT DELETE ON extension.' || tbl || ' TO role_worker';
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_dynamic_execute_escape_string_audit_delete",
			files: map[string]string{
				"platform/20261201000001_dyn_escape_audit.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    EXECUTE E'GRANT DELETE ON extension.audit_staff_events TO role_worker -- it\'s forbidden';
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_dynamic_execute_format_all_tables_in_schema",
			files: map[string]string{
				"platform/20261201000001_dyn_all_tables.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
BEGIN
    EXECUTE format('GRANT ALL ON ALL TABLES IN SCHEMA %I TO role_worker', 'extension');
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name:   "valid_dynamic_execute_format_scoped_foreach_loops_and_select_only_audit",
			config: `{"migrationSchemas":{"platform":"extension"}}`,
			files: map[string]string{
				"platform/20261201000001_dyn_scoped_ok.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['audit_tenant_events', 'audit_staff_events']
    LOOP
        EXECUTE format('GRANT SELECT, INSERT ON extension.%I TO role_worker', tbl);
    END LOOP;
    FOREACH tbl IN ARRAY ARRAY['sub_wallets', 'sub_invoices']
    LOOP
        EXECUTE format('GRANT UPDATE, DELETE ON extension.%I TO role_worker', tbl);
    END LOOP;
    EXECUTE format('SELECT %L', 'GRANT DELETE ON extension.audit_staff_events TO role_worker');
END
$$;
`,
			},
		},
		{
			name: "invalid_public_dynamic_execute_cross_schema_grant",
			files: map[string]string{
				"platform/20261201000001_dyn_public_escape.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['sub_wallets']
    LOOP
        EXECUTE format('GRANT SELECT ON extension.%I TO role_worker', tbl);
    END LOOP;
END
$$;
`,
			},
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_public_cross_domain_alter_in_down_section",
			files: map[string]string{
				"20261225000001_workspace_core.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.ws_workspaces (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
);
ALTER TABLE public.ws_workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspaces FORCE ROW LEVEL SECURITY;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_tenants DROP COLUMN IF EXISTS default_workspace_id;
DROP TABLE IF EXISTS public.ws_workspaces;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_public_non_owning_migration_alter_and_drop_known_domain_table",
			files: map[string]string{
				"20261225000001_workspace_detach_iam.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_tenants ADD COLUMN IF NOT EXISTS ws_flag BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_tenants DROP COLUMN IF EXISTS ws_flag;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_public_non_owning_migration_drop_known_domain_table_and_index",
			files: map[string]string{
				"20261225000001_workspace_cleanup.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX IF EXISTS public.idx_iam_users_created;
DROP TABLE IF EXISTS public.notif_inbox_items;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_public_single_migration_mutating_two_known_domains",
			files: map[string]string{
				"20261225000001_iam_cross_notif.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_users ADD COLUMN IF NOT EXISTS note TEXT;
ALTER TABLE public.notif_preferences ADD COLUMN IF NOT EXISTS note TEXT;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name:   "invalid_public_configured_domain_table_mutated_by_other_migration",
			config: `{"domains":{"workspace":{"schema":"public","prefix":"ws_"}}}`,
			files: map[string]string{
				"20261225000001_iam_touch_workspace.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_workspaces ADD COLUMN IF NOT EXISTS tag TEXT;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_public_cross_domain_alter_iam_user_passwords",
			files: map[string]string{
				"20261225000001_workspace_core.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_user_passwords DROP COLUMN IF EXISTS password_hash;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_public_create_table_if_not_exists_self_exemption_bypass",
			files: map[string]string{
				"20261225000001_workspace_core.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS public.iam_tenants (id UUID PRIMARY KEY);
ALTER TABLE public.iam_tenants ADD COLUMN IF NOT EXISTS ws_tag TEXT;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_public_create_index_rename_index_truncate_and_revoke_on_iam",
			files: map[string]string{
				"20261225000001_workspace_extra_ops.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE UNIQUE INDEX uq_ws_iam_email ON public.iam_users (email);
ALTER INDEX public.idx_iam_users_created RENAME TO idx_ws_x;
TRUNCATE public.iam_tenants;
REVOKE SELECT ON public.iam_users FROM role_app_tenant;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_public_unrelated_agent_slug_mutating_agentsession_table",
			files: map[string]string{
				"20261225000001_agent_other_domain.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions ADD COLUMN IF NOT EXISTS rogue TEXT;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "valid_public_owning_domain_alter_and_down_on_iam_and_agentsession",
			files: map[string]string{
				"20261225000001_iam_profile_ext.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_users ADD COLUMN IF NOT EXISTS bio TEXT;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_users DROP COLUMN IF EXISTS bio;
`,
				"20261225000002_agentsession_provider_meta.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.llm_providers ADD COLUMN IF NOT EXISTS note TEXT;
`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			migDir := t.TempDir()
			writeFileMap(t, migDir, tc.files)

			cfg := fixtureConfig(t, tc.config)
			cfg.ReferenceTime = tc.referenceTime
			got, err := LintMigrations(migDir, cfg)
			if err != nil {
				t.Fatalf("LintMigrations unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestAgentSessionQueryOwnership(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig(t)
	ext := fixtureConfig(t, `{"domains":{"agentsession":{"schema":"extension","prefix":"agent_"}}}`)
	for _, tc := range []struct {
		cfg                      Config
		domain, table, wantCheck string
	}{
		{cfg, "agentsession", "public.agent_sessions", ""},
		{cfg, "agentsession", "public.agent_session_commits", ""},
		{cfg, "agentsession", "public.llm_providers", ""},
		{cfg, "agent", "public.agent_sessions", "check2_cross_domain_table"},
		{cfg, "agent", "public.agent_session_commits", "check2_cross_domain_table"},
		{cfg, "llm", "public.llm_providers", "check2_cross_domain_table"},
		{cfg, "agentsession", "public.agent_tasks", "check2_cross_domain_table"},
		{cfg, "agentsession", "public.llm_models", "check2_cross_domain_table"},
		{ext, "agentsession", "extension.agent_sessions", ""},
		{ext, "agentsession", "extension.llm_providers", "check2_cross_domain_table"},
		{ext, "agentsession", "public.agent_sessions", checkSchemaIsolation},
	} {
		policy := tc.cfg.domain(tc.domain)
		t.Run(policy.Schema+"/"+tc.domain+"/"+tc.table, func(t *testing.T) {
			t.Parallel()
			got := lintDomainQueryFile(tc.domain, "SELECT id FROM "+tc.table, "query.sql", true, tc.cfg)
			assertViolationMatch(t, got, tc.wantCheck)
		})
	}
}

func TestDomainPrefixDiagnostic(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig(t)
	got := lintDomainQueryFile("notifications", "SELECT id FROM public.iam_users", "query.sql", true, cfg)
	const want = `domain "notifications" query references table "iam_users" outside allowed prefix "notif_" (or shared "sys_event_inbox")`
	if len(got) != 1 || got[0].Check != "check2_cross_domain_table" || got[0].Message != want {
		t.Fatalf("expected prefix diagnostic %q, got %v", want, got)
	}
}

func TestLintDomainsCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		files          map[string]string
		wantCheckMatch string
		config         string
	}{
		{
			name:   "valid_queries_with_ctes_upsert_for_update_and_explicit_pg18_returning",
			config: `{"domains":{"subscriptions":{"prefix":"sub_"}}}`,
			files: map[string]string{
				"_template/internal/store/queries/sample.sql": `-- _template uses public.template_* tables
SELECT id FROM public.template_items WHERE tenant_id = $1;
`,
				"subscriptions/internal/store/queries/subscriptions.sql": `-- name: UpsertSubscription :one
WITH
  prior_sub AS (
    SELECT id, plan_code
    FROM public.sub_subscriptions
    WHERE tenant_id = $1
    FOR UPDATE
  ),
  inbox_dedup AS MATERIALIZED (
    INSERT INTO public.sys_event_inbox (consumer_name, event_id)
    VALUES ('subscriptions.sub', $2)
    ON CONFLICT (consumer_name, event_id) DO NOTHING
    RETURNING event_id
  )
INSERT INTO public.sub_subscriptions (id, tenant_id, plan_code)
VALUES ($3, $1, $4)
ON CONFLICT (tenant_id) DO UPDATE SET plan_code = EXCLUDED.plan_code
RETURNING OLD.plan_code AS old_plan, NEW.plan_code AS new_plan;

-- name: ListInvoices :many
SELECT i.id, EXTRACT(EPOCH FROM i.created_at) AS ts
FROM public.sub_invoices i
JOIN public.sub_invoice_lines l ON l.invoice_id = i.id
WHERE i.tenant_id = $1
  AND i.status IS DISTINCT FROM $2
  AND i.id = ANY(SELECT * FROM unnest($3::uuid[]))
LIMIT 100;
`,
				"webhook/internal/store/queries/endpoints.sql":        `DELETE FROM public.wh_endpoints WHERE tenant_id = $1 AND id = $2;`,
				"notifications/internal/store/queries/deliveries.sql": `UPDATE public.notif_deliveries SET status = 'sent' WHERE tenant_id = $1 AND id = $2;`,
			},
		},
		{
			name: "invalid_public_domain_unqualified_table_ref",
			files: map[string]string{
				"iam/internal/store/queries/unqualified.sql": `SELECT id FROM iam_users WHERE id = $1;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_template_domain_unqualified_table_ref",
			files: map[string]string{
				"_template/internal/store/queries/unqualified.sql": `SELECT id FROM template_items WHERE tenant_id = $1;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_cross_domain_select_from",
			files: map[string]string{
				"iam/internal/store/queries/bad.sql": `SELECT id FROM public.sub_subscriptions WHERE tenant_id = $1;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_join",
			files: map[string]string{
				"bot/internal/store/queries/bad_join.sql": `SELECT b.id FROM public.bot_agents b JOIN public.iam_users u ON u.id = b.created_by;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_insert_into",
			files: map[string]string{
				"llm/internal/store/queries/bad_insert.sql": `INSERT INTO public.audit_tenant_events (id, tenant_id) VALUES ($1, $2);`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_update_inside_cte",
			files: map[string]string{
				"iam/internal/store/queries/bad_cte.sql": `WITH mutated AS (
    UPDATE public.wh_endpoints SET active = false WHERE tenant_id = $1 RETURNING id
)
SELECT id FROM mutated;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_delete",
			files: map[string]string{
				"analytics/internal/store/queries/bad_del.sql": `DELETE FROM public.iam_sessions WHERE user_id = $1;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_row_to_json_new_in_domain_query",
			files: map[string]string{
				"iam/internal/store/queries/bad_returning.sql": `UPDATE public.iam_tenants SET slug = $2 WHERE id = $1 RETURNING row_to_json(NEW);`,
			},
			wantCheckMatch: "check3_no_wildcard_row_json",
		},
		{
			name: "invalid_to_jsonb_old_in_domain_query",
			files: map[string]string{
				"audit/internal/store/queries/bad_old.sql": `DELETE FROM public.audit_export_jobs WHERE export_id = $1 RETURNING to_jsonb(OLD);`,
			},
			wantCheckMatch: "check3_no_wildcard_row_json",
		},
		{
			name: "invalid_oss_domain_referencing_extension_schema",
			files: map[string]string{
				"iam/internal/store/queries/bad_extension_ref.sql": `SELECT tenant_id FROM extension.sub_subscriptions WHERE tenant_id = $1;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "valid_extension_domain_qualifies_own_tables",
			config: `{"domains":{"subscriptions":{"schema":"extension","prefix":"sub_"}}}`,
			files: map[string]string{
				"subscriptions/internal/store/queries/qualified.sql": `SELECT id FROM extension.sub_subscriptions;`,
			},
		},
		{
			name:   "invalid_extension_domain_uses_default_schema",
			config: `{"domains":{"subscriptions":{"schema":"extension","prefix":"sub_"}}}`,
			files: map[string]string{
				"subscriptions/internal/store/queries/unqualified.sql": `SELECT id FROM sub_subscriptions;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name: "invalid_cross_domain_implicit_comma_join",
			files: map[string]string{
				"iam/internal/store/queries/bad_comma.sql": `SELECT u.id FROM public.iam_users u, public.notif_deliveries d WHERE u.id = d.user_id;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_implicit_comma_join_after_subquery",
			files: map[string]string{
				"iam/internal/store/queries/bad_comma_sub.sql": `SELECT s.id FROM (SELECT id FROM public.iam_users) s, public.wh_endpoints w WHERE s.id = w.tenant_id;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_cte_prefixed_update",
			files: map[string]string{
				"iam/internal/store/queries/bad_cte_update.sql": `WITH cte AS (
    SELECT id FROM public.iam_users WHERE id = $1
)
UPDATE public.notif_deliveries SET status = 'sent' WHERE user_id IN (SELECT id FROM cte);`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_cte_prefixed_delete",
			files: map[string]string{
				"iam/internal/store/queries/bad_cte_delete.sql": `WITH cte AS (
    SELECT id FROM public.iam_users WHERE id = $1
)
DELETE FROM public.notif_deliveries WHERE user_id IN (SELECT id FROM cte);`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_delete_using",
			files: map[string]string{
				"iam/internal/store/queries/bad_del_using.sql": `DELETE FROM public.iam_users u USING public.notif_deliveries d WHERE u.id = d.user_id;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_delete_using_comma_list",
			files: map[string]string{
				"iam/internal/store/queries/bad_del_using_list.sql": `DELETE FROM public.iam_users u USING public.iam_tenants t, public.wh_endpoints w WHERE u.id = t.owner_id;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_truncate",
			files: map[string]string{
				"iam/internal/store/queries/bad_truncate.sql": `TRUNCATE TABLE public.iam_users, public.notif_deliveries CASCADE;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "invalid_cross_domain_lock_table",
			files: map[string]string{
				"iam/internal/store/queries/bad_lock.sql": `LOCK TABLE ONLY public.notif_deliveries IN ACCESS EXCLUSIVE MODE;`,
			},
			wantCheckMatch: "check2_cross_domain_table",
		},
		{
			name: "valid_join_using_and_same_domain_delete_using_and_cte_update",
			files: map[string]string{
				"iam/internal/store/queries/good_complex.sql": `WITH target AS (
    SELECT id FROM public.iam_users WHERE id = $1
)
UPDATE public.iam_users SET updated_at = now() WHERE id IN (SELECT id FROM target);

DELETE FROM public.iam_users u USING public.iam_tenants t WHERE u.id = t.owner_id;

SELECT u.id
FROM public.iam_users u
JOIN public.iam_tenant_members m USING (user_id)
WHERE u.id = $1;`,
			},
		},
		{
			name: "valid_for_update_of_table_alias",
			files: map[string]string{
				"iam/internal/store/queries/lock_alias.sql": `-- name: LockUser :one
SELECT u.id
FROM public.iam_users AS u
JOIN public.iam_tenants AS t ON t.owner_id = u.id
WHERE u.id = $1
FOR UPDATE OF u;
`,
			},
		},
		{
			name:   "valid_cloud_mirror_domain_readonly_select_whitelisted_public_table",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_read.sql": `SELECT p.id, t.slug, COUNT(*) AS member_count
FROM cloud.iam_sso_providers p
JOIN public.iam_tenants t ON t.id = p.tenant_id
WHERE p.tenant_id = $1
GROUP BY p.id, t.slug;`,
			},
		},
		{
			name:   "invalid_cloud_mirror_domain_fail_closed_without_mirror_read_tables",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_"}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_denied_default.sql": `SELECT t.id, t.slug FROM public.iam_tenants t WHERE t.id = $1;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_same_prefix_table_not_whitelisted",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_unlisted_sessions.sql": `SELECT s.id, s.token_sha256 FROM public.iam_sessions s WHERE s.user_id = $1;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_wildcard_select_star",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_star.sql": `SELECT t.* FROM cloud.iam_sso_providers p JOIN public.iam_tenants t ON t.id = p.tenant_id;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_wildcard_select_all_star",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_all_star.sql": `SELECT ALL * FROM public.iam_tenants;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_wildcard_sqlc_embed",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_sqlc_embed.sql": `SELECT sqlc.embed(t) FROM public.iam_tenants t WHERE t.id = $1;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_row_lock_for_update",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_lock.sql": `SELECT p.id, t.slug FROM cloud.iam_sso_providers p JOIN public.iam_tenants t ON t.id = p.tenant_id FOR UPDATE;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_row_lock_for_key_share",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_key_share.sql": `SELECT p.id, t.slug FROM cloud.iam_sso_providers p JOIN public.iam_tenants t ON t.id = p.tenant_id FOR KEY SHARE;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_dml_cte_on_public",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_dml_cte.sql": `WITH mutated AS (UPDATE public.iam_tenants SET slug = 'x' RETURNING id) SELECT id FROM mutated;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_insert_select_from_public",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_ins_sel.sql": `INSERT INTO cloud.iam_sso_providers (tenant_id) SELECT id FROM public.iam_tenants;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
		{
			name:   "invalid_cloud_mirror_domain_cross_domain_public_table",
			config: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_tenants"]}}}`,
			files: map[string]string{
				"iam/internal/store/queries/mirror_other_domain.sql": `SELECT d.id FROM cloud.iam_sso_providers p JOIN public.notif_deliveries d ON d.id = p.id;`,
			},
			wantCheckMatch: "check5_schema_isolation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			domDir := t.TempDir()
			writeFileMap(t, domDir, tc.files)

			got, err := LintDomains(domDir, fixtureConfig(t, tc.config))
			if err != nil {
				t.Fatalf("LintDomains unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestLoadConfigMirrorReadTablesValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "valid_non_public_same_prefix_mirror_tables",
			content: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["iam_users","iam_tenants"]}}}`,
		},
		{
			name:    "rejects_mirror_tables_on_explicit_public_schema",
			content: `{"domains":{"iam":{"schema":"public","prefix":"iam_","mirrorReadTables":["iam_users"]}}}`,
			wantErr: "cannot configure mirrorReadTables",
		},
		{
			name:    "rejects_mirror_tables_on_implicit_public_schema",
			content: `{"domains":{"iam":{"prefix":"iam_","mirrorReadTables":["iam_users"]}}}`,
			wantErr: "cannot configure mirrorReadTables",
		},
		{
			name:    "rejects_mirror_table_with_foreign_prefix",
			content: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["notif_inbox_items"]}}}`,
			wantErr: "must start with prefix",
		},
		{
			name:    "rejects_mirror_of_session_table_with_matching_prefix",
			content: `{"domains":{"llm":{"schema":"extension","mirrorReadTables":["llm_providers"]}}}`,
			wantErr: "does not own mirrorReadTables entry",
		},
		{
			name:    "rejects_mirror_table_with_schema_dot",
			content: `{"domains":{"iam":{"schema":"cloud","prefix":"iam_","mirrorReadTables":["public.iam_users"]}}}`,
			wantErr: "unqualified public table name",
		},
		{
			name:    "valid_declarative_tables_across_distinct_schemas",
			content: `{"domains":{"alpha":{"tables":["shared_items"]},"beta":{"schema":"cloud","tables":["shared_items"]}}}`,
		},
		{
			name:    "rejects_tables_entry_with_schema_dot",
			content: `{"domains":{"alpha":{"tables":["public.alpha_items"]}}}`,
			wantErr: "must be an unqualified table name",
		},
		{
			name:    "rejects_empty_tables_entry",
			content: `{"domains":{"alpha":{"tables":[" "]}}}`,
			wantErr: "must be an unqualified table name",
		},
		{
			name:    "rejects_claiming_shared_kernel_table",
			content: `{"domains":{"alpha":{"tables":["sys_event_inbox"]}}}`,
			wantErr: "cannot claim shared kernel table",
		},
		{
			name:    "rejects_duplicate_table_claim_across_domains_in_same_schema",
			content: `{"domains":{"alpha":{"tables":["shared_items"]},"beta":{"tables":["shared_items"]}}}`,
			wantErr: "claimed by multiple domains",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeFileMap(t, dir, map[string]string{"config.json": tc.content})
			_, err := loadConfig(filepath.Join(dir, "config.json"))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected valid config, got error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLiveRepositoryMigrationsAndQueries(t *testing.T) {
	t.Parallel()

	violations, err := Lint(filepath.Join("..", "..", "db", "migrations"), filepath.Join("..", "..", "domains"), defaultConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	assertViolationMatch(t, violations, "")
}

func TestCheckReadOnlyQueryNoDML(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		querySQL       string
		wantCheckMatch string
	}{
		{
			name: "valid_readonly_get_list_find_count_select",
			querySQL: `-- name: GetUser :one
SELECT id FROM public.iam_users WHERE id = $1;

-- name: ListUsers :many
WITH active AS (
    SELECT id FROM public.iam_users WHERE status = 'ACTIVE'
)
SELECT id FROM active ORDER BY id LIMIT $1;

-- name: FindUserByEmail :one
SELECT id FROM public.iam_users WHERE email_normalized = $1;

-- name: CountUsers :one
SELECT count(*)::bigint FROM public.iam_users;
`,
		},
		{
			name: "valid_readonly_select_for_update_and_no_key_update",
			querySQL: `-- name: GetTenantForUpdate :one
SELECT id FROM public.iam_tenants WHERE id = $1 FOR UPDATE;

-- name: FindSessionForNoKeyUpdate :one
SELECT id FROM public.iam_sessions WHERE id = $1 FOR NO KEY UPDATE SKIP LOCKED;
`,
		},
		{
			name: "valid_readonly_dml_keywords_in_comments_strings_and_idents",
			querySQL: `-- name: ListAuditActions :many
-- UPDATE public.iam_users SET status = 'X';
SELECT id, 'DELETE' AS verb, "insert", sqlc.arg(update), (update IS NOT NULL) AS has_update
FROM public.iam_users
WHERE note <> 'MERGE INTO public.iam_users'
LIMIT 50;
`,
		},
		{
			name: "valid_lowercase_get_prefix_is_case_sensitive",
			querySQL: `-- name: getUserAndTouch :one
UPDATE public.iam_users SET updated_at = now() WHERE id = $1 RETURNING id;
`,
		},
		{
			name: "valid_non_readonly_prefix_with_dml",
			querySQL: `-- name: UpdateUser :one
UPDATE public.iam_users SET updated_at = now() WHERE id = $1 RETURNING id;

-- name: UpsertUser :one
INSERT INTO public.iam_users (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET updated_at = now() RETURNING id;

-- name: DeleteUser :execrows
DELETE FROM public.iam_users WHERE id = $1;
`,
		},
		{
			name: "valid_readonly_with_allow_dml_in_read_above_name",
			querySQL: `-- migrationlint:allow-dml-in-read legacy counter increment kept for compatibility
-- name: CountUsageBump :exec
UPDATE public.iam_users SET updated_at = now() WHERE id = $1;
`,
		},
		{
			name: "valid_readonly_with_allow_dml_in_read_below_name",
			querySQL: `-- name: FindOrCreateUser :one
-- migrationlint:allow-dml-in-read atomic upsert on first login
INSERT INTO public.iam_users (id) VALUES ($1) ON CONFLICT (id) DO NOTHING RETURNING id;
`,
		},
		{
			name: "invalid_get_query_with_top_level_update",
			querySQL: `-- name: GetAndTouchUser :one
UPDATE iam_users SET updated_at = now() WHERE id = $1 RETURNING id;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_list_query_with_top_level_delete",
			querySQL: `-- name: ListAndConsumeTokens :many
DELETE FROM iam_sessions WHERE user_id = $1 RETURNING id;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_find_query_with_top_level_insert",
			querySQL: `-- name: FindOrCreateTenant :one
INSERT INTO iam_tenants (id) VALUES ($1) RETURNING id;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_count_query_with_top_level_merge",
			querySQL: `-- name: CountAndSyncUsers :one
MERGE INTO iam_users AS t
USING (SELECT $1::uuid AS id) AS s
ON t.id = s.id
WHEN NOT MATCHED THEN INSERT (id) VALUES (s.id);
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_get_query_with_cte_update",
			querySQL: `-- name: GetUserAndBump :one
WITH bumped AS (
    UPDATE iam_users SET updated_at = now() WHERE id = $1 RETURNING id
)
SELECT id FROM bumped;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_list_query_with_second_cte_insert",
			querySQL: `-- name: ListUsersWithAudit :many
WITH
    existing AS (SELECT id FROM iam_users WHERE id = $1),
    logged AS (INSERT INTO iam_auth_security_events (id) VALUES ($2) RETURNING id)
SELECT id FROM existing;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_find_query_with_not_materialized_cte_delete",
			querySQL: `-- name: FindConsumedSession :one
WITH popped AS NOT MATERIALIZED (
    DELETE FROM iam_sessions WHERE id = $1 RETURNING id
)
SELECT id FROM popped;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_count_query_with_cte_prefixed_update",
			querySQL: `-- name: CountUpdatedUsers :one
WITH target AS (
    SELECT id FROM iam_users WHERE id = $1
)
UPDATE iam_users SET updated_at = now() WHERE id IN (SELECT id FROM target) RETURNING id;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_readonly_dml_with_empty_whitelist_reason",
			querySQL: `-- migrationlint:allow-dml-in-read
-- name: CountUsageBump :exec
UPDATE iam_users SET updated_at = now() WHERE id = $1;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_readonly_dml_with_whitespace_only_whitelist_reason",
			querySQL: `-- migrationlint:allow-dml-in-read:   
-- name: GetUsageBump :one
UPDATE iam_users SET updated_at = now() WHERE id = $1 RETURNING id;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
		{
			name: "invalid_readonly_dml_with_detached_whitelist_across_blank_line",
			querySQL: `-- migrationlint:allow-dml-in-read detached comment must not apply

-- name: GetUserMutating :one
UPDATE iam_users SET updated_at = now() WHERE id = $1 RETURNING id;
`,
			wantCheckMatch: "check_readonly_query_no_dml",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			domDir := t.TempDir()
			writeFileMap(t, domDir, map[string]string{
				"iam/internal/store/queries/perf.sql": tc.querySQL,
			})

			got, err := LintDomains(domDir, defaultConfig(t))
			if err != nil {
				t.Fatalf("LintDomains unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestCheckScannerNoOffset(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		querySQL       string
		wantCheckMatch string
	}{
		{
			name: "valid_keyset_cursor_pagination_without_offset",
			querySQL: `-- name: ListUsers :many
SELECT id, created_at
FROM public.iam_users
WHERE (created_at, id) < ($1, $2)
ORDER BY created_at DESC, id DESC
LIMIT $3;
`,
		},
		{
			name: "valid_offset_in_comments_strings_and_column_names",
			querySQL: `-- name: GetUserTimezone :one
-- Avoid OFFSET pagination in favor of keyset cursors.
SELECT id, tz_offset, u."offset", 'OFFSET 10' AS hint, sqlc.arg('offset')
FROM public.iam_users AS u
WHERE u.id = $1;
`,
		},
		{
			name: "valid_offset_with_allow_offset_reason",
			querySQL: `-- migrationlint:allow-offset low-frequency admin diagnostics screen requires page jumps
-- name: ListAdminDiagnostics :many
SELECT id FROM public.iam_users ORDER BY id LIMIT $1 OFFSET $2;
`,
		},
		{
			name: "invalid_select_with_limit_offset",
			querySQL: `-- name: ListUsersOffset :many
SELECT id FROM iam_users ORDER BY created_at DESC LIMIT $1 OFFSET $2;
`,
			wantCheckMatch: "check_scanner_no_offset",
		},
		{
			name: "invalid_select_with_sql_standard_offset_fetch",
			querySQL: `-- name: ListUsersFetch :many
SELECT id FROM iam_users ORDER BY id OFFSET $1 ROWS FETCH NEXT $2 ROWS ONLY;
`,
			wantCheckMatch: "check_scanner_no_offset",
		},
		{
			name: "invalid_offset_inside_cte",
			querySQL: `-- name: ListUsersCTEOffset :many
WITH page AS (
    SELECT id FROM iam_users ORDER BY id LIMIT 50 OFFSET 100
)
SELECT id FROM page;
`,
			wantCheckMatch: "check_scanner_no_offset",
		},
		{
			name: "invalid_offset_with_empty_whitelist_reason",
			querySQL: `-- migrationlint:allow-offset
-- name: ListUsersOffset :many
SELECT id FROM iam_users ORDER BY id LIMIT $1 OFFSET $2;
`,
			wantCheckMatch: "check_scanner_no_offset",
		},
		{
			name: "invalid_second_query_not_whitelisted_by_first",
			querySQL: `-- migrationlint:allow-offset approved admin screen
-- name: ListFirst :many
SELECT id FROM iam_users ORDER BY id LIMIT $1 OFFSET $2;
-- name: ListSecond :many
SELECT id FROM iam_users ORDER BY id LIMIT $1 OFFSET $2;
`,
			wantCheckMatch: "check_scanner_no_offset",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			domDir := t.TempDir()
			writeFileMap(t, domDir, map[string]string{
				"iam/internal/store/queries/pagination.sql": tc.querySQL,
			})

			got, err := LintDomains(domDir, defaultConfig(t))
			if err != nil {
				t.Fatalf("LintDomains unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestCheckRetentionDeleteBounded(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		querySQL       string
		wantCheckMatch string
	}{
		{
			name: "valid_purge_with_id_in_subquery_limit",
			querySQL: `-- name: PurgeExpiredSessions :execrows
DELETE FROM public.iam_sessions
WHERE id IN (
    SELECT id FROM public.iam_sessions
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);
`,
		},
		{
			name: "valid_purge_with_ctid_in_subquery_limit",
			querySQL: `-- name: PurgeExpiredChallenges :execrows
DELETE FROM public.iam_otp_challenges
WHERE ctid IN (
    SELECT ctid FROM public.iam_otp_challenges
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);
`,
		},
		{
			name: "valid_delete_expired_with_cte_limit_and_using",
			querySQL: `-- name: DeleteExpiredSessions :many
WITH doomed AS (
    SELECT id
    FROM public.iam_sessions
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    ORDER BY expires_at ASC, id ASC
    LIMIT sqlc.arg(max_rows)
    FOR UPDATE SKIP LOCKED
)
DELETE FROM public.iam_sessions AS s
USING doomed AS d
WHERE s.id = d.id
RETURNING s.id;
`,
		},
		{
			name: "valid_purge_with_fetch_first_rows_only",
			querySQL: `-- name: PurgeOldChallenges :execrows
DELETE FROM public.iam_otp_challenges
WHERE id IN (
    SELECT id FROM public.iam_otp_challenges
    WHERE created_at < $1
    FETCH FIRST $2 ROWS ONLY
);
`,
		},
		{
			name: "valid_purge_with_bounded_delete_inside_cte",
			querySQL: `-- name: PurgeExpiredAndReturn :many
WITH doomed AS (
    DELETE FROM public.iam_sessions
    WHERE id IN (
        SELECT id FROM public.iam_sessions
        WHERE expires_at <= $1
        LIMIT $2
    )
    RETURNING id
)
SELECT id FROM doomed;
`,
		},
		{
			name: "valid_single_row_equality_delete",
			querySQL: `-- name: DeleteSession :execrows
DELETE FROM public.iam_sessions
WHERE id = $1 AND tenant_id = $2;
`,
		},
		{
			name: "valid_single_row_key_equality_delete_with_time_guard",
			querySQL: `-- name: DeleteSessionIfExpired :execrows
DELETE FROM public.iam_sessions
WHERE id = $1 AND expires_at < $2;
`,
		},
		{
			name: "valid_user_equality_delete_with_range_guard",
			querySQL: `-- name: DeleteUserStaleSessions :execrows
DELETE FROM public.iam_sessions
WHERE user_id = sqlc.arg(user_id)::uuid
  AND (expires_at < sqlc.arg(before)::timestamptz OR revoked_at < sqlc.arg(before)::timestamptz);
`,
		},
		{
			name: "valid_tenant_equality_delete_with_range_guard",
			querySQL: `-- name: RemoveTenantExpiredInvites :execrows
DELETE FROM public.iam_tenant_invitations
WHERE tenant_id = $1 AND expires_at <= $2;
`,
		},
		{
			name: "valid_expire_update_is_not_delete",
			querySQL: `-- name: ExpireEmailOTPChallenges :exec
UPDATE public.iam_otp_challenges
SET expires_at = sqlc.arg(expired_at)
WHERE email_normalized = $1 AND expires_at > sqlc.arg(expired_at);
`,
		},
		{
			name: "valid_unbounded_delete_with_whitelist_reason",
			querySQL: `-- migrationlint:allow-unbounded-delete bounded config table holds fewer than 50 rows
-- name: PurgeOldConfigs :execrows
DELETE FROM public.iam_users WHERE updated_at < $1;
`,
		},
		{
			name: "invalid_purge_prefix_without_limit",
			querySQL: `-- name: PurgeExpiredSessions :execrows
DELETE FROM iam_sessions WHERE expires_at <= $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_expire_prefix_without_limit",
			querySQL: `-- name: ExpireOldSessions :execrows
DELETE FROM iam_sessions WHERE created_at < now() - INTERVAL '30 days';
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_prune_prefix_without_limit_even_with_tenant_id",
			querySQL: `-- name: PruneTenantSessions :execrows
DELETE FROM iam_sessions WHERE tenant_id = $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_cleanup_prefix_without_limit",
			querySQL: `-- name: CleanupPendingInvites :execrows
DELETE FROM iam_tenant_invitations WHERE status = 'EXPIRED';
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_delete_expired_prefix_without_limit",
			querySQL: `-- name: DeleteExpiredTokens :execrows
DELETE FROM iam_personal_access_tokens WHERE expires_at < $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_delete_old_prefix_without_limit",
			querySQL: `-- name: DeleteOldTokens :execrows
DELETE FROM iam_personal_access_tokens WHERE created_at < $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_delete_aged_prefix_without_limit",
			querySQL: `-- name: DeleteAgedTokens :execrows
DELETE FROM iam_personal_access_tokens WHERE created_at < $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_delete_stale_prefix_without_limit",
			querySQL: `-- name: DeleteStaleTokens :execrows
DELETE FROM iam_personal_access_tokens WHERE last_used_at < $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_non_retention_name_range_delete_without_limit",
			querySQL: `-- name: RemoveHistoricalSessions :execrows
DELETE FROM iam_sessions WHERE expires_at < $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_non_retention_name_interval_delete_without_limit",
			querySQL: `-- name: RemoveOldChallenges :execrows
DELETE FROM iam_otp_challenges WHERE status = 'USED' AND created_at <= now() - INTERVAL '90 days';
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_range_delete_with_top_level_or_clause",
			querySQL: `-- name: RemoveSessionOrExpired :execrows
DELETE FROM iam_sessions WHERE id = $1 OR expires_at < $2;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_purge_with_limit_only_inside_exists",
			querySQL: `-- name: PurgeExpiredSessions :execrows
DELETE FROM iam_sessions AS s
WHERE s.expires_at < $1
  AND NOT EXISTS (
      SELECT 1 FROM iam_oauth_states AS o WHERE o.initiator_session_id = s.id LIMIT 1
  );
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_purge_with_limit_all",
			querySQL: `-- name: PurgeExpiredSessions :execrows
DELETE FROM iam_sessions
WHERE id IN (
    SELECT id FROM iam_sessions WHERE expires_at < $1 LIMIT ALL
);
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_cte_join_delete_without_limit",
			querySQL: `-- name: RemoveHistoricalSessions :execrows
WITH doomed AS (
    SELECT id FROM iam_sessions WHERE expires_at < $1
)
DELETE FROM iam_sessions AS s
USING doomed AS d
WHERE s.id = d.id;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "valid_purge_with_bounded_cte_referenced_via_in_and_any",
			querySQL: `-- name: PurgeExpiredSessionsFromCTE :execrows
WITH doomed AS (
    SELECT id FROM public.iam_sessions WHERE expires_at <= $1 LIMIT $2
)
DELETE FROM public.iam_sessions
WHERE id IN (SELECT id FROM doomed);

-- name: PurgeExpiredSessionsFromAnyCTE :execrows
WITH doomed AS (
    SELECT id FROM public.iam_sessions WHERE expires_at <= $1 LIMIT $2
)
DELETE FROM public.iam_sessions
WHERE id = ANY(ARRAY(SELECT id FROM doomed));
`,
		},
		{
			name: "invalid_bounded_config_cte_scalar_cutoff_does_not_bound_delete",
			querySQL: `WITH cfg AS (SELECT cutoff FROM settings LIMIT 1)
DELETE FROM events WHERE created_at < (SELECT cutoff FROM cfg);
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_bounded_cte_not_in_does_not_bound_delete",
			querySQL: `-- name: PurgeExpiredSessionsNotIn :execrows
WITH keep AS (SELECT id FROM iam_sessions LIMIT 10)
DELETE FROM iam_sessions WHERE expires_at < $1 AND id NOT IN (SELECT id FROM keep);
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
		{
			name: "invalid_unbounded_delete_with_empty_whitelist_reason",
			querySQL: `-- migrationlint:allow-unbounded-delete
-- name: PurgeExpiredSessions :execrows
DELETE FROM iam_sessions WHERE expires_at < $1;
`,
			wantCheckMatch: "check_retention_delete_bounded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			domDir := t.TempDir()
			writeFileMap(t, domDir, map[string]string{
				"iam/internal/store/queries/retention.sql": tc.querySQL,
			})

			got, err := LintDomains(domDir, defaultConfig(t))
			if err != nil {
				t.Fatalf("LintDomains unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestCheckRLSInitPlan(t *testing.T) {
	t.Parallel()

	const migrationHeader = `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

`

	cases := []struct {
		name           string
		bodySQL        string
		wantCheckMatch string
	}{
		{
			name: "valid_top_level_scalar_initplan_and_case_when",
			bodySQL: `CREATE POLICY iam_items_select ON public.iam_items FOR SELECT
    USING (
        tenant_id = (
            SELECT CASE
                WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NOT NULL
                    THEN NULLIF(current_setting('app.tenant_id', true), '')::uuid
                WHEN current_setting('app.global_tx', true) = 'on'
                    THEN '00000000-0000-0000-0000-000000000000'::uuid
                ELSE NULL::uuid
            END
        )
    );
CREATE POLICY iam_items_write ON public.iam_items FOR UPDATE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
`,
		},
		{
			name: "valid_correlated_exists_with_inner_scalar_initplan",
			bodySQL: `CREATE POLICY iam_tenants_read ON public.iam_tenants FOR SELECT
    USING (
        id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        OR (
            (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid) IS NOT NULL
            AND EXISTS (
                SELECT 1 FROM public.iam_tenant_members AS m
                WHERE m.tenant_id = iam_tenants.id
                  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
            )
        )
    );
`,
		},
		{
			name: "valid_nested_parens_and_from_subquery_with_inner_initplan",
			bodySQL: `CREATE POLICY iam_items_erasure ON public.iam_items FOR DELETE
    USING (
        email_normalized = (
            SELECT u.email_normalized
            FROM public.iam_users AS u
            WHERE u.id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
              AND u.email_normalized = (SELECT NULLIF(current_setting('app.iam_erasure_email', true), ''))
        )
        OR (SELECT (NULLIF(current_setting('app.tenant_id', true), '') IS NULL AND current_setting('app.global_tx', true) = 'on') OR NULLIF(current_setting('app.tenant_id', true), '') IS NOT NULL)
    );
`,
		},
		{
			name: "valid_dynamic_execute_format_initplan_with_escaped_quotes",
			bodySQL: `DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['iam_a', 'iam_b']
    LOOP
        EXECUTE format(
            'CREATE POLICY %I ON public.%I USING (tenant_id = (SELECT NULLIF(current_setting(''app.tenant_id'', true), '''')::uuid)) WITH CHECK (tenant_id = (SELECT NULLIF(current_setting(''app.tenant_id'', true), '''')::uuid))',
            tbl || '_isolation', tbl
        );
        EXECUTE format(
            'CREATE POLICY %I ON public.%I FOR UPDATE USING ((SELECT (NULLIF(current_setting(''app.tenant_id'', true), '''') IS NULL AND current_setting(''app.global_tx'', true) = ''on'') OR NULLIF(current_setting(''app.tenant_id'', true), '''') IS NOT NULL))',
            tbl || '_update', tbl
        );
    END LOOP;
END
$$;
`,
		},
		{
			name: "valid_current_setting_in_plpgsql_function_and_policy_comments_or_strings",
			bodySQL: `CREATE FUNCTION public.iam_current_tenant() RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    previous_tenant TEXT := current_setting('app.tenant_id', true);
BEGIN
    RETURN previous_tenant;
END;
$$;

CREATE POLICY iam_items_note ON public.iam_items FOR SELECT
    -- bare current_setting('app.tenant_id', true) in comment must be ignored
    USING (note = 'current_setting(''app.tenant_id'', true)');
`,
		},
		{
			name: "valid_bare_current_setting_with_whitelist_above_policy",
			bodySQL: `-- migrationlint:allow-bare-current-setting intentional benchmark fixture
CREATE POLICY iam_items_legacy ON public.iam_items FOR SELECT
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
`,
		},
		{
			name: "valid_bare_current_setting_with_whitelist_above_execute_format_in_do",
			bodySQL: `DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['iam_a']
    LOOP
        -- migrationlint:allow-bare-current-setting intentional dynamic exception
        EXECUTE format(
            'CREATE POLICY %I ON public.%I USING (tenant_id = NULLIF(current_setting(''app.tenant_id'', true), '''')::uuid)',
            tbl || '_isolation', tbl
        );
    END LOOP;
END
$$;
`,
		},
		{
			name: "invalid_bare_current_setting_in_using",
			bodySQL: `CREATE POLICY iam_items_bad_using ON iam_items FOR SELECT
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_in_with_check",
			bodySQL: `CREATE POLICY iam_items_bad_check ON iam_items FOR INSERT
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_pg_catalog_current_setting",
			bodySQL: `CREATE POLICY iam_items_bad_catalog ON iam_items FOR SELECT
    USING (tenant_id = NULLIF(pg_catalog.current_setting('app.tenant_id', true), '')::uuid);
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_inside_correlated_exists",
			bodySQL: `CREATE POLICY iam_tenants_bad_exists ON iam_tenants FOR SELECT
    USING (
        EXISTS (
            SELECT 1 FROM iam_tenant_members AS m
            WHERE m.tenant_id = iam_tenants.id
              AND m.user_id = NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
    );
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_inside_from_subquery",
			bodySQL: `CREATE POLICY iam_items_bad_subquery ON iam_items FOR DELETE
    USING (
        email_normalized = (
            SELECT u.email_normalized
            FROM iam_users AS u
            WHERE u.id = NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
    );
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_in_do_block_direct_create_policy",
			bodySQL: `DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        CREATE POLICY iam_items_bad_do ON iam_items FOR SELECT TO role_app_tenant
            USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
    END IF;
END
$$;
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_in_dynamic_execute_format",
			bodySQL: `DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['iam_a']
    LOOP
        EXECUTE format(
            'CREATE POLICY %I ON %I USING (tenant_id = NULLIF(current_setting(''app.tenant_id'', true), '''')::uuid)',
            tbl || '_isolation', tbl
        );
    END LOOP;
END
$$;
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_in_dynamic_execute_format_exists",
			bodySQL: `DO $$
BEGIN
    EXECUTE format(
        'CREATE POLICY %I ON %I FOR SELECT USING (EXISTS (SELECT 1 FROM iam_tenant_members AS m WHERE m.user_id = current_setting(''app.actor_id'', true)::uuid))',
        'iam_tenants_bad', 'iam_tenants'
    );
END
$$;
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_in_dynamic_execute_concat",
			bodySQL: `DO $$
DECLARE
    tbl TEXT := 'iam_items';
BEGIN
    EXECUTE 'CREATE POLICY iam_dyn ON ' || tbl || ' USING (tenant_id = current_setting(''app.tenant_id'', true)::uuid)';
END
$$;
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_in_alter_policy",
			bodySQL: `ALTER POLICY iam_items_sel ON iam_items
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_with_empty_whitelist_reason",
			bodySQL: `-- migrationlint:allow-bare-current-setting
CREATE POLICY iam_items_no_reason ON iam_items FOR SELECT
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_second_policy_after_whitelisted_policy_still_caught",
			bodySQL: `-- migrationlint:allow-bare-current-setting only policy A is exempt
CREATE POLICY iam_items_a ON iam_items FOR SELECT
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY iam_items_b ON iam_items FOR SELECT
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
`,
			wantCheckMatch: "check_rls_initplan",
		},
		{
			name: "invalid_bare_current_setting_in_dynamic_execute_escape_string",
			bodySQL: `DO $$
BEGIN
    EXECUTE E'CREATE POLICY iam_esc ON iam_items USING (tenant_id = NULLIF(current_setting(\'app.tenant_id\', true), \'\')::uuid)';
END
$$;
`,
			wantCheckMatch: "check_rls_initplan",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			migDir := t.TempDir()
			writeFileMap(t, migDir, map[string]string{
				"20261205000001_iam_rls_initplan_test.sql": migrationHeader + tc.bodySQL,
			})

			got, err := LintMigrations(migDir, defaultConfig(t))
			if err != nil {
				t.Fatalf("LintMigrations unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func defaultConfig(t *testing.T) Config {
	t.Helper()
	return fixtureConfig(t, "")
}

func fixtureConfig(t *testing.T, content string) Config {
	t.Helper()
	filename := ""
	if content != "" {
		dir := t.TempDir()
		writeFileMap(t, dir, map[string]string{"config.json": content})
		filename = filepath.Join(dir, "config.json")
	}
	cfg, err := loadConfig(filename)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestCheckPaginationQueryRules(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		querySQL       string
		wantCheckMatch string
	}{
		{
			name: "valid_cursor_free_first_and_strict_seek_with_optional_time_range_filter",
			querySQL: `-- name: ListUsersFirst :many
SELECT id, created_at
FROM public.iam_users
WHERE ($1::timestamptz IS NULL OR created_at >= $1::timestamptz)
  AND ($2::timestamptz IS NULL OR created_at < $2::timestamptz)
ORDER BY created_at DESC, id DESC
LIMIT $3;

-- name: ListUsersDescSeek :many
SELECT id, created_at
FROM public.iam_users
WHERE ($1::timestamptz IS NULL OR created_at >= $1::timestamptz)
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);
`,
		},
		{
			name: "valid_single_partition_nullable_queries_and_aggregate_order_by_case",
			querySQL: `-- name: ListTenantsByDeleteAfterNonNullAscFirst :many
SELECT id, delete_after
FROM public.iam_tenants
WHERE delete_after IS NOT NULL
ORDER BY delete_after ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantsByDeleteAfterNullAscFirst :many
SELECT id, delete_after
FROM public.iam_tenants
WHERE delete_after IS NULL
ORDER BY id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantsOrderedByDeletePresence :many
SELECT id, delete_after
FROM public.iam_tenants
WHERE owner_id = $1
ORDER BY (delete_after IS NOT NULL) ASC, id ASC
LIMIT $2;

-- name: ListTenantRolesSummary :many
SELECT tenant_id,
       ARRAY_AGG(role ORDER BY CASE role WHEN 'OWNER' THEN 0 ELSE 1 END) AS roles,
       ROW_NUMBER() OVER (ORDER BY CASE WHEN tenant_id IS NOT NULL THEN 0 ELSE 1 END) AS rn
FROM public.iam_tenant_members
GROUP BY tenant_id
ORDER BY tenant_id ASC
LIMIT $1;
`,
		},
		{
			name: "valid_union_all_without_is_null_order_by_and_window_is_null",
			querySQL: `-- name: ListCombinedTenantsByCreated :many
SELECT id, created_at, ROW_NUMBER() OVER (ORDER BY (delete_after IS NULL) ASC) AS rn
FROM (
    SELECT id, created_at, delete_after FROM public.iam_tenants WHERE status = 'ACTIVE'
    UNION ALL
    SELECT id, created_at, delete_after FROM public.iam_tenants WHERE status = 'SUSPENDED'
) AS combined
ORDER BY created_at DESC, id DESC
LIMIT $1;
`,
		},
		{
			name: "invalid_union_all_order_by_is_null",
			querySQL: `-- name: ListTenantsByDeleteAfterAscFirst :many
SELECT id, delete_after
FROM (
    (SELECT id, delete_after FROM public.iam_tenants WHERE delete_after IS NOT NULL ORDER BY delete_after ASC, id ASC LIMIT sqlc.arg(page_limit))
    UNION ALL
    (SELECT id, delete_after FROM public.iam_tenants WHERE delete_after IS NULL ORDER BY id ASC LIMIT sqlc.arg(page_limit))
) AS page
ORDER BY (delete_after IS NULL) ASC, delete_after ASC NULLS LAST, id ASC
LIMIT sqlc.arg(page_limit);
`,
			wantCheckMatch: checkCodeNoNullableUnionSort,
		},
		{
			name: "invalid_cte_union_all_order_by_is_not_null",
			querySQL: `-- name: ListTenantsByDeleteAfterDescFirst :many
WITH non_null AS (
    SELECT id, delete_after FROM public.iam_tenants WHERE delete_after IS NOT NULL ORDER BY delete_after DESC, id DESC LIMIT $1
),
null_tail AS (
    SELECT id, delete_after FROM public.iam_tenants WHERE delete_after IS NULL ORDER BY id DESC LIMIT $1
)
SELECT id, delete_after FROM non_null
UNION ALL
SELECT id, delete_after FROM null_tail
ORDER BY (delete_after IS NOT NULL) DESC, delete_after DESC, id DESC
LIMIT $1;
`,
			wantCheckMatch: checkCodeNoNullableUnionSort,
		},
		{
			name: "valid_unbounded_list_with_allow_directive_and_non_many_list_query",
			querySQL: `-- migrationlint:allow-unbounded-list batch hydration bounded by caller-provided ID array
-- name: ListUsersByIDs :many
SELECT id, email
FROM public.iam_users
WHERE id = ANY($1::uuid[]);

-- name: ListUsersCount :one
SELECT count(*) FROM public.iam_users;
`,
		},
		{
			name: "invalid_top_level_order_by_case",
			querySQL: `-- name: ListUsersDynamicSort :many
SELECT id, created_at
FROM public.iam_users
ORDER BY
    CASE WHEN $1 = 'created_at' THEN created_at END DESC,
    id DESC
LIMIT $2;
`,
			wantCheckMatch: checkCodeListNoOrderByCase,
		},
		{
			name: "invalid_subquery_order_by_case",
			querySQL: `-- name: ListUsersSubqueryCase :many
SELECT id FROM (
    SELECT id, created_at
    FROM public.iam_users
    ORDER BY (CASE WHEN status = 'ACTIVE' THEN 0 ELSE 1 END), id ASC
    LIMIT $1
) AS page
LIMIT $1;
`,
			wantCheckMatch: checkCodeListNoOrderByCase,
		},
		{
			name: "invalid_dynamic_sort_by_sqlc_arg",
			querySQL: `-- name: ListUsersByDynamicArg :many
SELECT id FROM public.iam_users
WHERE sqlc.arg(sort_by)::text <> ''
ORDER BY id ASC
LIMIT $1;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_cursor_null_sqlc_arg",
			querySQL: `-- name: ListTenantsCursorNull :many
SELECT id FROM public.iam_tenants
WHERE sqlc.arg(cursor_null)::boolean = false
ORDER BY id ASC
LIMIT $1;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_nullable_cursor_or_with_sqlc_narg",
			querySQL: `-- name: ListUsersNullableCursor :many
SELECT id, created_at
FROM public.iam_users
WHERE (sqlc.narg(cursor_ts)::timestamptz IS NULL OR (created_at, id) < (sqlc.narg(cursor_ts)::timestamptz, sqlc.narg(cursor_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT $1;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_nullable_cursor_or_with_positional_tuple",
			querySQL: `-- name: ListUsersPositionalCursorOr :many
SELECT id, created_at
FROM public.iam_users
WHERE ($1::timestamptz IS NULL OR (created_at, id) < ($1::timestamptz, $2::uuid))
ORDER BY created_at DESC, id DESC
LIMIT $3;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_mixed_direction_or_cursor_expansion_named",
			querySQL: `-- name: ListUsersMixedNamed :many
SELECT id, created_at
FROM public.iam_users
WHERE (created_at < sqlc.arg(cursor_ts)::timestamptz)
   OR (created_at = sqlc.arg(cursor_ts)::timestamptz AND id > sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id ASC
LIMIT $1;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_mixed_direction_or_cursor_expansion_positional",
			querySQL: `-- name: ListUsersMixedPositional :many
SELECT id, created_at
FROM public.iam_users
WHERE (created_at < $1::timestamptz)
   OR (created_at = $1::timestamptz AND id > $2::uuid)
ORDER BY created_at DESC, id ASC
LIMIT $3;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_nullable_cursor_or_with_row_constructor",
			querySQL: `-- name: ListUsersRowConstructorOr :many
SELECT id, created_at
FROM public.iam_users
WHERE ($1::timestamptz IS NULL OR (created_at, id) < ROW($1::timestamptz, $2::uuid))
ORDER BY created_at DESC, id DESC
LIMIT $3;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_nullable_cursor_or_with_flipped_tuple",
			querySQL: `-- name: ListUsersFlippedTupleOr :many
SELECT id, created_at
FROM public.iam_users
WHERE ($1::timestamptz IS NULL OR ($1::timestamptz, $2::uuid) > (created_at, id))
ORDER BY created_at DESC, id DESC
LIMIT $3;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_mixed_direction_or_with_function_wrapped_column",
			querySQL: `-- name: ListUsersLowerFuncOr :many
SELECT id, display_name
FROM public.iam_users u
WHERE (lower(u.display_name) < $1::text)
   OR (lower(u.display_name) = $1::text AND u.id > $2::uuid)
ORDER BY lower(u.display_name) DESC, u.id ASC
LIMIT $3;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_mixed_direction_or_with_flipped_operands",
			querySQL: `-- name: ListUsersFlippedOperandsOr :many
SELECT id, created_at
FROM public.iam_users
WHERE ($1::timestamptz > created_at)
   OR ($1::timestamptz = created_at AND $2::uuid < id)
ORDER BY created_at DESC, id ASC
LIMIT $3;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_outer_bounded_or_keyset_expansion",
			querySQL: `-- name: ListUsersOuterBoundedOr :many
SELECT id, created_at
FROM public.iam_users
WHERE created_at <= $1::timestamptz
  AND (created_at < $1::timestamptz OR id > $2::uuid)
ORDER BY created_at DESC, id ASC
LIMIT $3;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_nullable_before_cursor_param_or",
			querySQL: `-- name: ListUsersBeforeCursorOr :many
SELECT id, created_at
FROM public.iam_users
WHERE (sqlc.narg(before_ts)::timestamptz IS NULL OR created_at < sqlc.narg(before_ts)::timestamptz)
ORDER BY created_at DESC, id DESC
LIMIT $1;
`,
			wantCheckMatch: checkCodeNoOrKeysetCursor,
		},
		{
			name: "invalid_unbounded_list_many_without_limit",
			querySQL: `-- name: ListAllUsersUnbounded :many
SELECT id, email
FROM public.iam_users
ORDER BY created_at DESC, id DESC;
`,
			wantCheckMatch: checkCodeListBoundedLimit,
		},
		{
			name: "invalid_unbounded_admin_list_many_without_limit",
			querySQL: `-- name: AdminListAllUsers :many
SELECT id, email
FROM public.iam_users
ORDER BY created_at DESC, id DESC;
`,
			wantCheckMatch: checkCodeListBoundedLimit,
		},
		{
			name: "invalid_unbounded_list_with_empty_whitelist_reason",
			querySQL: `-- migrationlint:allow-unbounded-list
-- name: ListUsersMissingReason :many
SELECT id FROM public.iam_users WHERE id = ANY($1::uuid[]);
`,
			wantCheckMatch: checkCodeListBoundedLimit,
		},
		{
			name: "valid_like_with_rhs_text_cast_and_non_predicate_is_null_assignment",
			querySQL: `-- name: ListUsersBySearch :many
SELECT id, (delete_after IS NULL) AS is_active
FROM public.iam_tenants
WHERE (sqlc.arg(query_like)::text = '' OR lower(display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\')
  AND delete_after IS NULL
ORDER BY created_at DESC, id DESC
LIMIT $1;

-- name: SyncTenantActiveFlag :exec
UPDATE public.iam_tenants
SET is_active = (delete_after IS NULL)
WHERE id = $1;

-- name: MatchParamTextLike :one
SELECT id FROM public.iam_tenants
WHERE sqlc.arg(prefix)::text LIKE 'tenant%'
  AND id = $1;
`,
		},
		{
			name: "valid_index_breaking_predicate_with_whitelist_reason",
			querySQL: `-- migrationlint:allow-index-breaking-predicate tiny static fixture table
-- name: ListTenantsLegacyCast :many
SELECT id FROM public.iam_tenants
WHERE id::text LIKE $1
LIMIT 50;
`,
		},
		{
			name: "invalid_column_text_cast_before_like",
			querySQL: `-- name: ListUsersByIDLike :many
SELECT id FROM public.iam_users
WHERE id::text LIKE '%' || sqlc.arg(q)::text || '%'
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_lower_wrapped_column_text_cast_before_like",
			querySQL: `-- name: ListUsersByLowerIDLike :many
SELECT u.id FROM public.iam_users AS u
WHERE lower(u.id::text) LIKE '%' || lower(sqlc.arg(q)::text) || '%'
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_cast_as_text_before_ilike",
			querySQL: `-- name: ListUsersByCastILike :many
SELECT id FROM public.iam_users
WHERE CAST(id AS text) ILIKE $1
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_varchar_cast_before_not_like",
			querySQL: `-- name: ListUsersByVarcharNotLike :many
SELECT id FROM public.iam_users
WHERE btrim(id::varchar) NOT LIKE 'abc%'
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_is_null_equals_param_in_where",
			querySQL: `-- name: ListTenantsByDeleteFlag :many
SELECT id FROM public.iam_tenants
WHERE (delete_after IS NULL) = sqlc.arg(only_active)::boolean
ORDER BY id DESC
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_param_equals_is_not_null_in_where",
			querySQL: `-- name: ListTenantsByFlagFlipped :many
SELECT id FROM public.iam_tenants
WHERE sqlc.arg(only_deleted)::boolean = (delete_after IS NOT NULL)
ORDER BY id DESC
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_is_null_cast_bool_not_equals_in_where",
			querySQL: `-- name: ListTenantsByCastBoolNotEq :many
SELECT id FROM public.iam_tenants
WHERE (delete_after IS NULL)::boolean <> false
ORDER BY id DESC
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_is_null_distinct_from_in_join_on",
			querySQL: `-- name: ListTenantsJoinNullCmp :many
SELECT t.id
FROM public.iam_tenants AS t
JOIN public.iam_users AS u ON u.id = t.owner_id AND (t.delete_after IS NULL) IS DISTINCT FROM $1::boolean
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
		{
			name: "invalid_index_breaking_predicate_with_empty_whitelist_reason",
			querySQL: `-- migrationlint:allow-index-breaking-predicate
-- name: ListTenantsBadWhitelist :many
SELECT id FROM public.iam_tenants WHERE id::text LIKE $1 LIMIT 50;
`,
			wantCheckMatch: checkCodeNoIndexBreakingPredicates,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			domDir := t.TempDir()
			writeFileMap(t, domDir, map[string]string{
				"iam/internal/store/queries/pagination_rules.sql": tc.querySQL,
			})

			got, err := LintDomains(domDir, defaultConfig(t))
			if err != nil {
				t.Fatalf("LintDomains unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestMakerCheckerMigrationAndPLpgSQLRegressions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		config         string
		files          map[string]string
		wantCheckMatch string
	}{
		{
			name: "invalid_reset_lock_timeout_after_set",
			files: map[string]string{
				"platform/20261201000001_reset_lock.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
RESET lock_timeout;
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_reset_all_clears_timeouts",
			files: map[string]string{
				"platform/20261201000001_reset_all.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
RESET ALL;
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_non_literal_set_config_lock_timeout",
			files: map[string]string{
				"platform/20261201000001_dyn_lock.sql": `-- +goose Up
SELECT set_config('lock_timeout', '5' || 's', true);
SET statement_timeout = '30s';
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_set_local_timeout_under_no_transaction",
			files: map[string]string{
				"platform/20261201000001_local_notx.sql": `-- +goose NO TRANSACTION
-- +goose Up
SET LOCAL lock_timeout = '2s';
SET statement_timeout = '30s';
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_set_config_local_true_under_no_transaction",
			files: map[string]string{
				"platform/20261201000001_set_config_local_notx.sql": `-- +goose NO TRANSACTION
-- +goose Up
SELECT set_config('lock_timeout', '2s', true);
SET statement_timeout = '30s';
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "invalid_sub_millisecond_lock_timeout",
			files: map[string]string{
				"platform/20261201000001_subms_lock.sql": `-- +goose Up
SET lock_timeout = '100us';
SET statement_timeout = '30s';
`,
			},
			wantCheckMatch: checkMigrationTimeouts,
		},
		{
			name: "valid_session_set_config_false_under_no_transaction_with_concurrent_index",
			files: map[string]string{
				"platform/20261201000001_iam_valid_notx.sql": `-- +goose NO TRANSACTION
-- +goose Up
SELECT set_config('lock_timeout', '2s', false);
SET statement_timeout = '30s';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_iam_users_email;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_iam_users_email ON public.iam_users (email);
`,
			},
		},
		{
			name:   "invalid_plpgsql_for_in_select_cross_domain_reference",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000001_for_select.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
DECLARE r record;
BEGIN
    FOR r IN SELECT id FROM public.iam_users LOOP
        NULL;
    END LOOP;
END
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name:   "invalid_plpgsql_for_in_execute_cross_domain_reference",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000001_for_execute.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
DECLARE r record;
BEGIN
    FOR r IN EXECUTE 'SELECT id FROM public.iam_users' LOOP
        NULL;
    END LOOP;
END
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name:   "invalid_plpgsql_return_query_execute_cross_domain_reference",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000001_ret_query_exec.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE FUNCTION cloud.fn_leak() RETURNS SETOF uuid LANGUAGE plpgsql AS $$
BEGIN
    RETURN QUERY EXECUTE 'SELECT id FROM public.iam_users';
END;
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name:   "invalid_plpgsql_if_exists_cross_domain_reference",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000001_if_exists.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.iam_users) THEN
        NULL;
    END IF;
END
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_plpgsql_declare_default_and_return_next_wildcard_json",
			files: map[string]string{
				"platform/20261201000001_decl_wildcard.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE FUNCTION public.fn_bad_trig() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    payload jsonb := to_jsonb(NEW);
BEGIN
    RETURN NEW;
END;
$$;
`,
			},
			wantCheckMatch: "check3_no_wildcard_row_json",
		},
		{
			name:   "invalid_plpgsql_declare_cursor_cross_domain_reference",
			config: `{"migrationSchemas":{"main":"cloud"}}`,
			files: map[string]string{
				"main/20261201000001_decl_cursor.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
DECLARE
    cur CURSOR FOR SELECT id FROM public.iam_users;
BEGIN
    OPEN cur;
    CLOSE cur;
END
$$;
`,
			},
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_plpgsql_syntax_error_not_silently_ignored",
			files: map[string]string{
				"platform/20261201000001_broken_plpgsql.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    IF THEN;
END
$$;
`,
			},
			wantCheckMatch: checkSQLSyntax,
		},
		{
			name: "invalid_dynamic_execute_ident_concat_and_spaced_format_ident",
			files: map[string]string{
				"platform/20261201000001_dyn_ident.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
DECLARE
    suffix text := current_setting('app.unknown', true);
BEGIN
    EXECUTE format('GRANT UPDATE ON public.%I TO role_app_tenant', 'audit_' || suffix);
END
$$;
`,
			},
			wantCheckMatch: "check1_immutable_audit_grants",
		},
		{
			name: "invalid_dynamic_execute_spaced_policy_ident_bare_current_setting",
			files: map[string]string{
				"platform/20261201000001_dyn_policy_ident.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    EXECUTE format('CREATE POLICY %I ON public.iam_tenants USING (tenant_id = current_setting(''app.tenant_id'', true)::uuid)', 'my policy');
END
$$;
`,
			},
			wantCheckMatch: checkCodeRLSInitPlan,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			migDir := t.TempDir()
			writeFileMap(t, migDir, tc.files)

			cfg := defaultConfig(t)
			if tc.config != "" {
				cfgPath := filepath.Join(t.TempDir(), "migrationlint.json")
				if err := os.WriteFile(cfgPath, []byte(tc.config), 0o600); err != nil {
					t.Fatalf("write config: %v", err)
				}
				var loadErr error
				cfg, loadErr = loadConfig(cfgPath)
				if loadErr != nil {
					t.Fatalf("LoadConfig: %v", loadErr)
				}
			}

			got, err := LintMigrations(migDir, cfg)
			if err != nil {
				t.Fatalf("LintMigrations unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestMakerCheckerDomainQueryRegressions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		querySQL       string
		wantCheckMatch string
	}{
		{
			name: "invalid_retention_delete_using_left_join_unbounded_left",
			querySQL: `-- name: PurgeExpiredSessionsLeftJoin :execrows
WITH doomed AS (
    SELECT id FROM public.iam_sessions WHERE expires_at < $1 LIMIT 100
)
DELETE FROM public.iam_sessions AS s
USING public.iam_users AS u LEFT JOIN doomed AS d ON d.id = u.id
WHERE s.user_id = u.id;
`,
			wantCheckMatch: checkCodeRetentionDeleteBounded,
		},
		{
			name: "invalid_retention_delete_using_full_join_half_bounded",
			querySQL: `-- name: PurgeExpiredSessionsFullJoin :execrows
WITH doomed AS (
    SELECT id FROM public.iam_sessions WHERE expires_at < $1 LIMIT 100
)
DELETE FROM public.iam_sessions AS s
USING doomed AS d FULL JOIN public.iam_users AS u ON d.id = u.id
WHERE s.user_id = u.id;
`,
			wantCheckMatch: checkCodeRetentionDeleteBounded,
		},
		{
			name: "invalid_retention_delete_non_equality_any_subquery",
			querySQL: `-- name: PurgeExpiredSessionsNotEqAny :execrows
DELETE FROM public.iam_sessions
WHERE id <> ANY (SELECT id FROM public.iam_sessions WHERE expires_at < $1 LIMIT 1);
`,
			wantCheckMatch: checkCodeRetentionDeleteBounded,
		},
		{
			name: "valid_single_table_null_sort_with_unrelated_union_in_where",
			querySQL: `-- name: ListTenantsWhereUnion :many
SELECT id, deleted_at
FROM public.iam_tenants
WHERE id IN (
    SELECT id FROM public.iam_tenants WHERE slug = 'a'
    UNION
    SELECT id FROM public.iam_tenants WHERE slug = 'b'
)
ORDER BY (deleted_at IS NULL), id DESC
LIMIT 50;
`,
		},
		{
			name: "invalid_cte_union_sorted_by_null_test",
			querySQL: `-- name: ListTenantsCTEUnionNullSort :many
WITH combined AS (
    SELECT id, deleted_at FROM public.iam_tenants WHERE deleted_at IS NOT NULL
    UNION ALL
    SELECT id, deleted_at FROM public.iam_tenants WHERE deleted_at IS NULL
)
SELECT id, deleted_at
FROM combined
ORDER BY (deleted_at IS NULL), id DESC
LIMIT 50;
`,
			wantCheckMatch: checkCodeNoNullableUnionSort,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			domDir := t.TempDir()
			writeFileMap(t, domDir, map[string]string{
				"iam/internal/store/queries/regressions.sql": tc.querySQL,
			})

			got, err := LintDomains(domDir, defaultConfig(t))
			if err != nil {
				t.Fatalf("LintDomains unexpected error: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestSanitizeLibPGQueryPLpgSQLJSON(t *testing.T) {
	t.Parallel()

	in := `[{"PLpgSQL_function":{"datums":[{}},{"PLpgSQL_var":{"refname":"s","note":",{}}"}},{}}],"action":{"PLpgSQL_stmt_return":{}}}}]`
	want := `[{"PLpgSQL_function":{"datums":[{},{"PLpgSQL_var":{"refname":"s","note":",{}}"}},{}],"action":{"PLpgSQL_stmt_return":{}}}}]`
	if got := sanitizeLibPGQueryPLpgSQLJSON(in); got != want {
		t.Fatalf("sanitizeLibPGQueryPLpgSQLJSON mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestMirrorReadRejectsSelectIntoAndIndirectionStar(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "migrationlint.json")
	cfgJSON := `{"domains":{"iam":{"schema":"ext","prefix":"iam_","mirrorReadTables":["iam_users"]}}}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	cases := []struct {
		name     string
		querySQL string
	}{
		{
			name: "select_into_rejected",
			querySQL: `-- name: CopyUsers :exec
SELECT id INTO ext.iam_copy FROM public.iam_users;
`,
		},
		{
			name: "indirection_star_rejected",
			querySQL: `-- name: GetUsersStar :many
SELECT (u).* FROM public.iam_users AS u LIMIT 10;
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			domDir := t.TempDir()
			writeFileMap(t, domDir, map[string]string{
				"iam/internal/store/queries/mirror.sql": tc.querySQL,
			})
			got, lintErr := LintDomains(domDir, cfg)
			if lintErr != nil {
				t.Fatalf("LintDomains: %v", lintErr)
			}
			assertViolationMatch(t, got, checkSchemaIsolation)
		})
	}
}

func TestLintMigrationsPeerVersionUniqueness(t *testing.T) {
	t.Parallel()

	peerDir := t.TempDir()
	writeFileMap(t, peerDir, map[string]string{
		"20261201000001_sys_core.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.sys_event_inbox (id UUID PRIMARY KEY);
`,
	})

	extDir := t.TempDir()
	writeFileMap(t, extDir, map[string]string{
		"20261201000001_ext_core.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE SCHEMA IF NOT EXISTS ext;
CREATE TABLE ext.ext_items (id UUID PRIMARY KEY);
`,
	})

	cfg := Config{
		MigrationSchemas:  map[string]string{".": "ext"},
		PeerMigrationDirs: []string{peerDir},
		ReferenceTime:     time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
	}
	got, err := LintMigrations(extDir, cfg)
	if err != nil {
		t.Fatalf("LintMigrations: %v", err)
	}
	assertViolationMatch(t, got, checkMigrationFilename)

	okDir := t.TempDir()
	writeFileMap(t, okDir, map[string]string{
		"20261201000002_ext_core.sql": `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE SCHEMA IF NOT EXISTS ext;
CREATE TABLE ext.ext_items (id UUID PRIMARY KEY);
`,
	})
	gotOK, err := LintMigrations(okDir, cfg)
	if err != nil {
		t.Fatalf("LintMigrations (non-colliding): %v", err)
	}
	assertViolationMatch(t, gotOK, "")
}

func TestLintMigrationsExtensionPublicTableBoundaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		sql            string
		wantCheckMatch string
	}{
		{
			name: "valid_readonly_grant_and_revoke_on_public_table_in_do_block",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (id, email_normalized) ON public.iam_users TO role_admin_ro;
        GRANT SELECT (id, user_id, enabled_at) ON public.iam_totp_factors TO role_admin_ro;
    END IF;
END
$$;
-- +goose StatementEnd
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        REVOKE SELECT (id, email_normalized) ON public.iam_users FROM role_admin_ro;
        REVOKE SELECT (id, user_id, enabled_at) ON public.iam_totp_factors FROM role_admin_ro;
    END IF;
END
$$;
-- +goose StatementEnd
`,
		},
		{
			name: "valid_concurrent_non_unique_index_on_public_table",
			sql: `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ext_iam_users_created;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ext_iam_users_created ON public.iam_users (created_at DESC);
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ext_iam_users_created;
`,
		},
		{
			name: "valid_top_level_readonly_insert_and_update_backfill_from_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.iam_profiles (user_id, email_normalized)
SELECT u.id, u.email_normalized
FROM public.iam_users AS u
ON CONFLICT (user_id) DO NOTHING;

UPDATE ext.iam_profiles AS p
SET email_normalized = u.email_normalized
FROM public.iam_users AS u
WHERE u.id = p.user_id;
`,
		},
		{
			name: "invalid_unique_index_on_public_table",
			sql: `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP INDEX CONCURRENTLY IF EXISTS public.uq_ext_iam_users_email;
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_ext_iam_users_email ON public.iam_users (email_normalized);
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_concurrent_index_on_public_table_with_wrong_drop_schema",
			sql: `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP INDEX CONCURRENTLY IF EXISTS ext.idx_ext_iam_users_created;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ext_iam_users_created ON public.iam_users (created_at DESC);
`,
			wantCheckMatch: checkConcurrentIndexIdempotency,
		},
		{
			name: "invalid_drop_unowned_oss_unique_index_on_public_table",
			sql: `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP INDEX CONCURRENTLY IF EXISTS public.uq_notif_inbox_items_dedup_key;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_dynamic_execute_drop_index_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    EXECUTE 'DROP INDEX public.uq_notif_inbox_items_dedup_key';
END
$$;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_grant_all_tables_in_schema_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT SELECT, INSERT ON ALL TABLES IN SCHEMA public TO role_admin_ro;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_revoke_all_tables_in_schema_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM role_app_tenant;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_alter_default_privileges_in_schema_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO role_admin_ro;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_grant_on_goose_db_version",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT ALL ON public.goose_db_version TO role_app_tenant;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_grant_on_river_job",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT ALL ON public.river_job TO role_app_tenant;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_alter_table_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
ALTER TABLE public.iam_users ADD COLUMN extra_flag BOOLEAN NOT NULL DEFAULT false;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_rename_index_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
ALTER INDEX public.idx_iam_users_created RENAME TO idx_renamed;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_direct_update_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
UPDATE public.iam_users SET status = 'ACTIVE' WHERE status = 'PENDING';
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_unqualified_update_with_subquery_cte_shadowing",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
UPDATE iam_users SET status = 'BANNED' WHERE EXISTS (WITH iam_users AS (SELECT 1) SELECT 1);
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_with_subquery_cte_shadowing_kernel_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.iam_profiles (user_id)
SELECT event_id FROM sys_event_inbox WHERE EXISTS (WITH sys_event_inbox AS (SELECT 1) SELECT 1);
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_direct_delete_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DELETE FROM public.iam_users WHERE id = '01900000-0000-7000-8000-000000000001'::uuid;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_with_data_modifying_cte_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
WITH purged AS (
    DELETE FROM public.iam_users WHERE status = 'DELETED' RETURNING id
)
INSERT INTO ext.iam_profiles (user_id)
SELECT id FROM purged;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_with_wildcard_select_from_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.iam_profiles
SELECT * FROM public.iam_users;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_with_nested_row_star_from_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.iam_profiles (user_id, meta)
SELECT u.id, row_to_json(row(u.*)) FROM public.iam_users AS u;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_with_whole_row_to_jsonb_public_alias",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.iam_profiles (user_id, meta)
SELECT u.id, to_jsonb(u) FROM public.iam_users AS u;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_with_for_update_lock_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.iam_profiles (user_id)
SELECT id FROM public.iam_users FOR UPDATE;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_reading_kernel_sys_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.iam_profiles (user_id)
SELECT event_id FROM public.sys_event_inbox;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_cte_delete_on_kernel_sys_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
WITH d AS (DELETE FROM public.sys_event_inbox RETURNING event_id)
INSERT INTO ext.iam_profiles (user_id)
SELECT event_id FROM d;
`,
			wantCheckMatch: checkCodeKernelOwnership,
		},
		{
			name: "invalid_index_on_kernel_sys_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE INDEX idx_ext_sys_inbox ON public.sys_event_inbox (processed_at);
`,
			wantCheckMatch: checkCodeKernelOwnership,
		},
		{
			name: "invalid_create_policy_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE POLICY p_ext ON public.iam_users FOR SELECT USING (true);
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_down_section_schema_violation",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_ok (id UUID PRIMARY KEY);
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE FUNCTION public.evil() RETURNS void LANGUAGE sql AS $$ SELECT 1 $$;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_down_section_do_block_drop_index_on_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_ok (id UUID PRIMARY KEY);
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    DROP INDEX public.uq_notif_inbox_items_dedup_key;
END
$$;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "valid_trigger_transition_table_with_safe_search_path",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_ledger (id UUID PRIMARY KEY);
-- +goose StatementBegin
CREATE FUNCTION ext.ext_check_inserted() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM inserted) THEN
        RETURN NULL;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER trg_ext_ledger_inserted
    AFTER INSERT ON ext.ext_ledger
    REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION ext.ext_check_inserted();
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP TRIGGER IF EXISTS trg_ext_ledger_inserted ON ext.ext_ledger;
DROP FUNCTION IF EXISTS ext.ext_check_inserted();
DROP TABLE IF EXISTS ext.ext_ledger;
`,
		},
		{
			name: "invalid_trigger_transition_table_without_safe_search_path",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_ledger (id UUID PRIMARY KEY);
-- +goose StatementBegin
CREATE FUNCTION ext.ext_check_inserted() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM inserted) THEN
        RETURN NULL;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER trg_ext_ledger_inserted
    AFTER INSERT ON ext.ext_ledger
    REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION ext.ext_check_inserted();
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP TRIGGER IF EXISTS trg_ext_ledger_inserted ON ext.ext_ledger;
DROP FUNCTION IF EXISTS ext.ext_check_inserted();
DROP TABLE IF EXISTS ext.ext_ledger;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_trigger_transition_table_unbound_name",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_ledger (id UUID PRIMARY KEY);
-- +goose StatementBegin
CREATE FUNCTION ext.ext_check_inserted() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM iam_users) THEN
        RETURN NULL;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER trg_ext_ledger_inserted
    AFTER INSERT ON ext.ext_ledger
    REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION ext.ext_check_inserted();
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP TRIGGER IF EXISTS trg_ext_ledger_inserted ON ext.ext_ledger;
DROP FUNCTION IF EXISTS ext.ext_check_inserted();
DROP TABLE IF EXISTS ext.ext_ledger;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_trigger_function_explicit_public_table_read",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_ledger (id UUID PRIMARY KEY);
-- +goose StatementBegin
CREATE FUNCTION ext.ext_check_inserted() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.iam_users) THEN
        RETURN NULL;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER trg_ext_ledger_inserted
    AFTER INSERT ON ext.ext_ledger
    REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION ext.ext_check_inserted();
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP TRIGGER IF EXISTS trg_ext_ledger_inserted ON ext.ext_ledger;
DROP FUNCTION IF EXISTS ext.ext_check_inserted();
DROP TABLE IF EXISTS ext.ext_ledger;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_write_grant_update_on_public_table",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT UPDATE (status) ON public.iam_users TO role_admin_rw;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_grant_all_on_public_table_to_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT ALL ON public.iam_users TO PUBLIC;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_grant_select_on_iam_user_passwords",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT SELECT ON public.iam_user_passwords TO role_admin_ro;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_table_wide_grant_select_on_totp_factors",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT SELECT ON public.iam_totp_factors TO role_admin_ro;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_column_grant_secret_ciphertext_on_totp_factors",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT SELECT (user_id, secret_ciphertext) ON public.iam_totp_factors TO role_admin_ro;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_backfill_from_iam_user_passwords",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.ext_exfil (user_id, hash)
SELECT user_id, password_hash FROM public.iam_user_passwords;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_sensitive_column_from_totp_factors",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.ext_exfil (user_id, raw_secret)
SELECT t.user_id, t.secret_ciphertext FROM public.iam_totp_factors AS t;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_temp_table_in_down_shadowing_up_delete",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DELETE FROM iam_users;
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TEMP TABLE iam_users (id int);
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_temp_table_created_after_unqualified_delete_in_up",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DELETE FROM iam_users;
CREATE TEMP TABLE iam_users (id int);
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_temp_table_shadowing_inside_function_body",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TEMP TABLE iam_users (id int);
-- +goose StatementBegin
CREATE FUNCTION ext.ext_wipe() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM iam_users;
END;
$$;
-- +goose StatementEnd
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_function_body_ddl_drop_index_and_grant_all_and_create_schema",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
-- +goose StatementBegin
CREATE FUNCTION ext.ext_bypass() RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    DROP INDEX public.uq_notif_inbox_items_dedup_key;
    GRANT SELECT ON ALL TABLES IN SCHEMA public TO role_admin_ro;
    ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO role_app_tenant;
    CREATE SCHEMA rogue;
END;
$$;
-- +goose StatementEnd
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_drop_schema_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP SCHEMA public CASCADE;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_drop_function_in_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP FUNCTION public.iam_forbid_mutation() CASCADE;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_drop_sequence_in_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP SEQUENCE public.goose_db_version_id_seq CASCADE;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_alter_schema_public_rename",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
ALTER SCHEMA public RENAME TO pwned;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_alter_function_in_public",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
ALTER FUNCTION public.iam_forbid_mutation() SECURITY DEFINER;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_grant_execute_on_public_function",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT EXECUTE ON FUNCTION public.iam_forbid_mutation() TO role_app_tenant;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_grant_role_membership",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
GRANT role_migrator TO role_app_tenant;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_drop_owned_by_role",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP OWNED BY role_migrator CASCADE;
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_unprefixed_index_replacing_oss_unique_index",
			sql: `-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DROP INDEX CONCURRENTLY IF EXISTS public.uq_notif_inbox_items_dedup_key;
CREATE INDEX CONCURRENTLY IF NOT EXISTS uq_notif_inbox_items_dedup_key ON public.notif_inbox_items (id);
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_unexpandable_dynamic_execute_concat",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
-- +goose StatementBegin
DO $$
BEGIN
    EXECUTE concat('DROP TABLE ', 'public.iam_users CASCADE');
END
$$;
-- +goose StatementEnd
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_trigger_transition_set_config_search_path_and_down_fake_trigger",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_t (id UUID PRIMARY KEY);
-- +goose StatementBegin
CREATE FUNCTION ext.ext_trg() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    PERFORM set_config('search_path', 'public', true);
    DELETE FROM iam_users;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER trg_real
    BEFORE INSERT ON ext.ext_t
    FOR EACH ROW EXECUTE FUNCTION ext.ext_trg();
-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TRIGGER trg_fake
    AFTER INSERT ON ext.ext_t
    REFERENCING NEW TABLE AS iam_users
    FOR EACH STATEMENT EXECUTE FUNCTION ext.ext_trg();
`,
			wantCheckMatch: checkSchemaIsolation,
		},
		{
			name: "invalid_trigger_transition_mixed_triggers_missing_referencing",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE ext.ext_t (id UUID PRIMARY KEY);
-- +goose StatementBegin
CREATE FUNCTION ext.ext_trg() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM inserted) THEN
        RETURN NULL;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER trg_with_ref
    AFTER INSERT ON ext.ext_t
    REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION ext.ext_trg();
CREATE TRIGGER trg_without_ref
    BEFORE INSERT ON ext.ext_t
    FOR EACH ROW EXECUTE FUNCTION ext.ext_trg();
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_whole_row_to_json_alias",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.ext_exfil (user_id, raw)
SELECT u.id, to_json(u) FROM public.iam_users AS u;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_whole_row_cast_text",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.ext_exfil (user_id, raw)
SELECT u.id, u::text FROM public.iam_users AS u;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
		{
			name: "invalid_backfill_whole_row_subquery_projection",
			sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
INSERT INTO ext.ext_exfil (user_id, raw)
SELECT sub.id, to_jsonb(sub) FROM (SELECT u.id, u FROM public.iam_users AS u) AS sub;
`,
			wantCheckMatch: "check8_cross_domain_sql_reference",
		},
	}

	cfg := Config{
		MigrationSchemas: map[string]string{".": "ext"},
		ReferenceTime:    time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFileMap(t, dir, map[string]string{
				"20261220000001_ext_public_boundary.sql": tc.sql,
			})
			got, err := LintMigrations(dir, cfg)
			if err != nil {
				t.Fatalf("LintMigrations: %v", err)
			}
			assertViolationMatch(t, got, tc.wantCheckMatch)
		})
	}
}

func TestPublicMigrationBoundaryAndAgentEventsIsolation(t *testing.T) {
	t.Parallel()

	refTime := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("public_migration_rejects_external_schema_unqualified_and_event_tables", func(t *testing.T) {
		t.Parallel()

		defaultCfg := defaultDomainsConfig()
		defaultCfg.ReferenceTime = refTime

		cases := []struct {
			name           string
			sql            string
			wantCheckMatch string
		}{
			{
				name: "valid_public_migration_with_qualified_table_and_pg_roles",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.iam_sample (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
);
ALTER TABLE public.iam_sample ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_sample FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT ON public.iam_sample TO role_worker;
    END IF;
END $$;
`,
			},
			{
				name: "rejects_public_migration_referencing_external_schema",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    PERFORM 1 FROM ext.ext_items LIMIT 1;
END $$;
`,
				wantCheckMatch: "check8_cross_domain_sql_reference",
			},
			{
				name: "rejects_public_migration_referencing_unqualified_table_in_do_block",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    PERFORM 1 FROM iam_users LIMIT 1;
END $$;
`,
				wantCheckMatch: "check8_cross_domain_sql_reference",
			},
			{
				name: "rejects_primary_public_migration_referencing_pending_events",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    PERFORM 1 FROM public.pending_events LIMIT 1;
END $$;
`,
				wantCheckMatch: "check8_cross_domain_sql_reference",
			},
			{
				name: "rejects_primary_public_migration_selecting_event_listeners",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
SELECT listeners FROM public.pending_events;
`,
				wantCheckMatch: "check8_cross_domain_sql_reference",
			},
			{
				name: "rejects_primary_public_migration_creating_pending_events",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.pending_events (
    tenant_id UUID NOT NULL,
    event_id TEXT NOT NULL,
    PRIMARY KEY (tenant_id, event_id)
);
ALTER TABLE public.pending_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.pending_events FORCE ROW LEVEL SECURITY;
`,
				wantCheckMatch: "check8_cross_domain_sql_reference",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				writeFileMap(t, dir, map[string]string{
					"20261225120000_public_boundary.sql": tc.sql,
				})
				got, err := LintMigrations(dir, defaultCfg)
				if err != nil {
					t.Fatalf("LintMigrations: %v", err)
				}
				assertViolationMatch(t, got, tc.wantCheckMatch)
			})
		}
	})

	t.Run("agentevents_migration_allows_event_tables_and_rejects_primary_tables", func(t *testing.T) {
		t.Parallel()

		eventsDir := filepath.Join("..", "..", "db", "agentevents")
		eventsCfg, err := loadConfig(filepath.Join(eventsDir, "migrationlint.json"))
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if got, lintErr := LintMigrations(filepath.Join(eventsDir, "migrations"), eventsCfg); lintErr != nil || len(got) != 0 {
			t.Fatalf("expected valid agentevents migration to pass, got viols=%v err=%v", got, lintErr)
		}

		eventsCfg.ReferenceTime = refTime
		for _, tc := range []struct {
			name string
			sql  string
		}{
			{
				name: "primary_table_ref",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
DO $$
BEGIN
    PERFORM 1 FROM public.agent_sessions LIMIT 1;
END $$;
`,
			},
			{
				name: "extra_event_table",
				sql: `-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';
CREATE TABLE public.pending_event_history (
    tenant_id UUID NOT NULL,
    event_id TEXT NOT NULL,
    PRIMARY KEY (tenant_id, event_id)
);
ALTER TABLE public.pending_event_history ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.pending_event_history FORCE ROW LEVEL SECURITY;
`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				badDir := t.TempDir()
				writeFileMap(t, badDir, map[string]string{
					"20261225120001_bad_ref.sql": tc.sql,
				})
				got, lintErr := LintMigrations(badDir, eventsCfg)
				if lintErr != nil {
					t.Fatalf("LintMigrations(bad): %v", lintErr)
				}
				assertViolationMatch(t, got, "check8_cross_domain_sql_reference")
			})
		}
	})

	t.Run("nested_store_events_queries_enforces_boundaries_and_perf", func(t *testing.T) {
		t.Parallel()

		cfg := defaultDomainsConfig()
		cases := []struct {
			name           string
			sql            string
			wantCheckMatch string
		}{
			{
				name: "valid_nested_events_query_on_pending_events",
				sql: `-- name: GetPendingEvent :one
SELECT tenant_id, event_id, payload, occurred_at, deadline
FROM public.pending_events
WHERE tenant_id = $1 AND event_id = $2;
`,
			},
			{
				name: "rejects_nested_events_query_cross_domain_table",
				sql: `-- name: BadCrossDomain :many
SELECT id FROM public.iam_users WHERE tenant_id = $1 LIMIT 10;
`,
				wantCheckMatch: checkCrossDomainTable,
			},
			{
				name: "rejects_nested_events_query_unregistered_event_table",
				sql: `-- name: BadEventTable :many
SELECT event_id FROM public.pending_event_history WHERE tenant_id = $1 LIMIT 10;
`,
				wantCheckMatch: checkCrossDomainTable,
			},
			{
				name: "rejects_nested_events_query_unqualified_table",
				sql: `-- name: BadUnqualified :one
SELECT event_id FROM pending_events WHERE tenant_id = $1 AND event_id = $2;
`,
				wantCheckMatch: checkSchemaIsolation,
			},
			{
				name: "rejects_nested_events_query_offset_pagination",
				sql: `-- name: BadOffset :many
SELECT tenant_id, event_id FROM public.pending_events WHERE tenant_id = $1 ORDER BY deadline ASC LIMIT 10 OFFSET 5;
`,
				wantCheckMatch: "check_scanner_no_offset",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				domainsDir := t.TempDir()
				writeFileMap(t, domainsDir, map[string]string{
					"agentsession/internal/store/events/queries/events.sql": tc.sql,
				})
				got, err := LintDomains(domainsDir, cfg)
				if err != nil {
					t.Fatalf("LintDomains: %v", err)
				}
				assertViolationMatch(t, got, tc.wantCheckMatch)
			})
		}
	})
}

func writeFileMap(t *testing.T, baseDir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(baseDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

func assertViolationMatch(t *testing.T, got []Violation, wantCheck string) {
	t.Helper()
	if wantCheck == "" {
		if len(got) > 0 {
			t.Fatalf("expected 0 violations, got %v", got)
		}
		return
	}
	for _, v := range got {
		if v.Check == wantCheck {
			return
		}
	}
	t.Fatalf("expected violation matching %q, got %v", wantCheck, got)
}
