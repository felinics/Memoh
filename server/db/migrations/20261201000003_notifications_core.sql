-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.notif_inbox_items (
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    id UUID PRIMARY KEY,
    recipient_user_id UUID NOT NULL,
    scope_team_id UUID
        CHECK (scope_team_id IS NULL OR scope_team_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    category TEXT NOT NULL CHECK (category ~ '^[A-Z][A-Z0-9_]{1,63}$'),
    severity TEXT NOT NULL DEFAULT 'INFO' CHECK (severity IN ('INFO', 'WARNING', 'CRITICAL')),
    locale TEXT NOT NULL DEFAULT 'en-US' CHECK (btrim(locale) <> ''),
    title TEXT NOT NULL CHECK (btrim(title) <> ''),
    body TEXT NOT NULL CHECK (btrim(body) <> ''),
    template_id TEXT
        CHECK (template_id IS NULL OR template_id ~ '^[a-z0-9][a-z0-9._-]{1,127}$'),
    template_params JSONB
        CHECK (template_params IS NULL OR jsonb_typeof(template_params) = 'object'),
    action_path TEXT
        CHECK (action_path IS NULL OR (action_path LIKE '/%' AND action_path NOT LIKE '//%' AND action_path !~ '[\\\r\n\t]')),
    read_at TIMESTAMPTZ,
    dedup_key TEXT CHECK (dedup_key IS NULL OR btrim(dedup_key) <> ''),
    CONSTRAINT chk_notif_inbox_items_template_pair
        CHECK ((template_id IS NULL) = (template_params IS NULL))
);

CREATE INDEX idx_notif_inbox_items_unread
    ON public.notif_inbox_items (recipient_user_id, created_at DESC)
    WHERE read_at IS NULL;
CREATE INDEX idx_notif_inbox_items_user_active
    ON public.notif_inbox_items (recipient_user_id, created_at DESC, id DESC);
CREATE INDEX idx_notif_inbox_items_user_team_created
    ON public.notif_inbox_items (recipient_user_id, scope_team_id, created_at DESC, id DESC)
    WHERE scope_team_id IS NOT NULL;
CREATE INDEX idx_notif_inbox_items_created_at
    ON public.notif_inbox_items (created_at ASC);
CREATE INDEX idx_notif_inbox_items_scope_team
    ON public.notif_inbox_items (scope_team_id)
    WHERE scope_team_id IS NOT NULL;
CREATE UNIQUE INDEX uq_notif_inbox_items_dedup_key
    ON public.notif_inbox_items (recipient_user_id, dedup_key)
    WHERE dedup_key IS NOT NULL;

ALTER TABLE public.notif_inbox_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.notif_inbox_items FORCE ROW LEVEL SECURITY;

CREATE POLICY notif_inbox_items_actor_isolation ON public.notif_inbox_items
    USING (recipient_user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid))
    WITH CHECK (recipient_user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid));

CREATE TABLE public.notif_preferences (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL,
    scope_team_id UUID
        CHECK (scope_team_id IS NULL OR scope_team_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    category TEXT NOT NULL CHECK (category ~ '^[A-Z][A-Z0-9_]{1,63}$'),
    channel TEXT NOT NULL CHECK (channel ~ '^[a-z][a-z0-9_]{1,31}$'),
    enabled BOOLEAN NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_notif_preferences_scope_channel
        UNIQUE NULLS NOT DISTINCT (user_id, scope_team_id, category, channel)
);

CREATE INDEX idx_notif_preferences_user_scope
    ON public.notif_preferences (user_id, scope_team_id);
CREATE INDEX idx_notif_preferences_scope_team
    ON public.notif_preferences (scope_team_id)
    WHERE scope_team_id IS NOT NULL;

ALTER TABLE public.notif_preferences ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.notif_preferences FORCE ROW LEVEL SECURITY;

CREATE POLICY notif_preferences_actor_isolation ON public.notif_preferences
    USING (user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid))
    WITH CHECK (user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON
            public.notif_inbox_items,
            public.notif_preferences
        TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, DELETE ON public.notif_inbox_items TO role_worker;
        GRANT SELECT, DELETE ON public.notif_preferences TO role_worker;

        CREATE POLICY notif_inbox_items_worker_select ON public.notif_inbox_items
            FOR SELECT TO role_worker USING (
                (SELECT NULLIF(current_setting('app.team_id', true), '') IS NULL AND current_setting('app.global_tx', true) = 'on')
            );
        CREATE POLICY notif_inbox_items_worker_insert ON public.notif_inbox_items
            FOR INSERT TO role_worker WITH CHECK (
                (SELECT NULLIF(current_setting('app.team_id', true), '') IS NULL AND current_setting('app.global_tx', true) = 'on')
            );
        CREATE POLICY notif_inbox_items_worker_delete ON public.notif_inbox_items
            FOR DELETE TO role_worker USING (
                (SELECT NULLIF(current_setting('app.team_id', true), '') IS NULL AND current_setting('app.global_tx', true) = 'on')
            );

        CREATE POLICY notif_preferences_worker_select ON public.notif_preferences
            FOR SELECT TO role_worker USING (
                (SELECT NULLIF(current_setting('app.team_id', true), '') IS NULL AND current_setting('app.global_tx', true) = 'on')
            );
        CREATE POLICY notif_preferences_worker_delete ON public.notif_preferences
            FOR DELETE TO role_worker USING (
                (SELECT NULLIF(current_setting('app.team_id', true), '') IS NULL AND current_setting('app.global_tx', true) = 'on')
            );
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT ON
            public.notif_inbox_items,
            public.notif_preferences
        TO role_admin_ro;

        CREATE POLICY notif_inbox_items_admin_read ON public.notif_inbox_items
            FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY notif_preferences_admin_read ON public.notif_preferences
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON
            public.notif_inbox_items,
            public.notif_preferences
        TO role_system_ro;

        CREATE POLICY notif_inbox_items_system_read ON public.notif_inbox_items
            FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY notif_preferences_system_read ON public.notif_preferences
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.notif_preferences;
DROP TABLE IF EXISTS public.notif_inbox_items;
