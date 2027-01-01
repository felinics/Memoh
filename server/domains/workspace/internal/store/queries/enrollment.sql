-- name: LockEnrollmentTenant :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:ws_enrollment_tenant:' || sqlc.arg(tenant_id)::text, 0));

-- name: GetEnrollmentDBClock :one
SELECT clock_timestamp()::timestamptz;

-- name: PruneExpiredEnrollments :execrows
DELETE FROM public.ws_workspace_enrollments AS target
WHERE target.tenant_id = sqlc.arg(tenant_id)
  AND NOT EXISTS (
      SELECT 1 FROM public.ws_workspace_portal_approvals AS a
      WHERE a.tenant_id = target.tenant_id AND a.enrollment_id = target.id
        AND a.state IN ('AWAITING_APPROVAL', 'APPROVED', 'CLAIMED_BOUND')
  )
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
  AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL
  AND expires_at > sqlc.arg(db_now)::timestamptz
  AND expires_at > clock_timestamp();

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
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.id = sqlc.arg(id)
  AND e.protocol_version = 'legacy_v1';

-- name: FindEnrollmentByDigest :one
SELECT id, tenant_id, token_prefix, environment, display_name, owner_scope, created_by_actor_id, created_at, expires_at, redeemed_at, workspace_id
FROM public.ws_workspace_enrollments
WHERE token_sha256 = $1 AND protocol_version = 'legacy_v1';

-- name: LockEnrollmentForRedeem :one
SELECT id, tenant_id, token_prefix, environment, display_name, owner_scope, created_by_actor_id, created_at, expires_at, redeemed_at, workspace_id
FROM public.ws_workspace_enrollments
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
  AND protocol_version = 'legacy_v1'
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
  AND e.protocol_version = 'legacy_v1'
  AND e.redeemed_at IS NULL
  AND e.expires_at > db_clock.now
RETURNING e.id, e.tenant_id, e.token_prefix, e.environment, e.display_name, e.owner_scope, e.created_by_actor_id, e.created_at, e.expires_at, e.redeemed_at, e.workspace_id;

-- Serialize issuance with LockEnrollmentTenant, including legacy issuance.
-- name: CancelPreviousPortalEnrollment :execrows
UPDATE public.ws_workspace_enrollments
SET portal_canceled_at = clock_timestamp()
WHERE tenant_id = sqlc.arg(tenant_id) AND created_by_actor_id = sqlc.arg(created_by_actor_id)
  AND initiator_browser_session_id = sqlc.arg(initiator_browser_session_id)::uuid
  AND protocol_version = 'portal_v1'
  AND redeemed_at IS NULL AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL
  AND expires_at > clock_timestamp();

-- name: CountActivePortalEnrollments :one
SELECT count(*)::bigint FROM public.ws_workspace_enrollments
WHERE tenant_id = sqlc.arg(tenant_id) AND created_by_actor_id = sqlc.arg(created_by_actor_id)
  AND protocol_version = 'portal_v1'
  AND redeemed_at IS NULL AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL
  AND expires_at > clock_timestamp();

-- name: InsertPortalEnrollment :one
WITH ts AS MATERIALIZED (SELECT clock_timestamp()::timestamptz AS at_time)
INSERT INTO public.ws_workspace_enrollments (
    id, tenant_id, token_sha256, token_prefix, environment, display_name, owner_scope,
    created_by_actor_id, initiator_browser_session_id, protocol_version, created_at, expires_at
)
SELECT sqlc.arg(id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(token_sha256)::bytea,
       sqlc.arg(token_prefix)::text, sqlc.arg(environment)::text, sqlc.arg(display_name)::text,
       sqlc.arg(owner_scope)::text, sqlc.arg(created_by_actor_id)::uuid,
       sqlc.arg(initiator_browser_session_id)::uuid, 'portal_v1', ts.at_time, ts.at_time + interval '30 minutes'
FROM ts
RETURNING id, tenant_id, created_at, expires_at;

-- name: FindPortalEnrollmentByDigest :one
SELECT id, tenant_id, environment, owner_scope, created_by_actor_id, initiator_browser_session_id
FROM public.ws_workspace_enrollments
WHERE token_sha256 = $1 AND protocol_version = 'portal_v1'
  AND redeemed_at IS NULL AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL
  AND expires_at > clock_timestamp();

-- name: LockPortalEnrollment :one
SELECT id, tenant_id, environment, display_name, owner_scope, created_by_actor_id,
       initiator_browser_session_id, expires_at, portal_redeemed_at, portal_canceled_at, redeemed_at, workspace_id
FROM public.ws_workspace_enrollments
WHERE tenant_id = $1 AND id = $2 AND protocol_version = 'portal_v1'
FOR UPDATE;

-- name: CancelIssuedPortalEnrollment :execrows
UPDATE public.ws_workspace_enrollments
SET portal_canceled_at = clock_timestamp()
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND protocol_version = 'portal_v1'
  AND created_by_actor_id = sqlc.arg(created_by_actor_id)
  AND initiator_browser_session_id = sqlc.arg(initiator_browser_session_id)::uuid
  AND redeemed_at IS NULL AND portal_redeemed_at IS NULL AND portal_canceled_at IS NULL
  AND expires_at > clock_timestamp();

-- name: RedeemPortalEnrollment :one
WITH ts AS MATERIALIZED (SELECT clock_timestamp()::timestamptz AS at_time)
UPDATE public.ws_workspace_enrollments AS e
SET portal_redeemed_at = ts.at_time
FROM ts
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.id = sqlc.arg(id) AND e.protocol_version = 'portal_v1'
  AND e.token_sha256 = sqlc.arg(token_sha256) AND e.owner_scope = sqlc.arg(owner_scope)
  AND e.redeemed_at IS NULL AND e.portal_redeemed_at IS NULL AND e.portal_canceled_at IS NULL
  AND e.expires_at > ts.at_time
RETURNING e.portal_redeemed_at;

-- Execute after locking both rows and inserting the reserved registration, before MarkPortalApprovalClaimed.
-- name: BindPortalEnrollment :one
UPDATE public.ws_workspace_enrollments AS e
SET redeemed_at = sqlc.arg(claimed_at)::timestamptz, workspace_id = a.reserved_workspace_id
FROM public.ws_workspace_portal_approvals AS a
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.id = sqlc.arg(enrollment_id)
  AND e.protocol_version = 'portal_v1' AND e.portal_redeemed_at IS NOT NULL
  AND e.redeemed_at IS NULL AND e.portal_canceled_at IS NULL
  AND a.tenant_id = e.tenant_id AND a.enrollment_id = e.id
  AND a.attempt_id = sqlc.arg(attempt_id) AND a.state = 'APPROVED' AND a.claim_expires_at > clock_timestamp()
RETURNING e.workspace_id, e.redeemed_at;
