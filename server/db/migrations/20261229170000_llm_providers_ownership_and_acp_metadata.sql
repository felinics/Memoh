-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.llm_providers
    ADD COLUMN owner_scope TEXT NOT NULL DEFAULT 'tenant',
    ADD COLUMN owner_user_id UUID;

ALTER TABLE public.llm_providers
    ADD CONSTRAINT chk_llm_providers_owner_scope CHECK (
        owner_scope IN ('tenant', 'user')
    ) NOT VALID;

ALTER TABLE public.llm_providers
    ADD CONSTRAINT chk_llm_providers_owner_shape CHECK (
        (owner_scope = 'tenant' AND owner_user_id IS NULL)
        OR (
            owner_scope = 'user'
            AND owner_user_id IS NOT NULL
            AND owner_user_id <> '00000000-0000-0000-0000-000000000000'::uuid
        )
    ) NOT VALID;

ALTER TABLE public.llm_providers
    ADD CONSTRAINT chk_llm_providers_acp_shape_v2 CHECK (
        protocol <> 'acp' OR (
            models_json = 'null'::jsonb
            AND (config_json - ARRAY[
                'environment_id',
                'command',
                'args',
                'default_config_overrides',
                'cached_config_options',
                'probed_capabilities',
                'last_probe',
                'cached_usage'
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
            AND (
                NOT (config_json ? 'probed_capabilities')
                OR jsonb_typeof(config_json -> 'probed_capabilities') = 'object'
            )
            AND (
                NOT (config_json ? 'last_probe')
                OR jsonb_typeof(config_json -> 'last_probe') = 'object'
            )
            AND (
                NOT (config_json ? 'cached_usage')
                OR jsonb_typeof(config_json -> 'cached_usage') = 'object'
            )
        )
    ) NOT VALID;

DROP POLICY IF EXISTS llm_providers_select ON public.llm_providers;
DROP POLICY IF EXISTS llm_providers_insert ON public.llm_providers;
DROP POLICY IF EXISTS llm_providers_update ON public.llm_providers;
DROP POLICY IF EXISTS llm_providers_delete ON public.llm_providers;

CREATE POLICY llm_providers_select ON public.llm_providers
    FOR SELECT
    USING (
        tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        AND (
            owner_scope = 'tenant'
            OR owner_user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
        )
    );

CREATE POLICY llm_providers_insert ON public.llm_providers
    FOR INSERT
    WITH CHECK (
        tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        AND (
            owner_scope = 'tenant'
            OR owner_user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
        )
    );

CREATE POLICY llm_providers_update ON public.llm_providers
    FOR UPDATE
    USING (
        tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        AND (
            owner_scope = 'tenant'
            OR owner_user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
        )
    )
    WITH CHECK (
        tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        AND (
            owner_scope = 'tenant'
            OR owner_user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
        )
    );

CREATE POLICY llm_providers_delete ON public.llm_providers
    FOR DELETE
    USING (
        tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        AND (
            owner_scope = 'tenant'
            OR owner_user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
        )
    );

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        DROP POLICY IF EXISTS llm_providers_worker_read ON public.llm_providers;
        CREATE POLICY llm_providers_worker_read ON public.llm_providers
            FOR SELECT TO role_worker
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (owner_scope, owner_user_id) ON public.llm_providers TO role_admin_ro;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (owner_scope, owner_user_id) ON public.llm_providers TO role_system_ro;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP POLICY IF EXISTS llm_providers_worker_read ON public.llm_providers;
DROP POLICY IF EXISTS llm_providers_select ON public.llm_providers;
DROP POLICY IF EXISTS llm_providers_insert ON public.llm_providers;
DROP POLICY IF EXISTS llm_providers_update ON public.llm_providers;
DROP POLICY IF EXISTS llm_providers_delete ON public.llm_providers;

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

-- squawk-ignore ban-drop-constraint
ALTER TABLE public.llm_providers DROP CONSTRAINT IF EXISTS chk_llm_providers_acp_shape_v2;
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.llm_providers DROP CONSTRAINT IF EXISTS chk_llm_providers_owner_shape;
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.llm_providers DROP CONSTRAINT IF EXISTS chk_llm_providers_owner_scope;

-- squawk-ignore ban-drop-column
ALTER TABLE public.llm_providers
    DROP COLUMN IF EXISTS owner_user_id,
    DROP COLUMN IF EXISTS owner_scope;
