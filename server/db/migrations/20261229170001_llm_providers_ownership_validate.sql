-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.llm_providers
    VALIDATE CONSTRAINT chk_llm_providers_owner_scope;

ALTER TABLE public.llm_providers
    VALIDATE CONSTRAINT chk_llm_providers_owner_shape;

ALTER TABLE public.llm_providers
    VALIDATE CONSTRAINT chk_llm_providers_acp_shape_v2;

-- Superseded by validated superset constraint chk_llm_providers_acp_shape_v2.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.llm_providers DROP CONSTRAINT IF EXISTS llm_providers_acp_shape;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.llm_providers
    ADD CONSTRAINT llm_providers_acp_shape CHECK (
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
    ) NOT VALID;
