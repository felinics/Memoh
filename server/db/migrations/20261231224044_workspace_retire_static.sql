-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- The existing write fence rejects new active static credentials. Run only
-- after draining old writers and auditing the bounded remainder.
SET LOCAL app.global_tx = 'on';
CREATE POLICY tmp_ws_static_read ON public.ws_workspace_credentials FOR SELECT TO CURRENT_USER
    USING (native_session_id IS NULL AND (SELECT current_setting('app.global_tx', true) = 'on'));
CREATE POLICY tmp_ws_retire_static ON public.ws_workspace_credentials FOR UPDATE TO CURRENT_USER
    USING (native_session_id IS NULL AND (SELECT current_setting('app.global_tx', true) = 'on'))
    WITH CHECK (native_session_id IS NULL AND revoked_at IS NOT NULL);

-- +goose StatementBegin
DO $$
DECLARE
    retired bigint;
    remaining bigint;
BEGIN
    UPDATE public.ws_workspace_credentials
    SET revoked_at = statement_timestamp()
    WHERE native_session_id IS NULL AND revoked_at IS NULL;
    GET DIAGNOSTICS retired = ROW_COUNT;
    RAISE NOTICE 'Retired % static workspace credentials at %', retired, statement_timestamp();

    SELECT count(*) INTO remaining FROM public.ws_workspace_credentials
    WHERE native_session_id IS NULL AND revoked_at IS NULL;
    IF remaining <> 0 THEN
        RAISE EXCEPTION '% active static workspace credentials remain', remaining;
    END IF;
END $$;
-- +goose StatementEnd

DROP POLICY tmp_ws_retire_static ON public.ws_workspace_credentials;
DROP POLICY tmp_ws_static_read ON public.ws_workspace_credentials;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- No-op: retirement is irreversible. Never clear a historical revocation.
