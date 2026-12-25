-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Zero dimensions denote pipe-based commands. A positive pair requests a PTY.
ALTER TABLE public.ws_terminals
    ADD COLUMN pty_rows INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN pty_cols INTEGER NOT NULL DEFAULT 0,
    ADD CONSTRAINT chk_ws_terminals_pty_dimensions CHECK (
        (pty_rows = 0 AND pty_cols = 0)
        OR (pty_rows BETWEEN 1 AND 32767 AND pty_cols BETWEEN 1 AND 32767)
    ) NOT VALID;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Preserve the mode of every retained interactive record.
-- Constraint validation scans every tenant even under forced row security.
-- Bound the exclusive scan. Abort atomically on timeout so that existing PTYs
-- can still finish and only retry a downgrade during a maintenance window.
SET LOCAL statement_timeout = '2s';
ALTER TABLE public.ws_terminals
    ADD CONSTRAINT chk_ws_terminals_no_interactive CHECK (pty_rows = 0 AND pty_cols = 0) NOT VALID;
ALTER TABLE public.ws_terminals VALIDATE CONSTRAINT chk_ws_terminals_no_interactive;

ALTER TABLE public.ws_terminals
    DROP CONSTRAINT chk_ws_terminals_no_interactive,
    DROP CONSTRAINT chk_ws_terminals_pty_dimensions,
    DROP COLUMN pty_rows,
    DROP COLUMN pty_cols;
