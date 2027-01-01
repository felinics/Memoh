-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_enrollments_exchange;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_enrollments_exchange
    ON public.ws_workspace_enrollments (tenant_id, expires_at, id)
    WHERE redeemed_at IS NULL AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_enrollments_actor_protocol;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_enrollments_actor_protocol
    ON public.ws_workspace_enrollments (tenant_id, created_by_actor_id, protocol_version)
    WHERE redeemed_at IS NULL AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_enrollments_actor_protocol;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_enrollments_exchange;
