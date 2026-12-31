-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

BEGIN;
ALTER TABLE public.ws_workspace_credentials
    VALIDATE CONSTRAINT chk_ws_workspace_credentials_native_session_id;
COMMIT;

-- The validated check proves non-nullability without a scan under the
-- exclusive lock. Only session-aware readers may be running at this point.
BEGIN;
ALTER TABLE public.ws_workspace_credentials
    ALTER COLUMN native_session_id SET NOT NULL;

-- Only retired static credentials used these columns and constraints.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.ws_workspace_credentials DROP CONSTRAINT IF EXISTS chk_ws_workspace_credentials_kind;
-- The validated native parent check is stronger than the write fence.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.ws_workspace_credentials DROP CONSTRAINT IF EXISTS chk_ws_workspace_credentials_no_new_static;
-- No token digest survives retirement.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.ws_workspace_credentials DROP CONSTRAINT IF EXISTS uq_ws_workspace_credentials_token;
-- The prefix and digest checks have no remaining subjects.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.ws_workspace_credentials DROP CONSTRAINT IF EXISTS ws_workspace_credentials_token_prefix_check;
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.ws_workspace_credentials DROP CONSTRAINT IF EXISTS ws_workspace_credentials_token_sha256_check;
-- No runtime query or policy depends on these retired columns.
-- squawk-ignore ban-drop-column
ALTER TABLE public.ws_workspace_credentials DROP COLUMN IF EXISTS token_prefix, DROP COLUMN IF EXISTS token_sha256;
COMMIT;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Isolated rehearsals only. Restore the structure, never secrets or access.
BEGIN;
ALTER TABLE public.ws_workspace_credentials
    ADD COLUMN token_prefix TEXT NOT NULL DEFAULT 'native_session',
    ADD COLUMN token_sha256 BYTEA,
    ALTER COLUMN native_session_id DROP NOT NULL;
ALTER TABLE public.ws_workspace_credentials
    ADD CONSTRAINT ws_workspace_credentials_token_prefix_check CHECK (btrim(token_prefix) <> '') NOT VALID,
    ADD CONSTRAINT ws_workspace_credentials_token_sha256_check CHECK (octet_length(token_sha256) = 32) NOT VALID,
    ADD CONSTRAINT uq_ws_workspace_credentials_token UNIQUE (token_sha256),
    ADD CONSTRAINT chk_ws_workspace_credentials_kind CHECK (
        (native_session_id IS NULL AND token_sha256 IS NOT NULL)
        OR (native_session_id IS NOT NULL AND native_session_id <> '00000000-0000-0000-0000-000000000000'::uuid AND token_sha256 IS NULL)
    ) NOT VALID,
    ADD CONSTRAINT chk_ws_workspace_credentials_no_new_static CHECK (native_session_id IS NOT NULL OR revoked_at IS NOT NULL) NOT VALID;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (token_prefix) ON public.ws_workspace_credentials TO role_admin_ro;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT (token_prefix) ON public.ws_workspace_credentials TO role_admin_rw;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (token_prefix) ON public.ws_workspace_credentials TO role_system_ro;
    END IF;
END $$;
-- +goose StatementEnd
COMMIT;

BEGIN;
ALTER TABLE public.ws_workspace_credentials
    VALIDATE CONSTRAINT ws_workspace_credentials_token_prefix_check,
    VALIDATE CONSTRAINT ws_workspace_credentials_token_sha256_check,
    VALIDATE CONSTRAINT chk_ws_workspace_credentials_kind,
    VALIDATE CONSTRAINT chk_ws_workspace_credentials_no_new_static;
COMMIT;
