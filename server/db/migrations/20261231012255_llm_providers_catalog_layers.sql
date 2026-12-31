-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.llm_providers
    ADD COLUMN model_reference_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN extra_model_ids_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN model_overrides_json JSONB NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE public.llm_providers
    ADD CONSTRAINT chk_llm_providers_catalog_layers CHECK (
        jsonb_typeof(model_reference_json) = 'object'
        AND jsonb_typeof(extra_model_ids_json) = 'array'
        AND jsonb_typeof(model_overrides_json) = 'array'
        AND (
            protocol <> 'acp' OR (
                model_reference_json = '{}'::jsonb
                AND extra_model_ids_json = '[]'::jsonb
                AND model_overrides_json = '[]'::jsonb
            )
        )
    ) NOT VALID;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            model_reference_json,
            extra_model_ids_json,
            model_overrides_json
        ) ON public.llm_providers TO role_admin_ro;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            model_reference_json,
            extra_model_ids_json,
            model_overrides_json
        ) ON public.llm_providers TO role_system_ro;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Rollback removes the catalog-layer check constraint and columns added by Up.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.llm_providers DROP CONSTRAINT IF EXISTS chk_llm_providers_catalog_layers;

-- Rollback removes the catalog-layer columns added by Up.
-- squawk-ignore ban-drop-column
ALTER TABLE public.llm_providers
    DROP COLUMN IF EXISTS model_overrides_json,
    DROP COLUMN IF EXISTS extra_model_ids_json,
    DROP COLUMN IF EXISTS model_reference_json;
