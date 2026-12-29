-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_session_commits_execution_origin;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_session_commits_execution_origin
    ON public.agent_session_commits (tenant_id, source_event_id)
    WHERE source_event_id IS NOT NULL AND starts_with(source_event_id, 'execution:');

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_session_commits_execution_origin;
