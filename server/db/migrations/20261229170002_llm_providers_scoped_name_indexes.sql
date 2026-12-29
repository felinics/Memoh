-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.uq_llm_providers_tenant_scope_display_name;
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_llm_providers_tenant_scope_display_name
    ON public.llm_providers (tenant_id, lower(btrim(display_name)))
    WHERE owner_scope = 'tenant';

DROP INDEX CONCURRENTLY IF EXISTS public.uq_llm_providers_user_scope_display_name;
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_llm_providers_user_scope_display_name
    ON public.llm_providers (tenant_id, owner_user_id, lower(btrim(display_name)))
    WHERE owner_scope = 'user';

DROP INDEX CONCURRENTLY IF EXISTS public.uq_llm_providers_tenant_display_name;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.uq_llm_providers_tenant_display_name;
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_llm_providers_tenant_display_name
    ON public.llm_providers (tenant_id, lower(btrim(display_name)));

DROP INDEX CONCURRENTLY IF EXISTS public.uq_llm_providers_user_scope_display_name;
DROP INDEX CONCURRENTLY IF EXISTS public.uq_llm_providers_tenant_scope_display_name;
