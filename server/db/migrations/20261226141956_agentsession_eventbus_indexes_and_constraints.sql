-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_next_await_timeout;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_sessions_next_await_timeout
    ON public.agent_sessions (next_await_timeout_at, tenant_id, id)
    WHERE next_await_timeout_at IS NOT NULL;

BEGIN;

ALTER TABLE public.agent_sessions
    VALIDATE CONSTRAINT chk_agent_sessions_system_origin_turn_clock;
ALTER TABLE public.agent_sessions
    VALIDATE CONSTRAINT chk_agent_sessions_completion_seq;

COMMIT;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_next_await_timeout;
