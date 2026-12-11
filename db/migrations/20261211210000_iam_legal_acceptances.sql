-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.iam_legal_acceptances (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES public.iam_users(id),
    document_type TEXT NOT NULL CHECK (document_type ~ '^[a-z][a-z0-9_]{1,63}$'),
    document_version TEXT NOT NULL CHECK (btrim(document_version) <> '' AND char_length(document_version) <= 64),
    document_url TEXT NOT NULL DEFAULT '' CHECK (char_length(document_url) <= 512),
    accepted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ip_masked TEXT NOT NULL DEFAULT '' CHECK (char_length(ip_masked) <= 64),
    user_agent_summary TEXT NOT NULL DEFAULT '' CHECK (char_length(user_agent_summary) <= 160),
    signup_method TEXT NOT NULL DEFAULT '' CHECK (signup_method IN ('', 'EMAIL_OTP', 'OAUTH', 'PASSWORD')),
    CONSTRAINT uq_iam_legal_acceptances_user_doc_ver UNIQUE (user_id, document_type, document_version)
);

CREATE INDEX idx_iam_legal_acceptances_user_accepted
    ON public.iam_legal_acceptances (user_id, accepted_at DESC, id DESC);

CREATE TRIGGER trg_iam_legal_acceptances_immutable
    BEFORE UPDATE OR DELETE ON public.iam_legal_acceptances
    FOR EACH ROW EXECUTE FUNCTION public.iam_forbid_mutation();

ALTER TABLE public.iam_legal_acceptances ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.iam_legal_acceptances FORCE ROW LEVEL SECURITY;

REVOKE ALL ON public.iam_legal_acceptances FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT ON public.iam_legal_acceptances TO role_app_tenant;

        CREATE POLICY iam_legal_acceptances_actor_read ON public.iam_legal_acceptances
            FOR SELECT TO role_app_tenant
            USING (user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid));

        CREATE POLICY iam_legal_acceptances_actor_insert ON public.iam_legal_acceptances
            FOR INSERT TO role_app_tenant
            WITH CHECK (user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT ON public.iam_legal_acceptances TO role_admin_ro;

        CREATE POLICY iam_legal_acceptances_admin_ro_read ON public.iam_legal_acceptances
            FOR SELECT TO role_admin_ro
            USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT ON public.iam_legal_acceptances TO role_admin_rw;

        CREATE POLICY iam_legal_acceptances_admin_rw_read ON public.iam_legal_acceptances
            FOR SELECT TO role_admin_rw
            USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON public.iam_legal_acceptances TO role_system_ro;

        CREATE POLICY iam_legal_acceptances_system_ro_read ON public.iam_legal_acceptances
            FOR SELECT TO role_system_ro
            USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TRIGGER IF EXISTS trg_iam_legal_acceptances_immutable ON public.iam_legal_acceptances;
DROP TABLE IF EXISTS public.iam_legal_acceptances;
