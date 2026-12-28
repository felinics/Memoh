-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.ws_workspace_pairings (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    proof_sha256 BYTEA NOT NULL CHECK (octet_length(proof_sha256) = 32),
    code_sha256 BYTEA NOT NULL CHECK (octet_length(code_sha256) = 32),
    environment TEXT NOT NULL CHECK (environment ~ '^[a-z][a-z0-9_-]{1,31}$'),
    token_sha256 BYTEA CHECK (token_sha256 IS NULL OR octet_length(token_sha256) = 32),
    token_prefix TEXT,
    expires_at TIMESTAMPTZ NOT NULL,
    resolved_at TIMESTAMPTZ,
    status TEXT NOT NULL DEFAULT 'pending',
    workspace_id UUID,
    CONSTRAINT chk_ws_workspace_pairings_id CHECK (id <> '00000000-0000-0000-0000-000000000000'::uuid),
    CONSTRAINT chk_ws_workspace_pairings_workspace_id CHECK (
        workspace_id IS NULL OR workspace_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ),
    CONSTRAINT chk_ws_workspace_pairings_token_pair CHECK (
        (token_sha256 IS NULL) = (token_prefix IS NULL)
    ),
    CONSTRAINT chk_ws_workspace_pairings_token_prefix CHECK (
        token_prefix IS NULL OR (
            starts_with(token_prefix, 'mc_wk_' || environment || '_')
            AND char_length(token_prefix) = char_length(environment) + 13
            AND right(token_prefix, 6) ~ '^[A-Z2-7]{6}$'
        )
    ),
    CONSTRAINT chk_ws_workspace_pairings_status CHECK (
        status IN ('pending', 'approved', 'denied', 'cancelled')
    ),
    CONSTRAINT chk_ws_workspace_pairings_resolution CHECK (
        (status = 'pending' AND resolved_at IS NULL AND workspace_id IS NULL)
        OR (
            status = 'approved'
            AND resolved_at IS NOT NULL
            AND workspace_id IS NOT NULL
            AND token_sha256 IS NOT NULL
            AND token_prefix IS NOT NULL
        )
        OR (status IN ('denied', 'cancelled') AND resolved_at IS NOT NULL AND workspace_id IS NULL)
    ),
    CONSTRAINT uq_ws_workspace_pairings_proof UNIQUE (proof_sha256),
    CONSTRAINT uq_ws_workspace_pairings_code UNIQUE (code_sha256),
    CONSTRAINT fk_ws_workspace_pairings_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id)
);

-- Prevent two pairing attempts from binding the same machine credential digest.
CREATE UNIQUE INDEX uq_ws_workspace_pairings_token
    ON public.ws_workspace_pairings (token_sha256)
    WHERE token_sha256 IS NOT NULL;

-- Serves active in-flight counts and bounded cleanup of expired pending rows per tenant.
CREATE INDEX idx_ws_workspace_pairings_pending
    ON public.ws_workspace_pairings (tenant_id, expires_at, id)
    WHERE status = 'pending';

-- Serves bounded cleanup of resolved receipt rows past the retention window per tenant.
CREATE INDEX idx_ws_workspace_pairings_resolved
    ON public.ws_workspace_pairings (tenant_id, resolved_at, id)
    WHERE resolved_at IS NOT NULL;

REVOKE ALL ON TABLE public.ws_workspace_pairings FROM PUBLIC;

ALTER TABLE public.ws_workspace_pairings ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_pairings FORCE ROW LEVEL SECURITY;

CREATE POLICY ws_workspace_pairings_tenant_isolation ON public.ws_workspace_pairings
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, DELETE ON public.ws_workspace_pairings TO role_app_tenant;
        GRANT UPDATE (token_sha256, token_prefix, status, resolved_at, workspace_id)
            ON public.ws_workspace_pairings TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            environment,
            token_prefix,
            expires_at,
            resolved_at,
            status,
            workspace_id
        ) ON public.ws_workspace_pairings TO role_admin_ro;

        CREATE POLICY ws_workspace_pairings_admin_read ON public.ws_workspace_pairings
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            environment,
            token_prefix,
            expires_at,
            resolved_at,
            status,
            workspace_id
        ) ON public.ws_workspace_pairings TO role_system_ro;

        CREATE POLICY ws_workspace_pairings_system_read ON public.ws_workspace_pairings
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.ws_workspace_pairings;
