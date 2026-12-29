-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Only scheduling metadata may be visible to the cross-tenant reader. A
-- completion listener references either the current result or one retired
-- result shared by all remaining listeners for that sequence.
-- +goose StatementBegin
CREATE FUNCTION public.pending_events_valid_listeners(
    entries jsonb, occurred timestamptz, seq bigint, frozen jsonb
) RETURNS boolean LANGUAGE sql STABLE SET search_path = pg_catalog AS $$
    SELECT CASE WHEN jsonb_typeof(entries) <> 'object' OR jsonb_typeof(frozen) <> 'object' THEN false ELSE (
        -- Guard conversions with CASE, not boolean evaluation order. Invalid
        -- JSON shapes and dates must fail the CHECK rather than abort a scan.
        WITH checked AS MATERIALIZED (
            SELECT v, CASE
                WHEN jsonb_typeof(v) <> 'object' THEN false
                WHEN EXISTS (
                    SELECT 1 FROM jsonb_each_text(v) AS field(name, stamp)
                    WHERE name IN ('timeout_at','created_at','occurred_at')
                      AND CASE WHEN
                          stamp ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T([01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9]([.][0-9]{1,6})?(Z|[+-][0-9]{2}:[0-5][0-9])$'
                          AND pg_input_is_valid(stamp, 'timestamptz')
                          THEN stamp::timestamptz <= '0001-01-01T00:00:00Z'::timestamptz
                          ELSE true END
                ) THEN false
                ELSE
                k ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}:[^[:cntrl:]]+$'
                AND left(k, 36) <> '00000000-0000-0000-0000-000000000000'
                AND substr(k, 38) COLLATE "pg_unicode_fast" !~ '^[[:space:]]|[[:space:]]$'
                AND octet_length(k) <= 293
                AND v - ARRAY['timeout_at','created_at','occurred_at','completion_seq'] = '{}'
                AND v ?& ARRAY['timeout_at','created_at']
                AND CASE
                    WHEN seq IS NULL THEN NOT v ? 'completion_seq'
                        AND (v->>'occurred_at')::timestamptz IS NOT DISTINCT FROM occurred
                    WHEN NOT v ? 'occurred_at' THEN NOT v ? 'completion_seq'
                    ELSE jsonb_typeof(v->'completion_seq') = 'number'
                        AND pg_input_is_valid(v->>'completion_seq', 'bigint')
                        AND v->'completion_seq' BETWEEN '1'::jsonb AND to_jsonb(seq)
                        AND (occurred IS NULL OR v->>'completion_seq' <> seq::text
                             OR (v->>'occurred_at')::timestamptz = occurred)
                END
            END IS TRUE AS valid
            FROM jsonb_each(entries) AS l(k, v)
        ), refs AS (
            SELECT coalesce(bool_and(valid), true) AS valid,
                   coalesce(array_agg(DISTINCT v->>'completion_seq') FILTER (
                       WHERE v ? 'completion_seq' AND (occurred IS NULL OR v->>'completion_seq' <> seq::text)
                   ), ARRAY[]::text[]) AS referenced_seqs
            FROM checked
        ), retired AS (
            SELECT count(*) AS n, coalesce(bool_and(CASE WHEN jsonb_typeof(v) = 'object' THEN (
                    jsonb_typeof(v->'source_id') = 'string' AND btrim(v->>'source_id') <> ''
                    AND v->>'source_id' = btrim(v->>'source_id')
                    AND v - ARRAY['source_id','payload'] = '{}'
                    AND v->'payload' <> 'null'::jsonb
                ) IS TRUE ELSE false END), true) AS valid
            FROM jsonb_each(frozen) AS f(k, v)
        )
        SELECT refs.valid
           AND retired.valid AND retired.n = cardinality(referenced_seqs) AND frozen ?& referenced_seqs
        FROM refs, retired
    ) END
$$;
-- +goose StatementEnd

CREATE TABLE public.pending_events (
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    event_id TEXT COLLATE "C" NOT NULL
        CHECK (octet_length(event_id) BETWEEN 1 AND 256 AND event_id !~ '[[:cntrl:]]'
            AND event_id COLLATE "pg_unicode_fast" !~ '^[[:space:]]|[[:space:]]$'),
    payload JSONB CHECK (payload <> 'null'::jsonb),
    occurred_at TIMESTAMPTZ CHECK (isfinite(occurred_at) AND occurred_at > '0001-01-01T00:00:00Z'::timestamptz),
    deadline TIMESTAMPTZ CHECK (isfinite(deadline) AND deadline > '0001-01-01T00:00:00Z'::timestamptz),
    completion_seq BIGINT CHECK (completion_seq >= 0),
    completion_source_id TEXT COLLATE "C"
        CHECK (completion_source_id <> '' AND completion_source_id = btrim(completion_source_id)),
    listeners JSONB NOT NULL DEFAULT '{}',
    frozen_payloads JSONB NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
        CHECK (isfinite(created_at) AND created_at > '0001-01-01T00:00:00Z'::timestamptz),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, event_id),
    CONSTRAINT chk_pending_events_occurred_pair CHECK ((payload IS NULL) = (occurred_at IS NULL)),
    CONSTRAINT chk_pending_events_lifecycle_shape CHECK (
        (deadline IS NOT NULL) = (completion_seq IS NULL OR occurred_at IS NOT NULL)
        AND (completion_source_id IS NOT NULL) = (completion_seq IS NOT NULL AND occurred_at IS NOT NULL)
    ),
    CONSTRAINT chk_pending_events_listeners CHECK (
        public.pending_events_valid_listeners(listeners, occurred_at, completion_seq, frozen_payloads)
    )
);

CREATE INDEX idx_pending_events_deadline
    ON public.pending_events (deadline, tenant_id, event_id)
    WHERE deadline IS NOT NULL AND (completion_seq IS NOT NULL OR listeners = '{}');

CREATE INDEX idx_pending_events_listeners
    ON public.pending_events (created_at, tenant_id, event_id)
    WHERE listeners <> '{}';

ALTER TABLE public.pending_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.pending_events FORCE ROW LEVEL SECURITY;

CREATE POLICY pending_events_select ON public.pending_events
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY pending_events_insert ON public.pending_events
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY pending_events_update ON public.pending_events
    FOR UPDATE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY pending_events_delete ON public.pending_events
    FOR DELETE
    USING (
        tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
        AND (completion_seq IS NULL OR completion_seq = 0) AND listeners = '{}'
    );

REVOKE ALL ON TABLE public.pending_events FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.pending_events TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            tenant_id, event_id, occurred_at, deadline, completion_seq, listeners, created_at
        ) ON public.pending_events TO role_system_ro;

        CREATE POLICY pending_events_system_read ON public.pending_events
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.pending_events;
DROP FUNCTION IF EXISTS public.pending_events_valid_listeners(jsonb, timestamptz, bigint, jsonb);
