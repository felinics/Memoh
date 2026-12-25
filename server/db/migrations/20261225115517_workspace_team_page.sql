-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Seek team registrations without scanning other members' personal machines.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_team_page;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ws_team_page
    ON public.ws_workspaces (tenant_id, id) WHERE owner_user_id IS NULL AND lifecycle <> 'deleted';

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.idx_ws_team_page;
