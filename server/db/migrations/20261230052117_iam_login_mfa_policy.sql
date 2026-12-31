-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_users
    ADD COLUMN require_login_mfa BOOLEAN NOT NULL DEFAULT TRUE;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_users
    DROP COLUMN IF EXISTS require_login_mfa;
