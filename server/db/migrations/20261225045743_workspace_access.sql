-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Existing team registrations have no individual owner.
ALTER TABLE public.ws_workspaces ADD COLUMN owner_user_id UUID;

CREATE TABLE public.ws_workspace_grants (
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    can_write BOOLEAN NOT NULL,
    PRIMARY KEY (tenant_id, user_id, workspace_id),
    FOREIGN KEY (tenant_id, workspace_id) REFERENCES public.ws_workspaces (tenant_id, id)
);
ALTER TABLE public.ws_workspace_grants ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_grants FORCE ROW LEVEL SECURITY;
CREATE POLICY ws_workspace_grants_tenant ON public.ws_workspace_grants
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (
        tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        AND EXISTS (
            SELECT 1 FROM public.ws_workspaces AS w
            WHERE w.tenant_id = ws_workspace_grants.tenant_id
              AND w.id = ws_workspace_grants.workspace_id AND w.owner_user_id IS NULL
        )
    );

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ws_workspace_grants TO role_app_tenant;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Never turn personal machines into team machines on rollback.
ALTER TABLE public.ws_workspaces ADD CONSTRAINT ws_no_personal_on_rollback CHECK (owner_user_id IS NULL) NOT VALID;
ALTER TABLE public.ws_workspaces VALIDATE CONSTRAINT ws_no_personal_on_rollback;
DROP TABLE public.ws_workspace_grants;
ALTER TABLE public.ws_workspaces DROP COLUMN owner_user_id;
