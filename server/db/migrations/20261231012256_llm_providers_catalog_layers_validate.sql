-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.llm_providers
    VALIDATE CONSTRAINT chk_llm_providers_catalog_layers;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- PostgreSQL cannot revert a validated CHECK constraint back to NOT VALID;
-- rolling back the preceding migration drops chk_llm_providers_catalog_layers.
