-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.llm_providers (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    display_name TEXT NOT NULL
        CHECK (btrim(display_name) <> '' AND char_length(display_name) <= 120),
    protocol TEXT NOT NULL
        CHECK (protocol IN (
            'responses',
            'deepseek_responses',
            'chat_completions',
            'messages',
            'gemini_interactions',
            'acp'
        )),
    config_json JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(config_json) = 'object'),
    -- JSON null means undiscovered. An empty array is an authoritative empty catalog.
    models_json JSONB NOT NULL DEFAULT 'null'::jsonb
        CHECK (jsonb_typeof(models_json) IN ('null', 'array')),
    auth_mode TEXT NOT NULL DEFAULT 'api_key'
        CHECK (auth_mode IN ('api_key', 'none', 'oauth')),
    secret_ciphertext BYTEA,
    secret_hint TEXT NOT NULL DEFAULT ''
        CHECK (char_length(secret_hint) <= 32),
    enabled BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT llm_providers_protocol_shape CHECK (
        CASE protocol
            WHEN 'responses' THEN NOT (config_json ?| ARRAY['store', 'stateless', 'text_reasoning'])
            WHEN 'deepseek_responses' THEN NOT (config_json ?| ARRAY['store', 'stateless', 'text_reasoning', 'organization'])
            WHEN 'chat_completions' THEN
                COALESCE(jsonb_typeof(config_json -> 'base_url') = 'string', false)
                AND COALESCE(btrim(config_json ->> 'base_url'), '') <> ''
            WHEN 'gemini_interactions' THEN
                (config_json - ARRAY['base_url', 'default_model', 'store', 'compaction_strategy']) = '{}'::jsonb
                AND (NOT (config_json ? 'base_url') OR jsonb_typeof(config_json -> 'base_url') = 'string')
                AND (NOT (config_json ? 'default_model') OR jsonb_typeof(config_json -> 'default_model') = 'string')
                AND (NOT (config_json ? 'store') OR jsonb_typeof(config_json -> 'store') = 'boolean')
                AND (NOT (config_json ? 'compaction_strategy') OR jsonb_typeof(config_json -> 'compaction_strategy') = 'object')
            ELSE true
        END
    ),

    CONSTRAINT llm_providers_secret_shape CHECK (
        (secret_ciphertext IS NULL AND secret_hint = '')
        OR (
            secret_ciphertext IS NOT NULL
            AND octet_length(secret_ciphertext) > 0
            AND secret_hint <> ''
        )
    ),

    CONSTRAINT llm_providers_auth_state CHECK (
        (
            protocol <> 'acp'
            AND auth_mode = 'api_key'
            AND (NOT enabled OR secret_ciphertext IS NOT NULL)
        )
        OR (
            protocol <> 'acp'
            AND auth_mode = 'none'
            AND secret_ciphertext IS NULL
            AND COALESCE(jsonb_typeof(config_json -> 'base_url') = 'string', false)
            AND COALESCE(btrim(config_json ->> 'base_url'), '') <> ''
        )
        OR (
            protocol = 'acp'
            AND auth_mode = 'none'
            AND secret_ciphertext IS NULL
        )
    ),

    CONSTRAINT llm_providers_acp_shape CHECK (
        protocol <> 'acp' OR (
            models_json = 'null'::jsonb
            AND (config_json - ARRAY[
                'environment_id',
                'command',
                'args',
                'default_config_overrides',
                'cached_config_options'
            ]) = '{}'::jsonb
            AND COALESCE(jsonb_typeof(config_json -> 'environment_id') = 'string', false)
            AND COALESCE(btrim(config_json ->> 'environment_id'), '') <> ''
            AND COALESCE(jsonb_typeof(config_json -> 'command') = 'string', false)
            AND COALESCE(btrim(config_json ->> 'command'), '') <> ''
            AND (
                NOT (config_json ? 'args')
                OR jsonb_typeof(config_json -> 'args') = 'array'
            )
            AND (
                NOT (config_json ? 'default_config_overrides')
                OR jsonb_typeof(config_json -> 'default_config_overrides') = 'object'
            )
            AND (
                NOT (config_json ? 'cached_config_options')
                OR jsonb_typeof(config_json -> 'cached_config_options') = 'array'
            )
        )
    )
);

CREATE INDEX idx_llm_providers_tenant_updated
    ON public.llm_providers (tenant_id, updated_at DESC, id DESC);

CREATE UNIQUE INDEX uq_llm_providers_tenant_display_name
    ON public.llm_providers (tenant_id, lower(btrim(display_name)));

ALTER TABLE public.llm_providers ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.llm_providers FORCE ROW LEVEL SECURITY;

CREATE POLICY llm_providers_select ON public.llm_providers
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY llm_providers_insert ON public.llm_providers
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY llm_providers_update ON public.llm_providers
    FOR UPDATE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY llm_providers_delete ON public.llm_providers
    FOR DELETE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

REVOKE ALL ON TABLE public.llm_providers FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.llm_providers TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT ON public.llm_providers TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            display_name,
            protocol,
            config_json,
            models_json,
            auth_mode,
            secret_hint,
            enabled,
            created_at,
            updated_at
        ) ON public.llm_providers TO role_admin_ro;

        CREATE POLICY llm_providers_admin_read ON public.llm_providers
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            display_name,
            protocol,
            config_json,
            models_json,
            auth_mode,
            secret_hint,
            enabled,
            created_at,
            updated_at
        ) ON public.llm_providers TO role_system_ro;

        CREATE POLICY llm_providers_system_read ON public.llm_providers
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.llm_providers;
