-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.iam_sessions
    ADD COLUMN session_source TEXT NOT NULL DEFAULT 'browser',
    ADD COLUMN active_tenant_id UUID,
    ADD COLUMN context_generation BIGINT NOT NULL DEFAULT 1,
    ADD COLUMN link_tenant_id UUID;

ALTER TABLE public.iam_sessions
    ADD CONSTRAINT chk_iam_sessions_source CHECK (session_source IN ('browser', 'native')) NOT VALID,
    ADD CONSTRAINT chk_iam_sessions_context_generation CHECK (context_generation >= 1) NOT VALID,
    ADD CONSTRAINT chk_iam_sessions_active_tenant_id CHECK (
        active_tenant_id IS NULL OR active_tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ) NOT VALID,
    ADD CONSTRAINT chk_iam_sessions_link_tenant_id CHECK (
        link_tenant_id IS NULL OR link_tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ) NOT VALID,
    ADD CONSTRAINT chk_iam_sessions_browser_fields CHECK (
        session_source = 'native'
        OR (active_tenant_id IS NULL AND link_tenant_id IS NULL AND context_generation = 1)
    ) NOT VALID;

-- Short-lived PKCE-bound device login ceremonies for unified single-host native daemon authentication.
CREATE TABLE public.iam_native_authorizations (
    id UUID PRIMARY KEY,
    device_code_sha256 BYTEA NOT NULL UNIQUE CHECK (octet_length(device_code_sha256) = 32),
    user_code_normalized TEXT NOT NULL UNIQUE CHECK (btrim(user_code_normalized) <> '' AND char_length(user_code_normalized) <= 32),
    client_name TEXT NOT NULL DEFAULT 'Memoh CLI' CHECK (btrim(client_name) <> '' AND char_length(client_name) <= 120),
    verifier_challenge_sha256 BYTEA NOT NULL CHECK (octet_length(verifier_challenge_sha256) = 32),
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'APPROVED', 'DENIED', 'CONSUMED', 'EXPIRED')),
    approved_user_id UUID REFERENCES public.iam_users(id),
    approved_tenant_id UUID,
    poll_interval_seconds INT NOT NULL DEFAULT 5 CHECK (poll_interval_seconds >= 1),
    last_polled_at TIMESTAMPTZ,
    approved_at TIMESTAMPTZ,
    consumed_at TIMESTAMPTZ,
    expires_at TIMESTAMPTZ NOT NULL,
    client_ip_masked TEXT NOT NULL DEFAULT '' CHECK (char_length(client_ip_masked) <= 64),
    user_agent_summary TEXT NOT NULL DEFAULT '' CHECK (char_length(user_agent_summary) <= 160),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_iam_native_authorizations_id CHECK (id <> '00000000-0000-0000-0000-000000000000'::uuid),
    CONSTRAINT chk_iam_native_authorizations_approved_tenant_id CHECK (
        approved_tenant_id IS NULL OR approved_tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ),
    CONSTRAINT chk_iam_native_authorizations_approval_state CHECK (
        (status = 'PENDING' AND approved_user_id IS NULL AND approved_at IS NULL AND consumed_at IS NULL)
        OR (status = 'APPROVED' AND approved_user_id IS NOT NULL AND approved_at IS NOT NULL AND consumed_at IS NULL)
        OR (status = 'CONSUMED' AND approved_user_id IS NOT NULL AND approved_at IS NOT NULL AND consumed_at IS NOT NULL)
        OR (status IN ('DENIED', 'EXPIRED') AND consumed_at IS NULL)
    )
);

CREATE INDEX idx_iam_native_auth_expires
    ON public.iam_native_authorizations (expires_at ASC, id ASC);
CREATE INDEX idx_iam_native_auth_approved_user
    ON public.iam_native_authorizations (approved_user_id)
    WHERE approved_user_id IS NOT NULL;

-- Short-lived audience-bound native session tickets. Stores only the SHA-256 digest and binding metadata;
-- effective permissions are never snapshotted and are always re-evaluated live from IAM.
CREATE TABLE public.iam_native_tickets (
    id UUID PRIMARY KEY,
    token_sha256 BYTEA NOT NULL UNIQUE CHECK (octet_length(token_sha256) = 32),
    session_id UUID NOT NULL REFERENCES public.iam_sessions(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    tenant_id UUID,
    audience TEXT NOT NULL CHECK (audience IN ('API', 'CONNECTOR', 'LINK')),
    context_generation BIGINT NOT NULL CHECK (context_generation >= 1),
    workspace_credential_id UUID,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_iam_native_tickets_id CHECK (id <> '00000000-0000-0000-0000-000000000000'::uuid),
    CONSTRAINT chk_iam_native_tickets_tenant_id CHECK (
        tenant_id IS NULL OR tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ),
    CONSTRAINT chk_iam_native_tickets_workspace_credential CHECK (
        (
            audience = 'LINK'
            AND tenant_id IS NOT NULL
            AND workspace_credential_id IS NOT NULL
            AND workspace_credential_id <> '00000000-0000-0000-0000-000000000000'::uuid
        )
        OR (audience = 'CONNECTOR' AND tenant_id IS NOT NULL AND workspace_credential_id IS NULL)
        OR (audience = 'API' AND workspace_credential_id IS NULL)
    ),
    CONSTRAINT chk_iam_native_tickets_expiry CHECK (expires_at > created_at)
);

CREATE INDEX idx_iam_native_tickets_session
    ON public.iam_native_tickets (session_id, id);
CREATE INDEX idx_iam_native_tickets_user
    ON public.iam_native_tickets (user_id, id);
CREATE INDEX idx_iam_native_tickets_expires
    ON public.iam_native_tickets (expires_at ASC, id ASC);

REVOKE ALL ON TABLE
    public.iam_native_authorizations,
    public.iam_native_tickets
FROM PUBLIC;

ALTER TABLE public.iam_native_tickets ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_native_tickets FORCE ROW LEVEL SECURITY;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT UPDATE (active_tenant_id, context_generation, link_tenant_id)
            ON public.iam_sessions TO role_app_tenant;
        GRANT SELECT, INSERT, UPDATE, DELETE
            ON public.iam_native_authorizations TO role_app_tenant;
        GRANT SELECT, INSERT, DELETE
            ON public.iam_native_tickets TO role_app_tenant;

        CREATE POLICY iam_native_tickets_read ON public.iam_native_tickets
            FOR SELECT TO role_app_tenant
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    WHEN (SELECT NULLIF(current_setting('app.native_ticket_sha256', true), '')) IS NOT NULL
                        THEN token_sha256 = (SELECT decode(NULLIF(current_setting('app.native_ticket_sha256', true), ''), 'hex'))
                    ELSE user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
                END
            );
        CREATE POLICY iam_native_tickets_insert ON public.iam_native_tickets
            FOR INSERT TO role_app_tenant
            WITH CHECK (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
                END
            );
        CREATE POLICY iam_native_tickets_delete ON public.iam_native_tickets
            FOR DELETE TO role_app_tenant
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
                END
            );
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT (id, approved_user_id, status),
            UPDATE (status, updated_at)
            ON public.iam_native_authorizations TO role_admin_rw;
        GRANT SELECT (
            id,
            token_sha256,
            session_id,
            user_id,
            tenant_id,
            audience,
            context_generation,
            workspace_credential_id,
            expires_at,
            created_at
        ), DELETE
            ON public.iam_native_tickets TO role_admin_rw;

        CREATE POLICY iam_native_tickets_admin_rw_read ON public.iam_native_tickets
            FOR SELECT TO role_admin_rw
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE (SELECT current_setting('app.global_tx', true) = 'on')
                END
            );
        CREATE POLICY iam_native_tickets_admin_rw_delete ON public.iam_native_tickets
            FOR DELETE TO role_admin_rw
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE (SELECT current_setting('app.global_tx', true) = 'on')
                END
            );
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT (id, expires_at), DELETE
            ON public.iam_native_authorizations TO role_worker;
        GRANT SELECT (id, expires_at), DELETE
            ON public.iam_native_tickets TO role_worker;

        CREATE POLICY iam_native_tickets_worker_select ON public.iam_native_tickets
            FOR SELECT TO role_worker
            USING ((SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL AND expires_at <= now());
        CREATE POLICY iam_native_tickets_worker_delete ON public.iam_native_tickets
            FOR DELETE TO role_worker
            USING ((SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL AND expires_at <= now());
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            id,
            user_code_normalized,
            client_name,
            status,
            approved_user_id,
            approved_tenant_id,
            poll_interval_seconds,
            last_polled_at,
            approved_at,
            consumed_at,
            expires_at,
            client_ip_masked,
            user_agent_summary,
            created_at,
            updated_at
        ) ON public.iam_native_authorizations TO role_admin_ro;
        GRANT SELECT (
            id,
            session_id,
            user_id,
            tenant_id,
            audience,
            context_generation,
            workspace_credential_id,
            expires_at,
            created_at
        ) ON public.iam_native_tickets TO role_admin_ro;

        CREATE POLICY iam_native_tickets_admin_read ON public.iam_native_tickets
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            id,
            user_code_normalized,
            client_name,
            status,
            approved_user_id,
            approved_tenant_id,
            poll_interval_seconds,
            last_polled_at,
            approved_at,
            consumed_at,
            expires_at,
            client_ip_masked,
            user_agent_summary,
            created_at,
            updated_at
        ) ON public.iam_native_authorizations TO role_system_ro;
        GRANT SELECT (
            id,
            session_id,
            user_id,
            tenant_id,
            audience,
            context_generation,
            workspace_credential_id,
            expires_at,
            created_at
        ) ON public.iam_native_tickets TO role_system_ro;

        CREATE POLICY iam_native_tickets_system_read ON public.iam_native_tickets
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.iam_native_tickets;
DROP TABLE IF EXISTS public.iam_native_authorizations;

ALTER TABLE public.iam_sessions
    DROP CONSTRAINT IF EXISTS chk_iam_sessions_browser_fields,
    DROP CONSTRAINT IF EXISTS chk_iam_sessions_link_tenant_id,
    DROP CONSTRAINT IF EXISTS chk_iam_sessions_active_tenant_id,
    DROP CONSTRAINT IF EXISTS chk_iam_sessions_context_generation,
    DROP CONSTRAINT IF EXISTS chk_iam_sessions_source;

ALTER TABLE public.iam_sessions
    DROP COLUMN IF EXISTS link_tenant_id,
    DROP COLUMN IF EXISTS context_generation,
    DROP COLUMN IF EXISTS active_tenant_id,
    DROP COLUMN IF EXISTS session_source;
