-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Keep both original checks in force until the replacement is validated.
ALTER TABLE public.agent_session_dynamic_event_intents
    ADD CONSTRAINT chk_agent_session_dynamic_event_intents_shape_v2 CHECK (
        (event_kind = 'terminal_exited' AND workspace_id IS NOT NULL AND execution_id IS NOT NULL)
        OR (event_kind = 'ask_answered' AND workspace_id IS NULL AND execution_id IS NULL)
        OR (event_kind = 'turn_stopped' AND workspace_id IS NULL AND execution_id IS NULL
            AND owner_session_id IS NOT NULL AND NOT notify_owner)
    ) NOT VALID;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Rollback fails rather than discarding any undelivered turn stops.
ALTER TABLE public.agent_session_dynamic_event_intents
    VALIDATE CONSTRAINT agent_session_dynamic_event_intents_event_kind_check,
    VALIDATE CONSTRAINT chk_agent_session_dynamic_event_intents_shape;

-- Both original checks are valid again.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.agent_session_dynamic_event_intents DROP CONSTRAINT chk_agent_session_dynamic_event_intents_shape_v2;
