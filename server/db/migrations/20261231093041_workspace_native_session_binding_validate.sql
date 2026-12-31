-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

BEGIN;

ALTER TABLE public.ws_workspace_credentials
    VALIDATE CONSTRAINT chk_ws_workspace_credentials_kind;

COMMIT;

-- Enforce at most one active workspace link binding per active parent IAM native session,
-- orthogonal to uq_ws_workspace_credentials_active (at most one active credential per workspace).
DROP INDEX CONCURRENTLY IF EXISTS public.uq_ws_workspace_credentials_active_native_session;
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_ws_workspace_credentials_active_native_session
    ON public.ws_workspace_credentials (native_session_id)
    WHERE native_session_id IS NOT NULL AND revoked_at IS NULL;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX CONCURRENTLY IF EXISTS public.uq_ws_workspace_credentials_active_native_session;
