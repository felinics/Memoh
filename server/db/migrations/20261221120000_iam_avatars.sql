-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_users
    ADD COLUMN avatar_object_key TEXT NOT NULL DEFAULT '';

ALTER TABLE public.iam_tenants
    ADD COLUMN avatar_object_key TEXT NOT NULL DEFAULT '';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT UPDATE (avatar_object_key) ON public.iam_tenants TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT UPDATE (avatar_object_key) ON public.iam_tenants TO role_worker;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_tenants
    DROP COLUMN IF EXISTS avatar_object_key;

ALTER TABLE public.iam_users
    DROP COLUMN IF EXISTS avatar_object_key;
