-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Build the parent key without holding an exclusive lock during the index scan.
DROP INDEX CONCURRENTLY IF EXISTS public.uq_ws_workspace_enrollments_tenant_id;
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_ws_workspace_enrollments_tenant_id
    ON public.ws_workspace_enrollments (tenant_id, id);

BEGIN;
-- PostgreSQL retains the index name as the constraint name.
ALTER TABLE ONLY public.ws_workspace_enrollments
    ADD UNIQUE USING INDEX uq_ws_workspace_enrollments_tenant_id;

ALTER TABLE public.ws_workspace_enrollments
    ADD COLUMN protocol_version TEXT NOT NULL DEFAULT 'legacy_v1',
    ADD COLUMN portal_redeemed_at TIMESTAMPTZ,
    ADD COLUMN portal_canceled_at TIMESTAMPTZ,
    ADD COLUMN initiator_browser_session_id UUID,
    ADD CONSTRAINT chk_ws_enrollment_protocol CHECK (protocol_version IN ('legacy_v1', 'portal_v1')) NOT VALID,
    ADD CONSTRAINT chk_ws_enrollment_browser CHECK (
        (protocol_version = 'portal_v1' AND initiator_browser_session_id IS NOT NULL
            AND (redeemed_at IS NULL OR portal_redeemed_at IS NOT NULL))
        OR (protocol_version = 'legacy_v1' AND initiator_browser_session_id IS NULL
            AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL)
    ) NOT VALID,
    ADD CONSTRAINT chk_ws_enrollment_cancellation CHECK (
        NOT (portal_canceled_at IS NOT NULL AND (portal_redeemed_at IS NOT NULL OR redeemed_at IS NOT NULL))
    ) NOT VALID;

CREATE TABLE public.ws_workspace_portal_approvals (
    enrollment_id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    protocol_version TEXT NOT NULL DEFAULT 'portal_v1' CHECK (protocol_version = 'portal_v1'),
    initiator_browser_session_id UUID NOT NULL,
    attempt_id UUID NOT NULL,
    reserved_workspace_id UUID NOT NULL,
    workspace_display_name TEXT NOT NULL,
    owner_scope TEXT NOT NULL CHECK (owner_scope IN ('user', 'tenant')),
    session_mode TEXT NOT NULL CHECK (session_mode IN ('new_session', 'reuse_session')),
    expected_reuse_session_id UUID,
    expected_old_workspace_id UUID,
    expected_old_credential_id UUID,
    expected_old_access_revision BIGINT,
    expected_context_generation BIGINT,
    code_challenge_sha256 BYTEA NOT NULL CHECK (octet_length(code_challenge_sha256) = 32),
    poll_proof_sha256 BYTEA NOT NULL UNIQUE CHECK (octet_length(poll_proof_sha256) = 32),
    verification_fingerprint TEXT NOT NULL,
    hostname TEXT,
    device_name TEXT,
    platform TEXT NOT NULL,
    arch TEXT NOT NULL,
    workdir TEXT,
    client_version TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('AWAITING_APPROVAL', 'APPROVED', 'CLAIMED_BOUND',
        'COMPLETE', 'DENIED', 'CANCELED', 'EXPIRED', 'CONFIRM_EXPIRED')),
    revision BIGINT NOT NULL DEFAULT 1,
    redeemed_at TIMESTAMPTZ NOT NULL,
    approval_expires_at TIMESTAMPTZ NOT NULL,
    decided_at TIMESTAMPTZ,
    claim_expires_at TIMESTAMPTZ,
    claimed_at TIMESTAMPTZ,
    confirm_expires_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    native_session_id UUID,
    workspace_credential_id UUID,
    CONSTRAINT fk_ws_portal_enrollment FOREIGN KEY (tenant_id, enrollment_id)
        REFERENCES public.ws_workspace_enrollments (tenant_id, id) ON DELETE CASCADE,
    CONSTRAINT chk_ws_portal_terminal_scrub CHECK (
        state NOT IN ('COMPLETE', 'DENIED', 'CANCELED', 'EXPIRED', 'CONFIRM_EXPIRED')
        OR (hostname IS NULL AND device_name IS NULL AND workdir IS NULL)
    )
);

CREATE INDEX idx_ws_portal_approvals_active_exp
    ON public.ws_workspace_portal_approvals (state, approval_expires_at, claim_expires_at, confirm_expires_at)
    WHERE state IN ('AWAITING_APPROVAL', 'APPROVED', 'CLAIMED_BOUND');

ALTER TABLE public.ws_workspace_portal_approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_portal_approvals FORCE ROW LEVEL SECURITY;
REVOKE ALL ON public.ws_workspace_portal_approvals FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        REVOKE ALL ON public.ws_workspace_portal_approvals FROM role_worker;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT UPDATE (redeemed_at, workspace_id, portal_redeemed_at, portal_canceled_at)
            ON public.ws_workspace_enrollments TO role_app_tenant;
        REVOKE ALL ON public.ws_workspace_portal_approvals FROM role_app_tenant;
        GRANT SELECT, INSERT, UPDATE (state, revision, decided_at, claim_expires_at, claimed_at,
            confirm_expires_at, completed_at, native_session_id, workspace_credential_id, hostname, device_name, workdir)
            ON public.ws_workspace_portal_approvals TO role_app_tenant;
        CREATE POLICY ws_workspace_portal_approvals_app_read ON public.ws_workspace_portal_approvals
            FOR SELECT TO role_app_tenant
            USING (CASE WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                ELSE poll_proof_sha256 = (SELECT decode(NULLIF(current_setting('app.portal_approval_poll_sha256', true), ''), 'hex'))
            END);
        -- FOR ALL also applies to reads, but adds no visibility beyond the tenant branch above.
        CREATE POLICY ws_workspace_portal_approvals_tenant_write ON public.ws_workspace_portal_approvals
            FOR ALL TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        REVOKE ALL ON public.ws_workspace_portal_approvals FROM role_admin_rw;
        GRANT SELECT (enrollment_id, tenant_id, state, revision)
            ON public.ws_workspace_portal_approvals TO role_admin_rw;
        CREATE POLICY ws_workspace_portal_approvals_admin_rw ON public.ws_workspace_portal_approvals
            FOR SELECT TO role_admin_rw
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        REVOKE ALL ON public.ws_workspace_portal_approvals FROM role_admin_ro;
        GRANT SELECT (enrollment_id, tenant_id, protocol_version, reserved_workspace_id, owner_scope, session_mode,
            state, revision, redeemed_at, approval_expires_at, decided_at, claim_expires_at, claimed_at,
            confirm_expires_at, completed_at) ON public.ws_workspace_portal_approvals TO role_admin_ro;
        CREATE POLICY ws_workspace_portal_approvals_admin_ro_read ON public.ws_workspace_portal_approvals
            FOR SELECT TO role_admin_ro USING (true);
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        REVOKE ALL ON public.ws_workspace_portal_approvals FROM role_system_ro;
        GRANT SELECT (enrollment_id, tenant_id, protocol_version, reserved_workspace_id, owner_scope, session_mode,
            state, revision, redeemed_at, approval_expires_at, decided_at, claim_expires_at, claimed_at,
            confirm_expires_at, completed_at) ON public.ws_workspace_portal_approvals TO role_system_ro;
        CREATE POLICY ws_workspace_portal_approvals_system_read ON public.ws_workspace_portal_approvals
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END $$;
-- +goose StatementEnd
COMMIT;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

BEGIN;
DROP TABLE IF EXISTS public.ws_workspace_portal_approvals;
ALTER TABLE public.ws_workspace_enrollments
    DROP CONSTRAINT IF EXISTS uq_ws_workspace_enrollments_tenant_id,
    DROP COLUMN IF EXISTS protocol_version,
    DROP COLUMN IF EXISTS portal_redeemed_at,
    DROP COLUMN IF EXISTS portal_canceled_at,
    DROP COLUMN IF EXISTS initiator_browser_session_id;
COMMIT;
