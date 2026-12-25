-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_terminals_finished;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_terminals_finished
    ON public.ws_terminals (finished_at) WHERE result IS NOT NULL;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_terminals_finished;
