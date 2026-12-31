-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

BEGIN;

ALTER TABLE public.ws_workspaces
    VALIDATE CONSTRAINT chk_ws_workspaces_registration_attempt;

COMMIT;

DROP INDEX CONCURRENTLY IF EXISTS public.uq_ws_workspaces_registration_attempt;
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_ws_workspaces_registration_attempt
    ON public.ws_workspaces (tenant_id, registration_attempt_id)
    WHERE registration_attempt_id IS NOT NULL;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.uq_ws_workspaces_registration_attempt;
