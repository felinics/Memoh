-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Reserve heap page space for HOT updates to leases and turn state.
ALTER TABLE public.agent_sessions SET (fillfactor = 70);

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions RESET (fillfactor);
