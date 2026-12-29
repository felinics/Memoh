-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Only the DDL owner may backfill across tenants. Neither policy survives
-- commit or rollback. FORCE RLS remains in effect for runtime roles.
SET LOCAL app.global_tx = 'on';
CREATE POLICY tmp_ws_owner_write ON public.ws_workspaces FOR ALL TO CURRENT_USER
    USING ((SELECT current_setting('app.global_tx', true) = 'on'))
    WITH CHECK ((SELECT current_setting('app.global_tx', true) = 'on'));
CREATE POLICY tmp_ws_owner_read ON public.ws_workspace_credentials FOR SELECT TO CURRENT_USER
    USING ((SELECT current_setting('app.global_tx', true) = 'on'));

WITH issuers AS (
    SELECT DISTINCT ON (tenant_id, workspace_id) tenant_id, workspace_id, created_by_actor_id
    FROM public.ws_workspace_credentials
    WHERE created_by_actor_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ORDER BY tenant_id, workspace_id, (revoked_at IS NULL) DESC, created_at DESC, id DESC
)
UPDATE public.ws_workspaces AS w
SET owner_scope = 'user', owner_user_id = issuers.created_by_actor_id,
    access_revision = w.access_revision + 1
FROM issuers
WHERE w.tenant_id = issuers.tenant_id AND w.id = issuers.workspace_id
  AND w.owner_scope = 'tenant';

DROP POLICY tmp_ws_owner_read ON public.ws_workspace_credentials;
DROP POLICY tmp_ws_owner_write ON public.ws_workspaces;
ALTER TABLE public.ws_workspaces ALTER COLUMN owner_scope SET DEFAULT 'user';

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_workspaces ALTER COLUMN owner_scope SET DEFAULT 'tenant';
-- Do not expose private registrations on a partial rollback. Only the
-- expansion's Down removes ownership data on an isolated database.
