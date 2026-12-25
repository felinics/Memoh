-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Registration state is independent of machine connectivity. An access
-- revision invalidates even handles opened before a machine first connected.
ALTER TABLE public.ws_workspaces
    ADD COLUMN lifecycle TEXT NOT NULL DEFAULT 'registered',
    ADD COLUMN access_revision BIGINT NOT NULL DEFAULT 0,
    ADD CONSTRAINT chk_ws_workspaces_lifecycle CHECK (
        lifecycle IN ('registered', 'disabled', 'deleted') AND access_revision >= 0
    ) NOT VALID;

-- An older issuer can still run during a rollout. Lock the registration
-- before accepting an insert so a concurrent suspension either sees the
-- credential or prevents its creation. The tenant policy remains mandatory.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        CREATE POLICY ws_active_machine_credential ON public.ws_workspace_credentials
            AS RESTRICTIVE FOR INSERT TO role_app_tenant
            WITH CHECK (EXISTS (
                SELECT 1 FROM public.ws_workspaces AS w
                WHERE w.tenant_id = ws_workspace_credentials.tenant_id
                  AND w.id = ws_workspace_credentials.workspace_id
                  AND w.provider = 'user_machine' AND w.lifecycle = 'registered'
                FOR SHARE
            ));
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Downgrading must never restore a hidden or disabled registration.
SET LOCAL statement_timeout = '2s';
ALTER TABLE public.ws_workspaces ADD CONSTRAINT ws_active_only_rollback CHECK (lifecycle = 'registered') NOT VALID;
ALTER TABLE public.ws_workspaces VALIDATE CONSTRAINT ws_active_only_rollback;
DROP POLICY IF EXISTS ws_active_machine_credential ON public.ws_workspace_credentials;
ALTER TABLE public.ws_workspaces DROP COLUMN lifecycle, DROP COLUMN access_revision;
