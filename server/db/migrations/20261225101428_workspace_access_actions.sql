-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Existing file writers receive no implicit permission to run commands.
ALTER TABLE public.ws_workspace_grants
    ADD COLUMN can_execute BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN denied BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN restrict_team BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- The old service ignores administrator limits and lets writers execute.
-- Require an explicit review and removal of grants before downgrading.
SET LOCAL statement_timeout = '2s';
ALTER TABLE public.ws_workspace_grants ADD CONSTRAINT ws_no_overrides_on_rollback CHECK (false) NOT VALID;
ALTER TABLE public.ws_workspace_grants VALIDATE CONSTRAINT ws_no_overrides_on_rollback;
ALTER TABLE public.ws_workspace_grants DROP CONSTRAINT ws_no_overrides_on_rollback,
    DROP COLUMN can_execute, DROP COLUMN denied, DROP COLUMN restrict_team;

-- Verify each IAM credential family independently in the same rollback.
-- Older servers omit the issuer ceiling for tenant keys and interpret a
-- file-write scope as execution. Never silently broaden an issued token.
ALTER TABLE public.iam_personal_access_tokens ADD CONSTRAINT iam_no_legacy_workspace_writer
    CHECK (revoked_at IS NOT NULL OR NOT (scopes @> ARRAY['workspace:team', 'workspace:write'])) NOT VALID;
ALTER TABLE public.iam_personal_access_tokens VALIDATE CONSTRAINT iam_no_legacy_workspace_writer;
ALTER TABLE public.iam_personal_access_tokens DROP CONSTRAINT iam_no_legacy_workspace_writer;
ALTER TABLE public.iam_tenant_api_keys ADD CONSTRAINT iam_no_legacy_workspace_key
    CHECK (revoked_at IS NOT NULL OR NOT (scopes @> ARRAY['workspace:team'])) NOT VALID;
ALTER TABLE public.iam_tenant_api_keys VALIDATE CONSTRAINT iam_no_legacy_workspace_key;
ALTER TABLE public.iam_tenant_api_keys DROP CONSTRAINT iam_no_legacy_workspace_key;
