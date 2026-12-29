-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.ws_workspace_enrollments (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    token_sha256 BYTEA NOT NULL CHECK (octet_length(token_sha256) = 32),
    token_prefix TEXT NOT NULL CHECK (btrim(token_prefix) <> ''),
    environment TEXT NOT NULL CHECK (environment ~ '^[a-z][a-z0-9_-]{1,31}$'),
    display_name TEXT NOT NULL DEFAULT '' CHECK (char_length(display_name) <= 120),
    created_by_actor_id UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    redeemed_at TIMESTAMPTZ,
    workspace_id UUID,
    CONSTRAINT chk_ws_workspace_enrollments_id CHECK (id <> '00000000-0000-0000-0000-000000000000'::uuid),
    CONSTRAINT chk_ws_workspace_enrollments_actor CHECK (created_by_actor_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    CONSTRAINT chk_ws_workspace_enrollments_workspace_id CHECK (
        workspace_id IS NULL OR workspace_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ),
    CONSTRAINT chk_ws_workspace_enrollments_redemption CHECK (
        (redeemed_at IS NULL AND workspace_id IS NULL)
        OR (redeemed_at IS NOT NULL AND workspace_id IS NOT NULL)
    ),
    CONSTRAINT uq_ws_workspace_enrollments_token UNIQUE (token_sha256),
    CONSTRAINT fk_ws_workspace_enrollments_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id)
);

-- Serves active in-flight counts and bounded cleanup of expired unredeemed rows per tenant.
CREATE INDEX idx_ws_workspace_enrollments_pending
    ON public.ws_workspace_enrollments (tenant_id, expires_at, id)
    WHERE redeemed_at IS NULL;

-- Serves bounded cleanup of redeemed receipt rows past the retention window per tenant.
CREATE INDEX idx_ws_workspace_enrollments_redeemed
    ON public.ws_workspace_enrollments (tenant_id, redeemed_at, id)
    WHERE redeemed_at IS NOT NULL;

REVOKE ALL ON TABLE public.ws_workspace_enrollments FROM PUBLIC;

ALTER TABLE public.ws_workspace_enrollments ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_enrollments FORCE ROW LEVEL SECURITY;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, DELETE ON public.ws_workspace_enrollments TO role_app_tenant;
        GRANT UPDATE (redeemed_at, workspace_id)
            ON public.ws_workspace_enrollments TO role_app_tenant;

        -- Redemption starts with only the enrollment token digest, so without a tenant scope
        -- only the single row matching the supplied digest is visible.
        CREATE POLICY ws_workspace_enrollments_read ON public.ws_workspace_enrollments
            FOR SELECT TO role_app_tenant
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE token_sha256 = (SELECT decode(NULLIF(current_setting('app.workspace_enrollment_sha256', true), ''), 'hex'))
                END
            );
        CREATE POLICY ws_workspace_enrollments_insert ON public.ws_workspace_enrollments
            FOR INSERT TO role_app_tenant
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY ws_workspace_enrollments_update ON public.ws_workspace_enrollments
            FOR UPDATE TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY ws_workspace_enrollments_delete ON public.ws_workspace_enrollments
            FOR DELETE TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            token_prefix,
            environment,
            display_name,
            created_by_actor_id,
            created_at,
            expires_at,
            redeemed_at,
            workspace_id
        ) ON public.ws_workspace_enrollments TO role_admin_ro;

        CREATE POLICY ws_workspace_enrollments_admin_read ON public.ws_workspace_enrollments
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            token_prefix,
            environment,
            display_name,
            created_by_actor_id,
            created_at,
            expires_at,
            redeemed_at,
            workspace_id
        ) ON public.ws_workspace_enrollments TO role_system_ro;

        CREATE POLICY ws_workspace_enrollments_system_read ON public.ws_workspace_enrollments
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.ws_workspace_enrollments;
