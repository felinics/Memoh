-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- All existing registrations refer to user machines. Ownership is independent.
ALTER TABLE public.ws_workspaces
    ADD COLUMN provider TEXT NOT NULL DEFAULT 'user_machine',
    ADD CONSTRAINT chk_ws_workspaces_provider CHECK (provider IN ('user_machine', 'managed')) NOT VALID;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Never reinterpret a managed registration as a daemon target on downgrade.
SET LOCAL statement_timeout = '2s';
ALTER TABLE public.ws_workspaces ADD CONSTRAINT ws_machine_only_rollback CHECK (provider = 'user_machine') NOT VALID;
ALTER TABLE public.ws_workspaces VALIDATE CONSTRAINT ws_machine_only_rollback;
ALTER TABLE public.ws_workspaces DROP COLUMN provider;
