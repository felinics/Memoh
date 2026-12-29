-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Monotonic non-indexed per-session commit sequence bumped on every commit-group
-- write or revert so single-statement fenced mutations re-check the latest committed
-- session tuple under PostgreSQL READ COMMITTED EvalPlanQual while remaining HOT.
ALTER TABLE public.agent_sessions
    ADD COLUMN IF NOT EXISTS commit_seq BIGINT NOT NULL DEFAULT 0;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions
    DROP COLUMN IF EXISTS commit_seq;
