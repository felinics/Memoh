-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.iam_users (
    id UUID PRIMARY KEY,
    email TEXT NOT NULL,
    email_normalized TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL,
    handle TEXT NULL,
    status TEXT NOT NULL DEFAULT 'ACTIVE'
        CHECK (status IN ('ACTIVE', 'SUSPENDED', 'DELETED_TOMBSTONE')),
    locale TEXT NOT NULL DEFAULT 'en-US',
    credentials_revoked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (email_normalized = lower(btrim(email))),
    CONSTRAINT chk_iam_users_handle_status CHECK (
        (status = 'DELETED_TOMBSTONE' AND handle IS NULL)
        OR (status <> 'DELETED_TOMBSTONE' AND handle IS NOT NULL AND handle ~ '^[a-z0-9][a-z0-9._-]{1,30}[a-z0-9]$' AND handle !~ '[._-]{2}')
    )
);

CREATE UNIQUE INDEX uq_iam_users_handle
    ON public.iam_users (handle)
    WHERE handle IS NOT NULL;
CREATE INDEX idx_iam_users_created
    ON public.iam_users (created_at DESC, id DESC);
CREATE INDEX idx_iam_users_status_created
    ON public.iam_users (status, created_at DESC, id DESC);
CREATE INDEX idx_iam_users_locale_created
    ON public.iam_users (locale, created_at DESC, id DESC);
CREATE INDEX idx_iam_users_display_name_order
    ON public.iam_users (lower(display_name) ASC, id ASC);
CREATE INDEX idx_iam_users_email_trgm
    ON public.iam_users USING gin (email_normalized public.gin_trgm_ops);
CREATE INDEX idx_iam_users_display_name_trgm
    ON public.iam_users USING gin (lower(display_name) public.gin_trgm_ops);
CREATE INDEX idx_iam_users_handle_trgm
    ON public.iam_users USING gin (handle public.gin_trgm_ops)
    WHERE handle IS NOT NULL;

CREATE TABLE public.iam_tenants (
    id UUID PRIMARY KEY,
    slug TEXT NOT NULL UNIQUE CHECK (slug = lower(slug)),
    display_name TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'ACTIVE'
        CHECK (status IN ('ACTIVE', 'PENDING_DELETION', 'DELETED')),
    suspended_at TIMESTAMPTZ,
    delete_after TIMESTAMPTZ,
    created_by UUID NOT NULL REFERENCES public.iam_users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_iam_tenants_created
    ON public.iam_tenants (created_at DESC, id DESC);
CREATE INDEX idx_iam_tenants_status_created
    ON public.iam_tenants (status, created_at DESC, id DESC);
CREATE INDEX idx_iam_tenants_suspended_at
    ON public.iam_tenants (suspended_at DESC, id DESC)
    WHERE suspended_at IS NOT NULL;
CREATE INDEX idx_iam_tenants_delete_after
    ON public.iam_tenants (delete_after ASC, id ASC)
    WHERE delete_after IS NOT NULL;
CREATE INDEX idx_iam_tenants_delete_after_null
    ON public.iam_tenants (id ASC)
    WHERE delete_after IS NULL;
CREATE INDEX idx_iam_tenants_display_name_order
    ON public.iam_tenants (lower(display_name) ASC, id ASC);
CREATE INDEX idx_iam_tenants_slug_trgm
    ON public.iam_tenants USING gin (slug public.gin_trgm_ops);
CREATE INDEX idx_iam_tenants_display_name_trgm
    ON public.iam_tenants USING gin (lower(display_name) public.gin_trgm_ops);

CREATE TABLE public.iam_tenant_members (
    tenant_id UUID NOT NULL REFERENCES public.iam_tenants(id),
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    role TEXT NOT NULL CHECK (role ~ '^[A-Z][A-Z0-9_]{1,63}$'),
    joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id)
);

CREATE INDEX idx_iam_tenant_members_tenant_joined
    ON public.iam_tenant_members (tenant_id, joined_at ASC, user_id ASC);
CREATE INDEX idx_iam_tenant_members_user_joined
    ON public.iam_tenant_members (user_id, joined_at ASC, tenant_id ASC);

ALTER TABLE public.iam_tenants ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_tenants FORCE ROW LEVEL SECURITY;

CREATE POLICY iam_tenants_read ON public.iam_tenants FOR SELECT
    USING (
        id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        OR (
            (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid) IS NOT NULL
            AND EXISTS (
                SELECT 1 FROM public.iam_tenant_members AS m
                WHERE m.tenant_id = iam_tenants.id
                  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
            )
        )
    );
CREATE POLICY iam_tenants_insert ON public.iam_tenants FOR INSERT
    WITH CHECK (id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY iam_tenants_update ON public.iam_tenants FOR UPDATE
    USING (id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY iam_tenants_delete ON public.iam_tenants FOR DELETE
    USING (id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

ALTER TABLE public.iam_tenant_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_tenant_members FORCE ROW LEVEL SECURITY;

CREATE POLICY iam_tenant_members_read ON public.iam_tenant_members FOR SELECT
    USING (
        CASE
            WHEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid) THEN true
            WHEN user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid) THEN true
            ELSE false
        END
    );
CREATE POLICY iam_tenant_members_insert ON public.iam_tenant_members FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY iam_tenant_members_update ON public.iam_tenant_members FOR UPDATE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY iam_tenant_members_delete ON public.iam_tenant_members FOR DELETE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE TABLE public.iam_otp_challenges (
    id UUID PRIMARY KEY,
    email_normalized TEXT NOT NULL,
    purpose TEXT NOT NULL DEFAULT 'LOGIN' CHECK (purpose IN ('LOGIN', 'STEP_UP')),
    code_hmac BYTEA NOT NULL,
    magic_token_sha256 BYTEA,
    attempts INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 5,
    expires_at TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ,
    locale TEXT NOT NULL DEFAULT 'en-US',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (attempts >= 0 AND max_attempts >= 1)
);

CREATE INDEX idx_iam_otp_challenges_email_created
    ON public.iam_otp_challenges (email_normalized, created_at DESC);
CREATE INDEX idx_iam_otp_challenges_expires
    ON public.iam_otp_challenges (expires_at);
CREATE UNIQUE INDEX idx_iam_otp_challenges_magic_token
    ON public.iam_otp_challenges (magic_token_sha256)
    WHERE magic_token_sha256 IS NOT NULL;

CREATE TABLE public.iam_tenant_invitations (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL REFERENCES public.iam_tenants(id),
    email_normalized TEXT NOT NULL CHECK (email_normalized = lower(btrim(email_normalized))),
    role TEXT NOT NULL CHECK (role ~ '^[A-Z][A-Z0-9_]{1,63}$' AND role <> 'OWNER'),
    token_sha256 BYTEA NOT NULL UNIQUE,
    invited_by_user_id UUID NOT NULL REFERENCES public.iam_users(id),
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'ACCEPTED', 'REVOKED', 'EXPIRED')),
    expires_at TIMESTAMPTZ NOT NULL,
    accepted_by_user_id UUID REFERENCES public.iam_users(id),
    accepted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_iam_tenant_invitations_tenant_id
    ON public.iam_tenant_invitations (tenant_id, created_at DESC, id DESC);
CREATE INDEX idx_iam_tenant_invitations_pending_expires
    ON public.iam_tenant_invitations (expires_at) WHERE status = 'PENDING';
CREATE INDEX idx_iam_tenant_invitations_email_normalized
    ON public.iam_tenant_invitations (email_normalized);
CREATE INDEX idx_iam_tenant_invitations_tenant_email_pending
    ON public.iam_tenant_invitations (tenant_id, email_normalized, expires_at DESC)
    WHERE status = 'PENDING';

ALTER TABLE public.iam_tenant_invitations ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_tenant_invitations FORCE ROW LEVEL SECURITY;

CREATE TABLE public.iam_sessions (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    token_sha256 BYTEA NOT NULL UNIQUE,
    user_agent_summary TEXT NOT NULL DEFAULT '',
    ip_masked TEXT NOT NULL DEFAULT '',
    aal TEXT NOT NULL DEFAULT 'AAL1' CHECK (aal IN ('AAL1', 'AAL2')),
    step_up_verified_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    absolute_expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    CONSTRAINT iam_sessions_expires_bounds_check CHECK (expires_at <= absolute_expires_at)
);

CREATE INDEX idx_iam_sessions_user_id
    ON public.iam_sessions (user_id, created_at DESC, id DESC);
CREATE INDEX idx_iam_sessions_expires
    ON public.iam_sessions (expires_at);

CREATE TABLE public.iam_tenant_api_keys (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL REFERENCES public.iam_tenants(id),
    name TEXT NOT NULL,
    key_prefix TEXT NOT NULL,
    token_sha256 BYTEA NOT NULL UNIQUE,
    scopes TEXT[] NOT NULL CHECK (cardinality(scopes) >= 1),
    environment TEXT NOT NULL DEFAULT 'live' CHECK (environment ~ '^[a-z][a-z0-9_-]{1,31}$'),
    created_by_user_id UUID NOT NULL REFERENCES public.iam_users(id),
    expires_at TIMESTAMPTZ,
    grace_ends_at TIMESTAMPTZ,
    rotated_from_id UUID REFERENCES public.iam_tenant_api_keys(id),
    last_used_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_iam_tenant_api_keys_tenant_id
    ON public.iam_tenant_api_keys (tenant_id, created_at DESC, id DESC);

ALTER TABLE public.iam_tenant_api_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_tenant_api_keys FORCE ROW LEVEL SECURITY;

CREATE TABLE public.iam_personal_access_tokens (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    name TEXT NOT NULL,
    token_prefix TEXT NOT NULL,
    token_sha256 BYTEA NOT NULL UNIQUE,
    scopes TEXT[] NOT NULL CHECK (cardinality(scopes) >= 1),
    scoped_tenant_id UUID,
    environment TEXT NOT NULL DEFAULT 'live' CHECK (environment ~ '^[a-z][a-z0-9_-]{1,31}$'),
    expires_at TIMESTAMPTZ NOT NULL,
    grace_ends_at TIMESTAMPTZ,
    rotated_from_id UUID REFERENCES public.iam_personal_access_tokens(id),
    last_used_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_iam_personal_access_tokens_user_id
    ON public.iam_personal_access_tokens (user_id, created_at DESC, id DESC);

CREATE TABLE public.iam_auth_security_events (
    id UUID PRIMARY KEY,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor_type TEXT NOT NULL,
    actor_id UUID,
    impersonator_staff_id UUID,
    context_tenant_id UUID,
    action TEXT NOT NULL,
    target_type TEXT NOT NULL DEFAULT '',
    target_id TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL CHECK (outcome IN ('success', 'failure', 'denied')),
    ip_masked TEXT NOT NULL DEFAULT '',
    user_agent_summary TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    request_id TEXT NOT NULL DEFAULT '',
    trace_id TEXT NOT NULL DEFAULT '',
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX idx_iam_auth_security_events_occurred
    ON public.iam_auth_security_events (occurred_at DESC, id DESC);
CREATE INDEX idx_iam_auth_security_events_actor
    ON public.iam_auth_security_events (actor_id, occurred_at DESC, id DESC)
    WHERE actor_id IS NOT NULL;
CREATE INDEX idx_iam_auth_security_events_tenant
    ON public.iam_auth_security_events (context_tenant_id, occurred_at DESC, id DESC)
    WHERE context_tenant_id IS NOT NULL;
CREATE INDEX idx_iam_auth_security_events_action
    ON public.iam_auth_security_events (action, occurred_at DESC, id DESC);
CREATE INDEX idx_iam_auth_security_events_request_id
    ON public.iam_auth_security_events (request_id, occurred_at DESC, id DESC)
    WHERE request_id <> '';
CREATE INDEX idx_iam_auth_security_events_trace_id
    ON public.iam_auth_security_events (trace_id, occurred_at DESC, id DESC)
    WHERE trace_id <> '';
CREATE INDEX idx_iam_auth_security_events_target_type
    ON public.iam_auth_security_events (lower(target_type), occurred_at DESC, id DESC);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.iam_forbid_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only and immutable', TG_TABLE_NAME
        USING ERRCODE = '55000';
END
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_iam_auth_security_events_immutable
    BEFORE UPDATE OR DELETE ON public.iam_auth_security_events
    FOR EACH ROW EXECUTE FUNCTION public.iam_forbid_mutation();

CREATE TABLE public.iam_passkey_credentials (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    credential_id BYTEA NOT NULL UNIQUE,
    public_key BYTEA NOT NULL,
    attestation_type TEXT NOT NULL DEFAULT '',
    aaguid BYTEA NOT NULL DEFAULT '\x'::bytea,
    sign_count BIGINT NOT NULL DEFAULT 0,
    transports TEXT[] NOT NULL DEFAULT '{}'::text[],
    backup_eligible BOOLEAN NOT NULL DEFAULT false,
    backup_state BOOLEAN NOT NULL DEFAULT false,
    nickname TEXT NOT NULL DEFAULT 'Passkey',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ
);

CREATE INDEX idx_iam_passkey_credentials_user_id
    ON public.iam_passkey_credentials (user_id, created_at DESC, id DESC);

CREATE TABLE public.iam_totp_factors (
    user_id UUID PRIMARY KEY REFERENCES public.iam_users(id),
    secret_ciphertext BYTEA NOT NULL,
    verified_at TIMESTAMPTZ,
    last_used_step BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE public.iam_recovery_codes (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    code_hmac BYTEA NOT NULL,
    used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_iam_recovery_codes_user_id
    ON public.iam_recovery_codes (user_id);

CREATE TABLE public.iam_oauth_identities (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    provider TEXT NOT NULL CHECK (provider ~ '^[a-z][a-z0-9_-]{1,31}$'),
    provider_subject TEXT NOT NULL,
    provider_email TEXT NOT NULL DEFAULT '',
    email_verified BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    UNIQUE (provider, provider_subject)
);

CREATE INDEX idx_iam_oauth_identities_user_id
    ON public.iam_oauth_identities (user_id);

CREATE TABLE public.iam_device_authorizations (
    id UUID PRIMARY KEY,
    device_code_sha256 BYTEA NOT NULL UNIQUE,
    user_code_normalized TEXT NOT NULL UNIQUE,
    client_name TEXT NOT NULL DEFAULT 'Memoh CLI',
    requested_scopes TEXT[] NOT NULL CHECK (cardinality(requested_scopes) >= 1),
    scoped_tenant_id UUID,
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'APPROVED', 'DENIED', 'CONSUMED', 'EXPIRED')),
    approved_by_user_id UUID REFERENCES public.iam_users(id),
    poll_interval_seconds INT NOT NULL DEFAULT 5,
    last_polled_at TIMESTAMPTZ,
    approved_at TIMESTAMPTZ,
    consumed_at TIMESTAMPTZ,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_iam_device_auth_expires
    ON public.iam_device_authorizations (expires_at);
CREATE INDEX idx_iam_device_auth_approved_by
    ON public.iam_device_authorizations (approved_by_user_id) WHERE approved_by_user_id IS NOT NULL;

CREATE TABLE public.iam_email_change_requests (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    old_email_normalized TEXT NOT NULL,
    new_email_normalized TEXT NOT NULL,
    new_email_code_hmac BYTEA NOT NULL,
    cancel_token_sha256 BYTEA NOT NULL UNIQUE,
    attempts INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 5,
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'COMPLETED', 'CANCELED', 'EXPIRED')),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at TIMESTAMPTZ,
    CHECK (attempts >= 0 AND max_attempts >= 1)
);

CREATE INDEX idx_iam_email_change_requests_user_id
    ON public.iam_email_change_requests (user_id, created_at DESC);
CREATE INDEX idx_iam_email_change_expires
    ON public.iam_email_change_requests (expires_at) WHERE status <> 'COMPLETED';
CREATE INDEX idx_iam_email_change_old_email
    ON public.iam_email_change_requests (old_email_normalized);
CREATE INDEX idx_iam_email_change_new_email
    ON public.iam_email_change_requests (new_email_normalized);

CREATE TABLE public.iam_instance_state (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    default_tenant_id UUID NOT NULL REFERENCES public.iam_tenants(id) ON DELETE RESTRICT,
    initialized_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE public.iam_instance_state ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_instance_state FORCE ROW LEVEL SECURITY;

CREATE POLICY iam_instance_state_read ON public.iam_instance_state
    FOR SELECT USING (true);
CREATE POLICY iam_instance_state_global_insert ON public.iam_instance_state
    FOR INSERT WITH CHECK (
        (SELECT NULLIF(current_setting('app.tenant_id', true), '') IS NULL AND current_setting('app.global_tx', true) = 'on')
    );

CREATE TABLE public.iam_user_passwords (
    user_id UUID PRIMARY KEY REFERENCES public.iam_users(id) ON DELETE CASCADE,
    password_hash TEXT NOT NULL CHECK (btrim(password_hash) <> ''),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE public.iam_user_passwords ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_user_passwords FORCE ROW LEVEL SECURITY;

-- +goose StatementBegin
DO $$
DECLARE
    target_role TEXT;
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE ON public.iam_users TO role_app_tenant;
        GRANT SELECT, INSERT, UPDATE (slug, display_name, status, delete_after, updated_at) ON public.iam_tenants TO role_app_tenant;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.iam_tenant_members TO role_app_tenant;
        GRANT SELECT, INSERT ON public.iam_otp_challenges, public.iam_sessions,
            public.iam_tenant_invitations, public.iam_tenant_api_keys, public.iam_personal_access_tokens,
            public.iam_auth_security_events
            TO role_app_tenant;
        GRANT UPDATE (attempts, consumed_at, expires_at) ON public.iam_otp_challenges TO role_app_tenant;
        GRANT UPDATE (token_sha256, aal, step_up_verified_at, last_seen_at, expires_at, revoked_at) ON public.iam_sessions TO role_app_tenant;
        GRANT UPDATE (token_sha256, status, expires_at, accepted_by_user_id, accepted_at, updated_at) ON public.iam_tenant_invitations TO role_app_tenant;
        GRANT UPDATE (grace_ends_at, last_used_at, revoked_at) ON public.iam_tenant_api_keys, public.iam_personal_access_tokens TO role_app_tenant;
        GRANT DELETE ON public.iam_otp_challenges, public.iam_tenant_invitations,
            public.iam_sessions, public.iam_personal_access_tokens
            TO role_app_tenant;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.iam_passkey_credentials,
            public.iam_totp_factors, public.iam_recovery_codes, public.iam_oauth_identities,
            public.iam_device_authorizations, public.iam_email_change_requests, public.iam_user_passwords TO role_app_tenant;
        GRANT SELECT, INSERT ON public.iam_instance_state TO role_app_tenant;

        CREATE POLICY iam_user_passwords_tenant_all ON public.iam_user_passwords FOR ALL TO role_app_tenant
            USING (user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid))
            WITH CHECK (user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid));

        -- Combine tenant-scoped, invite-token lookup, and customer account-erasure reads into
        -- a single SELECT policy so PostgreSQL avoids BitmapOr across permissive policies.
        CREATE POLICY iam_tenant_invitations_read ON public.iam_tenant_invitations FOR SELECT TO role_app_tenant
            USING (
                CASE
                    WHEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid) THEN true
                    WHEN token_sha256 = (
                        SELECT CASE
                            WHEN NULLIF(current_setting('app.tenant_id', true), '') IS NULL
                                THEN decode(NULLIF(current_setting('app.invite_token_sha256', true), ''), 'hex')
                            ELSE NULL::bytea
                        END
                    ) THEN true
                    WHEN email_normalized = (
                        SELECT u.email_normalized
                        FROM public.iam_users AS u
                        WHERE u.id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
                          AND u.email_normalized = (SELECT NULLIF(current_setting('app.iam_erasure_email', true), ''))
                    ) THEN true
                    ELSE false
                END
            );
        CREATE POLICY iam_tenant_invitations_insert ON public.iam_tenant_invitations FOR INSERT TO role_app_tenant
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY iam_tenant_invitations_update ON public.iam_tenant_invitations FOR UPDATE TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        -- Account erasure may remove invitations addressed to the current customer
        -- without requiring membership in the inviting tenant.
        CREATE POLICY iam_tenant_invitations_delete ON public.iam_tenant_invitations FOR DELETE TO role_app_tenant
            USING (
                CASE
                    WHEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid) THEN true
                    WHEN email_normalized = (
                        SELECT u.email_normalized
                        FROM public.iam_users AS u
                        WHERE u.id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
                          AND u.email_normalized = (SELECT NULLIF(current_setting('app.iam_erasure_email', true), ''))
                    ) THEN true
                    ELSE false
                END
            );

        CREATE POLICY iam_tenant_api_keys_read ON public.iam_tenant_api_keys FOR SELECT TO role_app_tenant
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE token_sha256 = (SELECT decode(NULLIF(current_setting('app.api_key_sha256', true), ''), 'hex'))
                END
            );
        CREATE POLICY iam_tenant_api_keys_insert ON public.iam_tenant_api_keys FOR INSERT TO role_app_tenant
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY iam_tenant_api_keys_update ON public.iam_tenant_api_keys FOR UPDATE TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY iam_tenant_api_keys_delete ON public.iam_tenant_api_keys FOR DELETE TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT, UPDATE ON public.iam_users, public.iam_tenants TO role_admin_rw;
        GRANT SELECT, UPDATE (role) ON public.iam_tenant_members TO role_admin_rw;
        GRANT SELECT, UPDATE (revoked_at) ON public.iam_sessions, public.iam_tenant_api_keys TO role_admin_rw;
        GRANT SELECT (id, user_id, token_sha256, revoked_at),
            UPDATE (revoked_at)
            ON public.iam_personal_access_tokens TO role_admin_rw;
        GRANT SELECT (id, approved_by_user_id, status),
            UPDATE (status)
            ON public.iam_device_authorizations TO role_admin_rw;
        GRANT SELECT (user_id), DELETE ON public.iam_totp_factors TO role_admin_rw;
        GRANT SELECT (user_id), DELETE ON public.iam_passkey_credentials TO role_admin_rw;
        GRANT SELECT (user_id, used_at), DELETE ON public.iam_recovery_codes TO role_admin_rw;
        GRANT SELECT (id, user_id, status), UPDATE (status) ON public.iam_email_change_requests TO role_admin_rw;
        GRANT SELECT (email_normalized, consumed_at, expires_at), UPDATE (expires_at) ON public.iam_otp_challenges TO role_admin_rw;
        GRANT SELECT, INSERT ON public.iam_auth_security_events TO role_admin_rw;
        GRANT SELECT ON public.iam_instance_state TO role_admin_rw;

        CREATE POLICY iam_tenant_api_keys_admin_rw_read ON public.iam_tenant_api_keys FOR SELECT TO role_admin_rw
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY iam_tenant_api_keys_admin_rw_update ON public.iam_tenant_api_keys FOR UPDATE TO role_admin_rw
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT ON public.iam_users, public.iam_tenant_members, public.iam_instance_state TO role_worker;
        GRANT SELECT, UPDATE (status, delete_after, updated_at) ON public.iam_tenants TO role_worker;
        GRANT SELECT, INSERT ON public.iam_auth_security_events TO role_worker;
        GRANT SELECT (id, expires_at), DELETE ON public.iam_otp_challenges TO role_worker;
        GRANT SELECT (id, expires_at), DELETE ON public.iam_sessions TO role_worker;
        GRANT SELECT (id, expires_at), DELETE ON public.iam_device_authorizations TO role_worker;
        GRANT SELECT (id, status, expires_at), DELETE ON public.iam_email_change_requests TO role_worker;
        GRANT SELECT (tenant_id, revoked_at, token_sha256), UPDATE (revoked_at) ON public.iam_tenant_api_keys TO role_worker;
        GRANT SELECT (id, tenant_id, status, expires_at), UPDATE (status, updated_at) ON public.iam_tenant_invitations TO role_worker;
        GRANT SELECT (user_id, updated_at) ON public.iam_user_passwords TO role_worker;

        CREATE POLICY iam_user_passwords_worker_select ON public.iam_user_passwords FOR SELECT TO role_worker
            USING (true);

        CREATE POLICY iam_tenant_api_keys_worker_select ON public.iam_tenant_api_keys FOR SELECT TO role_worker
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY iam_tenant_invitations_worker_select ON public.iam_tenant_invitations FOR SELECT TO role_worker
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                   OR ((SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL
                       AND status IN ('PENDING', 'EXPIRED') AND expires_at <= now()));
        CREATE POLICY iam_tenant_api_keys_worker_purge ON public.iam_tenant_api_keys FOR UPDATE TO role_worker
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY iam_tenant_invitations_worker_purge ON public.iam_tenant_invitations FOR UPDATE TO role_worker
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                   OR ((SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL
                       AND status = 'PENDING' AND expires_at <= now()))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                        OR ((SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL AND status = 'EXPIRED'));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT ON public.iam_users, public.iam_tenants, public.iam_tenant_members,
            public.iam_auth_security_events, public.iam_instance_state TO role_admin_ro;
        GRANT SELECT (user_id, updated_at) ON public.iam_user_passwords TO role_admin_ro;
        GRANT SELECT (id, tenant_id, email_normalized, role, invited_by_user_id, status,
            expires_at, accepted_by_user_id, accepted_at, created_at, updated_at) ON public.iam_tenant_invitations TO role_admin_ro;
        GRANT SELECT (id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id,
            expires_at, grace_ends_at, rotated_from_id, last_used_at, revoked_at, created_at)
            ON public.iam_tenant_api_keys TO role_admin_ro;
        CREATE POLICY iam_tenants_admin_read ON public.iam_tenants FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY iam_tenant_members_admin_read ON public.iam_tenant_members FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY iam_tenant_invitations_admin_read ON public.iam_tenant_invitations FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY iam_tenant_api_keys_admin_read ON public.iam_tenant_api_keys FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY iam_user_passwords_admin_read ON public.iam_user_passwords FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON public.iam_users, public.iam_tenants, public.iam_tenant_members,
            public.iam_auth_security_events, public.iam_instance_state TO role_system_ro;
        GRANT SELECT (user_id, updated_at) ON public.iam_user_passwords TO role_system_ro;
        GRANT SELECT (id, tenant_id, email_normalized, role, invited_by_user_id, status,
            expires_at, accepted_by_user_id, accepted_at, created_at, updated_at) ON public.iam_tenant_invitations TO role_system_ro;
        GRANT SELECT (id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id,
            expires_at, grace_ends_at, rotated_from_id, last_used_at, revoked_at, created_at)
            ON public.iam_tenant_api_keys TO role_system_ro;
        CREATE POLICY iam_tenants_system_read ON public.iam_tenants FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY iam_tenant_members_system_read ON public.iam_tenant_members FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY iam_tenant_invitations_system_read ON public.iam_tenant_invitations FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY iam_tenant_api_keys_system_read ON public.iam_tenant_api_keys FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY iam_user_passwords_system_read ON public.iam_user_passwords FOR SELECT TO role_system_ro USING (true);
    END IF;

    FOR target_role IN SELECT rolname FROM pg_roles WHERE rolname IN ('role_admin_ro', 'role_system_ro') LOOP
        EXECUTE format('GRANT SELECT (id, user_id, credential_id, attestation_type, aaguid, sign_count, transports,
            backup_eligible, backup_state, nickname, created_at, last_used_at) ON public.iam_passkey_credentials TO %I', target_role);
        EXECUTE format('GRANT SELECT (id, user_id, provider, provider_subject, provider_email, email_verified,
            created_at, last_used_at) ON public.iam_oauth_identities TO %I', target_role);
        EXECUTE format('GRANT SELECT (id, user_code_normalized, client_name, requested_scopes, scoped_tenant_id, status,
            approved_by_user_id, poll_interval_seconds, last_polled_at, approved_at, consumed_at,
            expires_at, created_at) ON public.iam_device_authorizations TO %I', target_role);
    END LOOP;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.iam_user_passwords;
DROP TABLE IF EXISTS public.iam_instance_state;
DROP TABLE IF EXISTS public.iam_email_change_requests;
DROP TABLE IF EXISTS public.iam_device_authorizations;
DROP TABLE IF EXISTS public.iam_oauth_identities;
DROP TABLE IF EXISTS public.iam_recovery_codes;
DROP TABLE IF EXISTS public.iam_totp_factors;
DROP TABLE IF EXISTS public.iam_passkey_credentials;
DROP TRIGGER IF EXISTS trg_iam_auth_security_events_immutable ON public.iam_auth_security_events;
DROP TABLE IF EXISTS public.iam_auth_security_events;
DROP FUNCTION IF EXISTS public.iam_forbid_mutation();
DROP TABLE IF EXISTS public.iam_personal_access_tokens;
DROP TABLE IF EXISTS public.iam_tenant_api_keys;
DROP TABLE IF EXISTS public.iam_sessions;
DROP TABLE IF EXISTS public.iam_tenant_invitations;
DROP TABLE IF EXISTS public.iam_otp_challenges;
DROP POLICY IF EXISTS iam_tenants_read ON public.iam_tenants;
DROP TABLE IF EXISTS public.iam_tenant_members;
DROP TABLE IF EXISTS public.iam_tenants;
DROP TABLE IF EXISTS public.iam_users;
