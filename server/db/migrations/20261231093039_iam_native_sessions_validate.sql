-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_sessions
    VALIDATE CONSTRAINT chk_iam_sessions_source;
ALTER TABLE public.iam_sessions
    VALIDATE CONSTRAINT chk_iam_sessions_context_generation;
ALTER TABLE public.iam_sessions
    VALIDATE CONSTRAINT chk_iam_sessions_active_tenant_id;
ALTER TABLE public.iam_sessions
    VALIDATE CONSTRAINT chk_iam_sessions_link_tenant_id;
ALTER TABLE public.iam_sessions
    VALIDATE CONSTRAINT chk_iam_sessions_browser_fields;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- PostgreSQL cannot revert validated CHECK constraints back to NOT VALID;
-- rolling back the preceding migration drops these constraints cleanly.
