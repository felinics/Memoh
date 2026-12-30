-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_session_dynamic_event_intents
    VALIDATE CONSTRAINT chk_agent_session_dynamic_event_intents_shape_v2;

-- The validated shape check enumerates all permitted kinds, including turn stops.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.agent_session_dynamic_event_intents DROP CONSTRAINT agent_session_dynamic_event_intents_event_kind_check;

-- The validated replacement retains both original shapes without interruption.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.agent_session_dynamic_event_intents DROP CONSTRAINT chk_agent_session_dynamic_event_intents_shape;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Drain turn stop intents before rollback. The original checks apply to new writes immediately.
ALTER TABLE public.agent_session_dynamic_event_intents
    ADD CONSTRAINT agent_session_dynamic_event_intents_event_kind_check
        CHECK (event_kind IN ('ask_answered', 'terminal_exited')) NOT VALID,
    ADD CONSTRAINT chk_agent_session_dynamic_event_intents_shape CHECK (
        (event_kind = 'terminal_exited' AND workspace_id IS NOT NULL AND execution_id IS NOT NULL)
        OR (event_kind = 'ask_answered' AND workspace_id IS NULL AND execution_id IS NULL)
    ) NOT VALID;
