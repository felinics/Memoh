-- name: LockEnrollmentTenant :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:ws_enrollment_tenant:' || sqlc.arg(tenant_id)::text, 0));

-- name: GetEnrollmentDBClock :one
SELECT clock_timestamp()::timestamptz;

-- name: PruneExpiredEnrollments :execrows
DELETE FROM public.ws_workspace_enrollments AS target
WHERE target.tenant_id = sqlc.arg(tenant_id)
  AND target.id = ANY(ARRAY(
      SELECT expired_pending.id FROM (
          SELECT e1.id FROM public.ws_workspace_enrollments AS e1
          WHERE e1.tenant_id = sqlc.arg(tenant_id)
            AND e1.redeemed_at IS NULL
            AND e1.expires_at <= sqlc.arg(before)::timestamptz
          ORDER BY e1.expires_at ASC, e1.id ASC
          LIMIT sqlc.arg(batch_limit)::int
      ) AS expired_pending
      UNION
      SELECT expired_redeemed.id FROM (
          SELECT e2.id FROM public.ws_workspace_enrollments AS e2
          WHERE e2.tenant_id = sqlc.arg(tenant_id)
            AND e2.redeemed_at IS NOT NULL
            AND e2.redeemed_at <= sqlc.arg(before)::timestamptz
          ORDER BY e2.redeemed_at ASC, e2.id ASC
          LIMIT sqlc.arg(batch_limit)::int
      ) AS expired_redeemed
      LIMIT sqlc.arg(batch_limit)::int
  ));

-- name: CountActiveEnrollments :one
SELECT count(*)::bigint
FROM public.ws_workspace_enrollments
WHERE tenant_id = sqlc.arg(tenant_id)
  AND redeemed_at IS NULL
  AND expires_at > sqlc.arg(db_now)::timestamptz;

-- name: InsertEnrollment :one
INSERT INTO public.ws_workspace_enrollments (
    id, tenant_id, token_sha256, token_prefix, environment, display_name, owner_scope, created_by_actor_id, created_at, expires_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id, tenant_id, token_prefix, environment, display_name, owner_scope, created_by_actor_id, created_at, expires_at, redeemed_at, workspace_id;

-- name: GetEnrollmentByID :one
SELECT e.id, e.tenant_id, e.token_prefix, e.environment, e.display_name, e.owner_scope, e.created_by_actor_id, e.created_at,
       e.expires_at, e.redeemed_at, e.workspace_id,
       COALESCE(w.name, '')::text AS workspace_name
FROM public.ws_workspace_enrollments AS e
LEFT JOIN public.ws_workspaces AS w
    ON w.tenant_id = e.tenant_id AND w.id = e.workspace_id
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.id = sqlc.arg(id);

-- name: FindEnrollmentByDigest :one
SELECT id, tenant_id, token_prefix, environment, display_name, owner_scope, created_by_actor_id, created_at, expires_at, redeemed_at, workspace_id
FROM public.ws_workspace_enrollments
WHERE token_sha256 = $1;

-- name: LockEnrollmentForRedeem :one
SELECT id, tenant_id, token_prefix, environment, display_name, owner_scope, created_by_actor_id, created_at, expires_at, redeemed_at, workspace_id
FROM public.ws_workspace_enrollments
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
FOR UPDATE;

-- name: RedeemEnrollment :one
WITH db_clock AS MATERIALIZED (
    SELECT clock_timestamp()::timestamptz AS now
)
UPDATE public.ws_workspace_enrollments AS e
SET redeemed_at = db_clock.now,
    workspace_id = sqlc.arg(workspace_id)
FROM db_clock
WHERE e.tenant_id = sqlc.arg(tenant_id)
  AND e.id = sqlc.arg(id)
  AND e.redeemed_at IS NULL
  AND e.expires_at > db_clock.now
RETURNING e.id, e.tenant_id, e.token_prefix, e.environment, e.display_name, e.owner_scope, e.created_by_actor_id, e.created_at, e.expires_at, e.redeemed_at, e.workspace_id;
