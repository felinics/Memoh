-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Deleting a suffix of the conversation must not make old form IDs reusable.
ALTER TABLE public.agent_sessions
    ADD COLUMN ask_clock BIGINT NOT NULL DEFAULT 0;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions
    DROP COLUMN ask_clock;
