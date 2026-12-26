-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Drop the global GIN expression index on tool instance IDs. Queries always filter by
-- (tenant_id, agent_session_id, commit_type) using idx_agent_session_commits_tenant_session_type_commit,
-- so maintaining the global GIN index on every tool commit adds write contention without serving scans.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_session_commits_tool_instances;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_agent_session_commits_tool_instances;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_session_commits_tool_instances
    ON public.agent_session_commits USING gin (jsonb_path_query_array(
        CASE commit_type WHEN 'Work.CompletedTool' THEN payload -> 'call' ELSE payload -> 'calls' END,
        '$[*].instance_id'
    ))
    WHERE commit_type IN ('Work.CompletedTool', 'Snapshot.PendingTools');
