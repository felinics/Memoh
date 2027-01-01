-- name: SetNativeTicketSHA256 :exec
SELECT set_config('app.native_ticket_sha256', encode(sqlc.arg(token_sha256)::bytea, 'hex'), true);

-- name: CreateNativeAuthorization :exec
INSERT INTO public.iam_native_authorizations (
    id, device_code_sha256, user_code_normalized, client_name, verifier_challenge_sha256,
    status, poll_interval_seconds, expires_at, client_ip_masked, user_agent_summary, created_at, updated_at
)
VALUES (
    sqlc.arg(id), sqlc.arg(device_code_sha256), sqlc.arg(user_code_normalized), sqlc.arg(client_name),
    sqlc.arg(verifier_challenge_sha256), 'PENDING', sqlc.arg(poll_interval_seconds), sqlc.arg(expires_at),
    sqlc.arg(client_ip_masked), sqlc.arg(user_agent_summary), sqlc.arg(created_at), sqlc.arg(created_at)
);

-- name: GetPendingNativeAuthorization :one
SELECT id, device_code_sha256, user_code_normalized, client_name, verifier_challenge_sha256,
       status, approved_user_id, approved_tenant_id, poll_interval_seconds, last_polled_at,
       approved_at, consumed_at, expires_at, client_ip_masked, user_agent_summary, created_at, updated_at
FROM public.iam_native_authorizations
WHERE user_code_normalized = sqlc.arg(user_code_normalized)
  AND status = 'PENDING'
  AND expires_at > sqlc.arg(now)::timestamptz;

-- name: LockPendingNativeAuthorization :one
SELECT id, device_code_sha256, user_code_normalized, client_name, verifier_challenge_sha256,
       status, approved_user_id, approved_tenant_id, poll_interval_seconds, last_polled_at,
       approved_at, consumed_at, expires_at, client_ip_masked, user_agent_summary, created_at, updated_at
FROM public.iam_native_authorizations
WHERE user_code_normalized = sqlc.arg(user_code_normalized)
  AND status = 'PENDING'
  AND expires_at > sqlc.arg(now)::timestamptz
FOR UPDATE;

-- name: GetNativeAuthorizationByHash :one
SELECT id, device_code_sha256, user_code_normalized, client_name, verifier_challenge_sha256,
       status, approved_user_id, approved_tenant_id, poll_interval_seconds, last_polled_at,
       approved_at, consumed_at, expires_at, client_ip_masked, user_agent_summary, created_at, updated_at
FROM public.iam_native_authorizations
WHERE device_code_sha256 = $1;

-- name: LockNativeAuthorizationByHash :one
SELECT id, device_code_sha256, user_code_normalized, client_name, verifier_challenge_sha256,
       status, approved_user_id, approved_tenant_id, poll_interval_seconds, last_polled_at,
       approved_at, consumed_at, expires_at, client_ip_masked, user_agent_summary, created_at, updated_at
FROM public.iam_native_authorizations
WHERE device_code_sha256 = $1
FOR UPDATE;

-- name: ApproveNativeAuthorization :execrows
UPDATE public.iam_native_authorizations
SET status = 'APPROVED',
    approved_user_id = sqlc.arg(approved_user_id)::uuid,
    approved_tenant_id = sqlc.narg(approved_tenant_id)::uuid,
    approved_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id)
  AND status = 'PENDING'
  AND expires_at > sqlc.arg(now)::timestamptz;

-- name: DenyNativeAuthorization :execrows
UPDATE public.iam_native_authorizations
SET status = 'DENIED',
    updated_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id)
  AND status = 'PENDING'
  AND expires_at > sqlc.arg(now)::timestamptz;

-- name: CancelApprovedNativeAuthorizationsByApprover :execrows
UPDATE public.iam_native_authorizations
SET status = 'DENIED',
    updated_at = sqlc.arg(at)::timestamptz
WHERE approved_user_id = sqlc.arg(approved_user_id)
  AND status = 'APPROVED';

-- name: RecordNativeAuthorizationPoll :exec
UPDATE public.iam_native_authorizations
SET last_polled_at = sqlc.arg(last_polled_at),
    poll_interval_seconds = poll_interval_seconds + sqlc.arg(interval_delta)::int,
    updated_at = sqlc.arg(last_polled_at)
WHERE id = sqlc.arg(id);

-- name: ConsumeNativeAuthorization :execrows
UPDATE public.iam_native_authorizations
SET status = 'CONSUMED',
    consumed_at = sqlc.arg(consumed_at)::timestamptz,
    updated_at = sqlc.arg(consumed_at)::timestamptz
WHERE id = sqlc.arg(id)
  AND status = 'APPROVED'
  AND consumed_at IS NULL;

-- name: CreateNativeSession :one
INSERT INTO public.iam_sessions (
    id, user_id, token_sha256, user_agent_summary, ip_masked,
    created_at, last_seen_at, expires_at, absolute_expires_at,
    aal, step_up_verified_at, session_source, active_tenant_id, context_generation, link_tenant_id
)
VALUES (
    sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(token_sha256), sqlc.arg(user_agent_summary), sqlc.arg(ip_masked),
    sqlc.arg(created_at), sqlc.arg(created_at), sqlc.arg(expires_at), sqlc.arg(absolute_expires_at),
    'AAL1', NULL, 'native', sqlc.narg(active_tenant_id)::uuid, 1, NULL
)
RETURNING id, user_id, active_tenant_id, link_tenant_id, context_generation, expires_at, absolute_expires_at, revoked_at;

-- name: ResolveNativeRootGrant :one
SELECT s.id, s.user_id, s.active_tenant_id, s.link_tenant_id, s.context_generation,
       s.expires_at, s.absolute_expires_at, s.revoked_at,
       u.status AS user_status, p.enrollment_id AS pending_enrollment_id,
       p.workspace_credential_id AS pending_workspace_credential_id, p.confirm_expires_at,
       (p.session_id IS NOT NULL AND p.confirm_expires_at <= clock_timestamp())::boolean AS confirmation_expired
FROM public.iam_sessions AS s
JOIN public.iam_users AS u ON u.id = s.user_id
LEFT JOIN public.iam_native_session_pending_confirmations AS p ON p.session_id = s.id
WHERE s.token_sha256 = $1
  AND s.session_source = 'native';

-- name: GetNativeSessionSnapshot :one
SELECT s.id, s.user_id, s.active_tenant_id, s.link_tenant_id, s.context_generation,
       s.expires_at, s.absolute_expires_at, s.revoked_at,
       u.status AS user_status
FROM public.iam_sessions AS s
JOIN public.iam_users AS u ON u.id = s.user_id
WHERE s.id = $1
  AND s.session_source = 'native';

-- Missing sessions or memberships confer no authority. Check the returned session
-- state and role against each binding in the same read transaction.
-- name: ListNativeSessionAuthSnapshots :many
SELECT s.id, s.user_id, s.session_source, s.revoked_at, s.expires_at, s.link_tenant_id,
       u.status AS user_status, tm.role
FROM public.iam_sessions AS s
JOIN public.iam_users AS u ON u.id = s.user_id
JOIN public.iam_tenant_members AS tm
    ON tm.tenant_id = sqlc.arg(tenant_id) AND tm.user_id = s.user_id
WHERE s.id = ANY(sqlc.arg(session_ids)::uuid[])
  AND s.session_source = 'native'
LIMIT cardinality(sqlc.arg(session_ids)::uuid[]);

-- name: LockNativeSessionByID :one
SELECT id, user_id, active_tenant_id, link_tenant_id, context_generation,
       expires_at, absolute_expires_at, revoked_at, token_sha256
FROM public.iam_sessions
WHERE id = $1
  AND session_source = 'native'
FOR UPDATE;

-- name: LockNativeSessionByIDForShare :one
SELECT id, user_id, active_tenant_id, link_tenant_id, context_generation,
       expires_at, absolute_expires_at, revoked_at, token_sha256
FROM public.iam_sessions
WHERE id = $1
  AND session_source = 'native'
FOR SHARE;

-- name: UpdateNativeSessionActiveTeam :one
UPDATE public.iam_sessions
SET active_tenant_id = sqlc.arg(active_tenant_id)::uuid,
    context_generation = context_generation + 1
WHERE id = sqlc.arg(id)
  AND user_id = sqlc.arg(user_id)
  AND session_source = 'native'
  AND revoked_at IS NULL
  AND context_generation = sqlc.arg(expected_context_generation)
RETURNING active_tenant_id, context_generation;

-- name: UpdateNativeSessionLinkTenant :one
UPDATE public.iam_sessions
SET link_tenant_id = sqlc.narg(link_tenant_id)::uuid
WHERE id = sqlc.arg(id)
  AND user_id = sqlc.arg(user_id)
  AND session_source = 'native'
  AND revoked_at IS NULL
RETURNING id, user_id, active_tenant_id, link_tenant_id, context_generation, expires_at, absolute_expires_at, revoked_at;

-- name: RevokeSingleSessionDetailed :one
UPDATE public.iam_sessions
SET revoked_at = sqlc.arg(at)::timestamptz,
    context_generation = CASE WHEN session_source = 'native' THEN context_generation + 1 ELSE context_generation END
WHERE id = sqlc.arg(id)
  AND user_id = sqlc.arg(user_id)
  AND revoked_at IS NULL
RETURNING id, user_id, session_source, link_tenant_id, token_sha256;

-- name: RevokeOtherSessionsDetailed :many
UPDATE public.iam_sessions
SET revoked_at = sqlc.arg(at)::timestamptz,
    context_generation = CASE WHEN session_source = 'native' THEN context_generation + 1 ELSE context_generation END
WHERE user_id = sqlc.arg(user_id)
  AND id <> sqlc.arg(keep_id)::uuid
  AND revoked_at IS NULL
RETURNING id, user_id, session_source, link_tenant_id, token_sha256;

-- name: RevokeAllUserSessionsAdmin :many
UPDATE public.iam_sessions
SET revoked_at = sqlc.arg(at)::timestamptz
WHERE user_id = sqlc.arg(user_id)
  AND revoked_at IS NULL
RETURNING id, user_id, session_source, link_tenant_id, token_sha256;

-- name: RevokeAllNativeSessionsForUser :many
UPDATE public.iam_sessions
SET revoked_at = sqlc.arg(at)::timestamptz,
    context_generation = context_generation + 1
WHERE user_id = sqlc.arg(user_id)
  AND session_source = 'native'
  AND revoked_at IS NULL
RETURNING id, user_id, link_tenant_id, token_sha256;

-- name: InsertNativeTicket :exec
INSERT INTO public.iam_native_tickets (
    id, token_sha256, session_id, user_id, tenant_id, audience,
    context_generation, workspace_credential_id, expires_at, created_at
)
VALUES (
    sqlc.arg(id), sqlc.arg(token_sha256), sqlc.arg(session_id), sqlc.arg(user_id),
    sqlc.narg(tenant_id)::uuid, sqlc.arg(audience), sqlc.arg(context_generation),
    sqlc.narg(workspace_credential_id)::uuid, sqlc.arg(expires_at), sqlc.arg(created_at)
);

-- name: ResolveNativeTicketByHash :one
SELECT t.id, t.session_id, t.user_id, t.tenant_id, t.audience, t.context_generation,
       t.workspace_credential_id, t.expires_at,
       s.session_source, s.active_tenant_id, s.link_tenant_id,
       s.context_generation AS session_context_generation,
       s.expires_at AS session_expires_at, s.absolute_expires_at AS session_absolute_expires_at,
       s.revoked_at AS session_revoked_at,
       u.status AS user_status,
       (p.session_id IS NOT NULL AND p.confirm_expires_at <= clock_timestamp())::boolean AS confirmation_expired
FROM public.iam_native_tickets AS t
JOIN public.iam_sessions AS s ON s.id = t.session_id
JOIN public.iam_users AS u ON u.id = t.user_id
LEFT JOIN public.iam_native_session_pending_confirmations AS p ON p.session_id = s.id
WHERE t.token_sha256 = sqlc.arg(token_sha256)
  AND (p.session_id IS NULL OR (t.audience = 'LINK' AND t.workspace_credential_id = p.workspace_credential_id
       AND t.tenant_id = p.link_tenant_id AND t.user_id = p.user_id))
  AND (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL
  AND t.token_sha256 = (SELECT decode(NULLIF(current_setting('app.native_ticket_sha256', true), ''), 'hex'));

-- name: DeleteNativeTicketsBySession :execrows
DELETE FROM public.iam_native_tickets
WHERE session_id = sqlc.arg(session_id);

-- name: DeleteUserFacingNativeTicketsBySession :execrows
DELETE FROM public.iam_native_tickets
WHERE session_id = sqlc.arg(session_id)
  AND audience IN ('API', 'CONNECTOR');

-- name: DeleteNativeTicketsByUser :execrows
DELETE FROM public.iam_native_tickets
WHERE user_id = sqlc.arg(user_id);

-- name: PurgeExpiredNativeAuthorizations :execrows
DELETE FROM public.iam_native_authorizations
WHERE id IN (
    SELECT id FROM public.iam_native_authorizations
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: PurgeExpiredNativeTickets :execrows
DELETE FROM public.iam_native_tickets
WHERE id IN (
    SELECT id FROM public.iam_native_tickets
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: GetEnrollmentClaimTime :one
SELECT clock_timestamp()::timestamptz AS claimed_at;

-- name: GetEnrollmentBrowserSession :one
SELECT s.id, s.user_id, s.created_at, s.expires_at, s.absolute_expires_at, u.status AS user_status,
       u.credentials_revoked_at
FROM public.iam_sessions AS s
JOIN public.iam_users AS u ON u.id = s.user_id
WHERE s.id = sqlc.arg(session_id) AND s.user_id = sqlc.arg(user_id)
  AND s.session_source = 'browser' AND s.active_tenant_id IS NULL AND s.revoked_at IS NULL
  AND s.expires_at > clock_timestamp() AND s.absolute_expires_at > clock_timestamp();

-- User lock first; the caller must verify all requested sessions and deadlines after locking.
-- name: LockEnrollmentSessions :many
SELECT id, user_id, session_source, active_tenant_id, link_tenant_id, context_generation,
       created_at, expires_at, absolute_expires_at, revoked_at, token_sha256
FROM public.iam_sessions
WHERE user_id = sqlc.arg(user_id) AND id = ANY(sqlc.arg(session_ids)::uuid[])
ORDER BY id LIMIT 2
FOR UPDATE;

-- name: LockUnconfirmedNativeSession :one
SELECT id, user_id, link_tenant_id, revoked_at FROM public.iam_sessions
WHERE id = sqlc.arg(session_id) AND user_id = sqlc.arg(user_id) AND session_source = 'native'
FOR UPDATE SKIP LOCKED;

-- Insert only for a newly created native session, never a reused grant.
-- name: InsertNativePendingConfirmation :exec
INSERT INTO public.iam_native_session_pending_confirmations (
    session_id, user_id, link_tenant_id, enrollment_id, workspace_id, workspace_credential_id, confirm_expires_at
) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- The parent session lock serializes writes. No UPDATE privilege on the companion table.
-- name: GetNativePendingConfirmation :one
SELECT session_id, user_id, link_tenant_id, enrollment_id, workspace_id, workspace_credential_id,
       confirm_expires_at, created_at, (confirm_expires_at > clock_timestamp())::boolean AS live
FROM public.iam_native_session_pending_confirmations
WHERE session_id = $1;

-- name: DeleteNativePendingConfirmation :one
DELETE FROM public.iam_native_session_pending_confirmations
WHERE session_id = sqlc.arg(session_id) AND user_id = sqlc.arg(user_id)
  AND enrollment_id = sqlc.arg(enrollment_id)
RETURNING session_id, user_id, link_tenant_id, enrollment_id, workspace_id, workspace_credential_id,
          confirm_expires_at, created_at, (confirm_expires_at > clock_timestamp())::boolean AS live;

-- name: ListExpiredNativePendingConfirmations :many
SELECT session_id, user_id, link_tenant_id, enrollment_id, confirm_expires_at
FROM public.iam_native_session_pending_confirmations
WHERE confirm_expires_at <= (SELECT clock_timestamp())
ORDER BY confirm_expires_at, session_id LIMIT 50;
