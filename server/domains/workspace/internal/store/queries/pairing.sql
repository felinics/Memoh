-- name: LockPairingTenant :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:ws_pairing_tenant:' || sqlc.arg(tenant_id)::text, 0));

-- name: GetPairingDBClock :one
SELECT clock_timestamp()::timestamptz;

-- name: PruneExpiredPairings :execrows
DELETE FROM public.ws_workspace_pairings AS target
WHERE target.tenant_id = sqlc.arg(tenant_id)
  AND target.id = ANY(ARRAY(
      SELECT expired_pending.id FROM (
          SELECT p1.id FROM public.ws_workspace_pairings AS p1
          WHERE p1.tenant_id = sqlc.arg(tenant_id)
            AND p1.status = 'pending'
            AND p1.expires_at <= sqlc.arg(before)::timestamptz
          ORDER BY p1.expires_at ASC, p1.id ASC
          LIMIT sqlc.arg(batch_limit)::int
      ) AS expired_pending
      UNION
      SELECT expired_resolved.id FROM (
          SELECT p2.id FROM public.ws_workspace_pairings AS p2
          WHERE p2.tenant_id = sqlc.arg(tenant_id)
            AND p2.resolved_at IS NOT NULL
            AND p2.resolved_at <= sqlc.arg(before)::timestamptz
          ORDER BY p2.resolved_at ASC, p2.id ASC
          LIMIT sqlc.arg(batch_limit)::int
      ) AS expired_resolved
      LIMIT sqlc.arg(batch_limit)::int
  ));

-- name: CountActivePairings :one
SELECT count(*)::bigint
FROM public.ws_workspace_pairings
WHERE tenant_id = sqlc.arg(tenant_id)
  AND status = 'pending'
  AND expires_at > sqlc.arg(db_now)::timestamptz;

-- name: InsertPairing :one
INSERT INTO public.ws_workspace_pairings (
    id, tenant_id, proof_sha256, code_sha256, environment, expires_at, status,owner_scope
)
VALUES ($1, $2, $3, $4, $5, $6, 'pending',$7)
RETURNING id, tenant_id, proof_sha256, code_sha256, environment,
          token_sha256, token_prefix, expires_at, resolved_at, status, workspace_id, owner_scope;

-- name: LockPairing :one
SELECT id, tenant_id, proof_sha256, code_sha256, environment,
       token_sha256, token_prefix, expires_at, resolved_at, status, workspace_id, owner_scope
FROM public.ws_workspace_pairings
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
FOR UPDATE;

-- name: LockPairingByCode :one
SELECT id, tenant_id, proof_sha256, code_sha256, environment,
       token_sha256, token_prefix, expires_at, resolved_at, status, workspace_id, owner_scope
FROM public.ws_workspace_pairings
WHERE tenant_id = sqlc.arg(tenant_id) AND code_sha256 = sqlc.arg(code_sha256)
FOR UPDATE;

-- name: BindPairing :one
UPDATE public.ws_workspace_pairings
SET token_sha256 = sqlc.arg(token_sha256),
    token_prefix = sqlc.arg(token_prefix)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND status = 'pending'
  AND token_sha256 IS NULL
  AND token_prefix IS NULL
  AND expires_at > clock_timestamp()
RETURNING id, tenant_id, proof_sha256, code_sha256, environment,
          token_sha256, token_prefix, expires_at, resolved_at, status, workspace_id, owner_scope;

-- name: ApprovePairing :one
WITH db_clock AS MATERIALIZED (
    SELECT clock_timestamp()::timestamptz AS now
)
UPDATE public.ws_workspace_pairings AS p
SET status = 'approved',
    resolved_at = db_clock.now,
    workspace_id = sqlc.arg(workspace_id)
FROM db_clock
WHERE p.tenant_id = sqlc.arg(tenant_id)
  AND p.id = sqlc.arg(id)
  AND p.status = 'pending'
  AND p.token_sha256 IS NOT NULL
  AND p.token_prefix IS NOT NULL
  AND p.expires_at > db_clock.now
RETURNING p.id, p.tenant_id, p.proof_sha256, p.code_sha256, p.environment,
          p.token_sha256, p.token_prefix, p.expires_at, p.resolved_at, p.status, p.workspace_id, p.owner_scope;

-- name: FinishPairing :one
WITH db_clock AS MATERIALIZED (
    SELECT clock_timestamp()::timestamptz AS now
)
UPDATE public.ws_workspace_pairings AS p
SET status = sqlc.arg(status),
    resolved_at = db_clock.now,
    workspace_id = NULL
FROM db_clock
WHERE p.tenant_id = sqlc.arg(tenant_id)
  AND p.id = sqlc.arg(id)
  AND p.status = 'pending'
  AND p.expires_at > db_clock.now
RETURNING p.id, p.tenant_id, p.proof_sha256, p.code_sha256, p.environment,
          p.token_sha256, p.token_prefix, p.expires_at, p.resolved_at, p.status, p.workspace_id, p.owner_scope;
