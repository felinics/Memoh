-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Remove any invalid index left by an interrupted concurrent build.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_llm_providers_tenant_created;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_llm_providers_tenant_created
    ON public.llm_providers (tenant_id, created_at DESC, id DESC);

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_llm_providers_tenant_created;
