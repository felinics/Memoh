-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Clean-break email-change unification removes the obsolete dual-code track so
-- all sessions verify only the candidate new mailbox after fresh step-up and
-- receive a cancelable security alert on the current mailbox. No live queries
-- read or write these columns after this release.
ALTER TABLE public.iam_email_change_requests
    -- Obsolete dual-code flag removed in unified email-change flow.
    -- squawk-ignore ban-drop-column
    DROP COLUMN IF EXISTS requires_old_email_confirm,
    -- Obsolete old-mailbox code HMAC removed in unified email-change flow.
    -- squawk-ignore ban-drop-column
    DROP COLUMN IF EXISTS old_email_code_hmac,
    -- Obsolete old-mailbox confirmation timestamp removed in unified email-change flow.
    -- squawk-ignore ban-drop-column
    DROP COLUMN IF EXISTS old_email_confirmed_at,
    -- Redundant with completed_at in single-step cutover.
    -- squawk-ignore ban-drop-column
    DROP COLUMN IF EXISTS new_email_confirmed_at;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_email_change_requests
    ADD COLUMN IF NOT EXISTS requires_old_email_confirm BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS old_email_code_hmac BYTEA,
    ADD COLUMN IF NOT EXISTS old_email_confirmed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS new_email_confirmed_at TIMESTAMPTZ;

ALTER TABLE public.iam_email_change_requests
    ALTER COLUMN requires_old_email_confirm DROP DEFAULT;
