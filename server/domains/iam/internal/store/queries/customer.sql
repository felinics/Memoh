-- name: CreateOTPChallenge :exec
INSERT INTO public.iam_otp_challenges (id, email_normalized, purpose, code_hmac, magic_token_sha256, max_attempts,
                                expires_at, locale, created_at)
VALUES (sqlc.arg(id), sqlc.arg(email_normalized), coalesce(nullif(sqlc.arg(purpose)::text, ''), 'LOGIN'),
        sqlc.arg(code_hmac), sqlc.narg(magic_token_sha256)::bytea, coalesce(nullif(sqlc.arg(max_attempts)::int, 0), 5),
        sqlc.arg(expires_at),
        coalesce(nullif(sqlc.arg(locale)::text, ''), 'en-US'), sqlc.arg(created_at));

-- name: GetOTPChallengeEmail :one
SELECT email_normalized FROM public.iam_otp_challenges WHERE id = $1;

-- name: GetOTPChallengeEmailByMagicToken :one
SELECT email_normalized FROM public.iam_otp_challenges WHERE magic_token_sha256 IS NOT NULL AND magic_token_sha256 = $1;

-- name: GetOTPChallengeForUpdate :one
SELECT id, email_normalized, purpose, code_hmac, magic_token_sha256, attempts, max_attempts, expires_at, consumed_at, locale, created_at FROM public.iam_otp_challenges WHERE id = $1 FOR UPDATE;

-- name: GetOTPChallengeForUpdateByMagicToken :one
SELECT id, email_normalized, purpose, code_hmac, magic_token_sha256, attempts, max_attempts, expires_at, consumed_at, locale, created_at
FROM public.iam_otp_challenges
WHERE magic_token_sha256 IS NOT NULL
  AND magic_token_sha256 = $1
FOR UPDATE;

-- name: AttemptOrConsumeOTPChallenge :execrows
UPDATE public.iam_otp_challenges
SET attempts = attempts + CASE WHEN sqlc.arg(consume)::bool THEN 0 ELSE 1 END,
    consumed_at = CASE WHEN sqlc.arg(consume)::bool THEN sqlc.arg(at)::timestamptz ELSE consumed_at END
WHERE id = sqlc.arg(id) AND consumed_at IS NULL AND attempts < max_attempts
  AND expires_at > sqlc.arg(at)::timestamptz;

-- name: CreateSession :one
INSERT INTO public.iam_sessions (id, user_id, token_sha256, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at,
                          absolute_expires_at, aal, step_up_verified_at)
VALUES (sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(token_sha256), sqlc.arg(user_agent_summary), sqlc.arg(ip_masked),
        sqlc.arg(created_at), sqlc.arg(created_at), sqlc.arg(expires_at), sqlc.arg(absolute_expires_at),
        coalesce(nullif(sqlc.arg(aal)::text, ''), 'AAL1'), sqlc.narg(step_up_verified_at))
RETURNING id, user_id, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at, aal, step_up_verified_at, session_source;

-- name: ResolveSession :one
SELECT s.id, s.user_id, s.last_seen_at, s.expires_at, s.absolute_expires_at, s.revoked_at,
       u.status AS user_status
FROM public.iam_sessions AS s
JOIN public.iam_users AS u ON u.id = s.user_id
WHERE s.token_sha256 = $1
  AND s.session_source = 'browser';

-- name: ResolveSessionWithTenant :one
SELECT s.id, s.user_id, s.last_seen_at, s.expires_at, s.absolute_expires_at, s.revoked_at,
       u.status AS user_status,
       coalesce(t.status, '')::text AS tenant_status,
       t.suspended_at AS tenant_suspended_at,
       coalesce(m.role, '')::text AS tenant_role
FROM public.iam_sessions AS s
JOIN public.iam_users AS u ON u.id = s.user_id
LEFT JOIN public.iam_tenants AS t ON t.id = sqlc.arg(tenant_id)
LEFT JOIN public.iam_tenant_members AS m ON m.tenant_id = sqlc.arg(tenant_id) AND m.user_id = s.user_id
WHERE s.token_sha256 = sqlc.arg(token_sha256)
  AND s.session_source = 'browser';

-- name: ListSessionsFirst :many
SELECT id, user_id, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at, aal, step_up_verified_at, session_source
FROM public.iam_sessions
WHERE user_id = sqlc.arg(user_id)
  AND revoked_at IS NULL
  AND expires_at > sqlc.arg(at)::timestamptz
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListSessionsDescSeek :many
SELECT id, user_id, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at, aal, step_up_verified_at, session_source
FROM public.iam_sessions
WHERE user_id = sqlc.arg(user_id)
  AND revoked_at IS NULL
  AND expires_at > sqlc.arg(at)::timestamptz
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListSessionsAscSeek :many
SELECT id, user_id, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at, aal, step_up_verified_at, session_source
FROM public.iam_sessions
WHERE user_id = sqlc.arg(user_id)
  AND revoked_at IS NULL
  AND expires_at > sqlc.arg(at)::timestamptz
  AND (created_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListRecentCustomerSessionsForDeviceCheck :many
SELECT user_agent_summary, ip_masked
FROM public.iam_sessions
WHERE user_id = $1
ORDER BY created_at DESC, id DESC
LIMIT 20;

-- name: GetSessionByID :one
SELECT id, user_id, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at, aal, step_up_verified_at, session_source
FROM public.iam_sessions
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id);

-- name: RevokeSession :one
UPDATE public.iam_sessions SET revoked_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id) AND revoked_at IS NULL
RETURNING token_sha256;

-- name: RevokeOtherSessions :many
UPDATE public.iam_sessions SET revoked_at = sqlc.arg(at)::timestamptz
WHERE user_id = sqlc.arg(user_id) AND id <> sqlc.arg(keep_id)::uuid AND revoked_at IS NULL
RETURNING token_sha256;

-- name: TouchSession :execrows
UPDATE public.iam_sessions SET last_seen_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id) AND token_sha256 = sqlc.arg(token_sha256)
  AND session_source = 'browser'
  AND revoked_at IS NULL AND expires_at > sqlc.arg(at)::timestamptz
  AND last_seen_at < sqlc.arg(at)::timestamptz AND last_seen_at <= sqlc.arg(cutoff)::timestamptz;

-- name: RenewSession :one
UPDATE public.iam_sessions
SET expires_at = LEAST(sqlc.arg(target_expires_at)::timestamptz, absolute_expires_at),
    last_seen_at = GREATEST(last_seen_at, sqlc.arg(at)::timestamptz)
WHERE id = sqlc.arg(id)
  AND user_id = sqlc.arg(user_id)
  AND token_sha256 = sqlc.arg(token_sha256)
  AND session_source = 'browser'
  AND revoked_at IS NULL
  AND expires_at > sqlc.arg(at)::timestamptz
  AND expires_at <= sqlc.arg(renewal_cutoff)::timestamptz
  AND expires_at < LEAST(sqlc.arg(target_expires_at)::timestamptz, absolute_expires_at)
RETURNING expires_at;

-- name: InsertAuthSecurityEvent :exec
INSERT INTO public.iam_auth_security_events (id, occurred_at, actor_type, actor_id, impersonator_staff_id, context_tenant_id,
                                      action, target_type, target_id, outcome, ip_masked, user_agent_summary, reason,
                                      request_id, trace_id, metadata)
VALUES (sqlc.arg(id), sqlc.arg(occurred_at), sqlc.arg(actor_type), sqlc.narg(actor_id), sqlc.narg(impersonator_staff_id),
        sqlc.narg(context_tenant_id), sqlc.arg(action), sqlc.arg(target_type), sqlc.arg(target_id), sqlc.arg(outcome),
        sqlc.arg(ip_masked), sqlc.arg(user_agent_summary), sqlc.arg(reason),
        sqlc.arg(request_id), sqlc.arg(trace_id), coalesce(sqlc.narg(metadata)::jsonb, '{}'::jsonb));

-- name: LockAdmissionEmail :exec
SELECT pg_advisory_xact_lock(hashtextextended('iam.admission:' || sqlc.arg(email)::text, 0));
