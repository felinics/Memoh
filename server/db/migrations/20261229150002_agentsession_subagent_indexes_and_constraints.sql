-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_parent_updated;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_sessions_parent_updated
    ON public.agent_sessions (tenant_id, actor_id, parent_session_id, updated_at DESC, id DESC)
    WHERE parent_session_id IS NOT NULL AND conversation_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_root_updated;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_sessions_root_updated
    ON public.agent_sessions (tenant_id, actor_id, updated_at DESC, id DESC)
    WHERE parent_session_id IS NULL AND actor_id IS NOT NULL AND conversation_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_parent_lookup;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_sessions_parent_lookup
    ON public.agent_sessions (tenant_id, parent_session_id)
    WHERE parent_session_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_root_lookup;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_sessions_root_lookup
    ON public.agent_sessions (tenant_id, root_session_id)
    WHERE root_session_id IS NOT NULL;

BEGIN;

ALTER TABLE public.agent_sessions
    VALIDATE CONSTRAINT chk_agent_sessions_session_type;
ALTER TABLE public.agent_sessions
    VALIDATE CONSTRAINT chk_agent_sessions_hierarchy;
ALTER TABLE public.agent_sessions
    VALIDATE CONSTRAINT fk_agent_sessions_parent;
ALTER TABLE public.agent_sessions
    VALIDATE CONSTRAINT fk_agent_sessions_root;

COMMIT;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_root_lookup;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_parent_lookup;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_root_updated;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_sessions_parent_updated;
