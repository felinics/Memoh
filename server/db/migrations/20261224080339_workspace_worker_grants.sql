-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, DELETE ON public.ws_terminals TO role_worker;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        REVOKE SELECT, DELETE ON public.ws_terminals FROM role_worker;
    END IF;
END
$$;
-- +goose StatementEnd
