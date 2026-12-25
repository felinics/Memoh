-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        CREATE POLICY ws_terminals_worker_delete ON public.ws_terminals
            AS RESTRICTIVE FOR DELETE TO role_worker
            USING (result IS NOT NULL AND finished_at < statement_timestamp() - INTERVAL '720 hours');
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP POLICY IF EXISTS ws_terminals_worker_delete ON public.ws_terminals;
