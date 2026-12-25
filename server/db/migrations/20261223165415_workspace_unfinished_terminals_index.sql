-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_terminals_unfinished;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_terminals_unfinished
    ON public.ws_terminals (tenant_id, workspace_id) WHERE result IS NULL;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_terminals_unfinished;
