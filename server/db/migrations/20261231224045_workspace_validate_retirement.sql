-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

BEGIN;
ALTER TABLE public.ws_workspace_credentials
    VALIDATE CONSTRAINT chk_ws_workspace_credentials_no_new_static;
COMMIT;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- No-op: the earlier write fence owns this constraint.
