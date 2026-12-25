-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_terminals
    ADD COLUMN final_event_id TEXT,
    ADD COLUMN unresolved_reported_at TIMESTAMPTZ;

COMMENT ON COLUMN public.ws_terminals.final_event_id IS
    'Daemon event the result came from; NULL when the server produced the result';
COMMENT ON COLUMN public.ws_terminals.unresolved_reported_at IS
    'When the daemon first reported a result of this terminal that could not be stored; such a terminal must not be declared lost';

-- The installation ID tells daemons apart which server database their state
-- directory belongs to. It is generated once and never changes.
CREATE TABLE public.ws_installation (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    installation_id UUID NOT NULL DEFAULT gen_random_uuid(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO public.ws_installation DEFAULT VALUES;

ALTER TABLE public.ws_installation ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_installation FORCE ROW LEVEL SECURITY;

CREATE POLICY ws_installation_read ON public.ws_installation FOR SELECT USING (true);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT ON public.ws_installation TO role_app_tenant;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON public.ws_installation TO role_system_ro;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- A daemon binds its local state to this installation. Dropping it would
-- strand the state directory and discard evidence for unresolved commands.
-- A probe can bind before the first Hello, but only after credential issuance.
-- A registration without any credentials has never exposed this identity.
SET LOCAL statement_timeout = '2s';
ALTER TABLE public.ws_workspace_credentials ADD CONSTRAINT ws_no_bound_installation CHECK (false) NOT VALID;
ALTER TABLE public.ws_workspace_credentials VALIDATE CONSTRAINT ws_no_bound_installation;
ALTER TABLE public.ws_workspace_credentials DROP CONSTRAINT ws_no_bound_installation;
DROP TABLE IF EXISTS public.ws_installation;

ALTER TABLE public.ws_terminals
    DROP COLUMN IF EXISTS unresolved_reported_at,
    DROP COLUMN IF EXISTS final_event_id;
