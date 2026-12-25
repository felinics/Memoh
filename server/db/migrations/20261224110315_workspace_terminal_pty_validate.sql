-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_terminals VALIDATE CONSTRAINT chk_ws_terminals_pty_dimensions;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Restoring the previous migration removes the constraint and both columns.
