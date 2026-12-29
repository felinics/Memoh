-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Validate constraints under SHARE UPDATE EXCLUSIVE lock.
BEGIN;

ALTER TABLE public.ws_workspaces
    VALIDATE CONSTRAINT chk_ws_workspaces_owner_scope;

ALTER TABLE public.ws_workspaces
    VALIDATE CONSTRAINT chk_ws_workspaces_owner_pair;

ALTER TABLE public.ws_workspace_enrollments
    VALIDATE CONSTRAINT chk_ws_workspace_enrollments_owner_scope;

ALTER TABLE public.ws_workspace_pairings
    VALIDATE CONSTRAINT chk_ws_workspace_pairings_owner_scope;

COMMIT;

-- Replace the tenant-wide page index with scope-partitioned covering indexes built concurrently.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_workspaces_user_page;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_workspaces_user_page
    ON public.ws_workspaces (tenant_id, owner_user_id, id)
    INCLUDE (registered_at, lifecycle, access_revision, name, owner_scope)
    WHERE lifecycle <> 'deleted' AND owner_scope = 'user';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_workspaces_tenant_page;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_workspaces_tenant_page
    ON public.ws_workspaces (tenant_id, id)
    INCLUDE (registered_at, lifecycle, access_revision, name, owner_scope, owner_user_id)
    WHERE lifecycle <> 'deleted' AND owner_scope = 'tenant';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_workspaces_page;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_workspaces_page;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_workspaces_page
    ON public.ws_workspaces (tenant_id, id)
    INCLUDE (registered_at, lifecycle, access_revision, name)
    WHERE lifecycle <> 'deleted';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_workspaces_tenant_page;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_workspaces_user_page;
