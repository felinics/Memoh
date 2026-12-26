-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Reserve heap page headroom on agent_sessions so high-frequency lease and request_in_flight
-- transitions remain HOT even under dense session inserts.
ALTER TABLE public.agent_sessions SET (fillfactor = 70);

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions RESET (fillfactor);
