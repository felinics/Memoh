-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Not part of the query model. Keep the internal key for joins only. Missing
-- settings (including pooled connections reset to '') must match nothing.
CREATE VIEW public.agent_sql_owned WITH (security_invoker=true, security_barrier=true) AS
SELECT s.tenant_id, s.id, s.conversation_id, s.title, s.archived_at,
       s.created_at, s.updated_at, s.turn_open, s.turn_clock, s.revert_clock,
       NOT s.turn_open AND s.next_await_timeout_at IS NOT NULL AS waiting
FROM public.agent_sessions AS s
WHERE s.tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  AND s.actor_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND s.conversation_id IS NOT NULL;

CREATE VIEW public.agent_sql_sessions WITH (security_invoker=true, security_barrier=true) AS
SELECT s.conversation_id, s.title, s.archived_at, s.created_at, s.updated_at,
       s.turn_open, s.turn_clock, s.revert_clock, s.waiting,
       cfg.payload ->> 'provider_id' AS provider_id,
       cfg.payload ->> 'protocol' AS protocol, cfg.payload ->> 'model' AS model,
       cfg.payload ->> 'reasoning_effort' AS reasoning_effort,
       cfg.payload ->> 'service_tier' AS service_tier,
       cfg.payload #>> '{cwd,environment_id}' AS workspace_id,
       cfg.payload #>> '{cwd,path}' AS working_directory
FROM public.agent_sql_owned AS s
LEFT JOIN LATERAL (
    SELECT c.payload FROM public.agent_session_commits AS c
    WHERE c.tenant_id = s.tenant_id AND c.agent_session_id = s.id
      AND c.commit_type = 'Snapshot.LlmSettings'
    ORDER BY c.commit_index DESC, c.part_index DESC LIMIT 1
) AS cfg ON true;

-- Rebuild each payload from public scalars. Never copy opaque objects,
-- tool arguments/output, answer bodies, replay state or provider diagnostics.
CREATE VIEW public.agent_sql_commits WITH (security_invoker=true, security_barrier=true) AS
SELECT s.conversation_id, c.commit_index, c.part_index, c.commit_type, c.created_at,
       jsonb_strip_nulls(jsonb_build_object('type', c.payload ->> 'type') ||
       CASE c.payload ->> 'type'
         WHEN 'Work.CompletedTool' THEN jsonb_build_object(
             'tool', c.payload #>> '{call,name}',
             'instance_id', c.payload #>> '{call,instance_id}',
             'settlement', c.payload ->> 'settlement_kind',
             'is_error', COALESCE(c.payload #>> '{result,is_error}', 'false') = 'true',
             'phase', c.payload #>> '{result,output,phase}',
             'exit_code', (c.payload #>> '{result,output,exit_code}')::int)
         WHEN 'Work.Event.ExecutionUpdated' THEN jsonb_build_object(
             'execution_id', c.payload ->> 'execution_id',
             'status', c.payload ->> 'status', 'exit_code', (c.payload ->> 'exit_code')::int)
         WHEN 'Completed.Failure' THEN jsonb_build_object(
             'error_kind', c.payload ->> 'kind', 'abort_reason', c.payload ->> 'abort_reason')
         WHEN 'IndexEvent.Steer.AskUserAnswered' THEN jsonb_build_object('ask_id', (c.payload ->> 'ask_id')::bigint)
         WHEN 'IndexEvent.Steer.Schedule' THEN jsonb_build_object('schedule_id', c.payload ->> 'schedule_id')
         WHEN 'Snapshot.PendingTools' THEN jsonb_build_object('pending_count', jsonb_array_length(c.payload -> 'calls'))
         ELSE '{}'::jsonb
       END) AS payload,
       CASE WHEN c.payload ->> 'type' IN ('IndexEvent.Steer.UserMessage', 'AssistantMessage.Commentary', 'AssistantMessage.Final')
            THEN left(jsonb_path_query_first(c.payload, '$.parts[*] ? (@.type == "text" && @.text.type() == "string").text') #>> '{}', 256)
            WHEN c.commit_type = 'Work.CompletedTool' THEN left(c.payload #>> '{call,name}', 128)
       END AS preview
FROM public.agent_sql_owned AS s
JOIN public.agent_session_commits AS c ON c.tenant_id = s.tenant_id AND c.agent_session_id = s.id;

CREATE VIEW public.agent_sql_timeline WITH (security_invoker=true, security_barrier=true) AS
SELECT conversation_id, commit_index, part_index, commit_type, created_at, preview,
       payload ->> 'tool' AS tool, (payload ->> 'is_error')::boolean AS is_error,
       payload ->> 'error_kind' AS error_kind, payload ->> 'abort_reason' AS abort_reason
FROM public.agent_sql_commits;

CREATE VIEW public.agent_sql_usage WITH (security_invoker=true, security_barrier=true) AS
SELECT s.conversation_id, c.commit_index, c.part_index, c.created_at,
       c.payload ->> 'provider_id' AS provider_id, c.payload ->> 'model' AS model,
       (c.payload ->> 'input_tokens')::bigint AS input_tokens,
       (c.payload ->> 'output_tokens')::bigint AS output_tokens,
       (c.payload ->> 'cached_tokens')::bigint AS cached_tokens,
       (c.payload ->> 'cache_creation_tokens')::bigint AS cache_creation_tokens,
       (c.payload ->> 'reasoning_tokens')::bigint AS reasoning_tokens,
       (c.payload ->> 'total_tokens')::bigint AS total_tokens,
       (c.payload ->> 'duration_ms')::bigint AS duration_ms,
       (c.payload ->> 'ttft_ms')::bigint AS ttft_ms,
       (c.payload ->> 'retries')::int AS retries
FROM public.agent_sql_owned AS s
JOIN public.agent_session_commits AS c ON c.tenant_id = s.tenant_id AND c.agent_session_id = s.id
WHERE c.commit_type = 'Log.ProviderRequest';

CREATE VIEW public.agent_sql_schedules WITH (security_invoker=true, security_barrier=true) AS
SELECT s.conversation_id, a.id AS schedule_id, a.description
FROM public.agent_sql_owned AS s
JOIN public.agent_session_schedules AS a ON a.tenant_id = s.tenant_id AND a.agent_session_id = s.id;

CREATE VIEW public.agent_sql_asks WITH (security_invoker=true, security_barrier=true) AS
SELECT s.conversation_id, c.commit_index, c.part_index, c.created_at,
       (e.item ->> 'ask_id')::bigint AS ask_id, e.item ->> 'status' AS status,
       e.item ->> 'source' AS source, e.item ->> 'delivery_mode' AS delivery_mode
FROM public.agent_sql_owned AS s
JOIN public.agent_session_commits AS c ON c.tenant_id = s.tenant_id AND c.agent_session_id = s.id
CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN c.commit_type = 'Snapshot.AskUser'
    THEN c.payload -> 'entries' ELSE '[]'::jsonb END) AS e(item)
WHERE c.commit_type = 'Snapshot.AskUser';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT ON public.agent_sql_owned, public.agent_sql_sessions, public.agent_sql_commits,
            public.agent_sql_timeline, public.agent_sql_usage, public.agent_sql_schedules,
            public.agent_sql_asks TO role_app_tenant;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP VIEW public.agent_sql_asks, public.agent_sql_schedules, public.agent_sql_usage,
          public.agent_sql_timeline, public.agent_sql_commits, public.agent_sql_sessions,
          public.agent_sql_owned;
