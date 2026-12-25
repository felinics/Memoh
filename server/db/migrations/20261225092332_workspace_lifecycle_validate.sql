-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_workspaces VALIDATE CONSTRAINT chk_ws_workspaces_lifecycle;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- The preceding migration removes the columns and their constraint together.
