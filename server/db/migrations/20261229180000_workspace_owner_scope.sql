-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Old registrations without a credential retain their existing shared visibility.
-- Constant defaults are metadata-only. New writers always supply both fields.
ALTER TABLE public.ws_workspaces
    ADD COLUMN owner_scope TEXT NOT NULL DEFAULT 'tenant',
    ADD COLUMN owner_user_id UUID,
    ADD CONSTRAINT chk_ws_workspaces_owner_scope CHECK (owner_scope IN ('user', 'tenant')) NOT VALID,
    ADD CONSTRAINT chk_ws_workspaces_owner_pair CHECK (
        (owner_scope = 'user' AND owner_user_id IS NOT NULL AND owner_user_id <> '00000000-0000-0000-0000-000000000000'::uuid)
        OR (owner_scope = 'tenant' AND owner_user_id IS NULL)
    ) NOT VALID;

ALTER TABLE public.ws_workspace_enrollments
    ADD COLUMN owner_scope TEXT NOT NULL DEFAULT 'user',
    ADD CONSTRAINT chk_ws_workspace_enrollments_owner_scope CHECK (owner_scope IN ('user', 'tenant')) NOT VALID;

ALTER TABLE public.ws_workspace_pairings
    ADD COLUMN owner_scope TEXT NOT NULL DEFAULT 'user',
    ADD CONSTRAINT chk_ws_workspace_pairings_owner_scope CHECK (owner_scope IN ('user', 'tenant')) NOT VALID;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Only for isolated round trips. Column removal also removes dependent checks.
ALTER TABLE public.ws_workspace_pairings DROP COLUMN IF EXISTS owner_scope;
ALTER TABLE public.ws_workspace_enrollments DROP COLUMN IF EXISTS owner_scope;
ALTER TABLE public.ws_workspaces DROP COLUMN IF EXISTS owner_user_id, DROP COLUMN IF EXISTS owner_scope;
