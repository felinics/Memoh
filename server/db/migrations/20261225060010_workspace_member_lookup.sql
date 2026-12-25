-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Seek personal registrations for discovery and credential revocation.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_personal_owner;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_personal_owner
    ON public.ws_workspaces (tenant_id, owner_user_id, id) WHERE owner_user_id IS NOT NULL;

-- Deleting a team workspace clears its grants across members.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_grants_workspace;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_grants_workspace
    ON public.ws_workspace_grants (tenant_id, workspace_id);

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_grants_workspace;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_personal_owner;
