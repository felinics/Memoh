-- name: LockOAuthSubject :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(identity)::text, 2602));

-- name: FindOAuthIdentity :one
SELECT id, user_id, provider, provider_subject, provider_email, email_verified, created_at, last_used_at FROM public.iam_oauth_identities WHERE provider = $1 AND provider_subject = $2;

-- name: CreateOAuthIdentity :exec
INSERT INTO public.iam_oauth_identities (id, user_id, provider, provider_subject, provider_email, email_verified)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListOAuthIdentities :many
SELECT id, user_id, provider, provider_subject, provider_email, email_verified, created_at, last_used_at
FROM public.iam_oauth_identities
WHERE user_id = $1
ORDER BY created_at ASC, id ASC
LIMIT 50;

-- name: RecordOAuthUse :execrows
UPDATE public.iam_oauth_identities
SET last_used_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id);

-- name: DeleteOAuthIdentities :many
DELETE FROM public.iam_oauth_identities WHERE user_id = $1 AND provider = $2 RETURNING id;

-- name: CreateDeviceAuthorization :exec
INSERT INTO public.iam_device_authorizations (id, device_code_sha256, user_code_normalized, client_name, requested_scopes,
    scoped_tenant_id, status, poll_interval_seconds, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, 'PENDING', $7, $8);

-- name: GetPendingDeviceAuthorization :one
SELECT id, device_code_sha256, user_code_normalized, client_name, requested_scopes, scoped_tenant_id, status, approved_by_user_id, poll_interval_seconds, last_polled_at, approved_at, consumed_at, expires_at, created_at FROM public.iam_device_authorizations
WHERE user_code_normalized = sqlc.arg(user_code_normalized)
  AND status = 'PENDING'
  AND expires_at > sqlc.arg(now)::timestamptz;

-- name: LockPendingDeviceAuthorization :one
SELECT id, device_code_sha256, user_code_normalized, client_name, requested_scopes, scoped_tenant_id, status, approved_by_user_id, poll_interval_seconds, last_polled_at, approved_at, consumed_at, expires_at, created_at FROM public.iam_device_authorizations
WHERE user_code_normalized = sqlc.arg(user_code_normalized)
  AND status = 'PENDING'
  AND expires_at > sqlc.arg(now)::timestamptz
FOR UPDATE;

-- name: GetDeviceAuthorizationByHash :one
SELECT id, device_code_sha256, user_code_normalized, client_name, requested_scopes, scoped_tenant_id, status, approved_by_user_id, poll_interval_seconds, last_polled_at, approved_at, consumed_at, expires_at, created_at FROM public.iam_device_authorizations WHERE device_code_sha256 = $1;

-- name: LockDeviceAuthorizationByHash :one
SELECT id, device_code_sha256, user_code_normalized, client_name, requested_scopes, scoped_tenant_id, status, approved_by_user_id, poll_interval_seconds, last_polled_at, approved_at, consumed_at, expires_at, created_at FROM public.iam_device_authorizations WHERE device_code_sha256 = $1 FOR UPDATE;

-- name: ApproveDeviceAuthorization :exec
UPDATE public.iam_device_authorizations
SET status = 'APPROVED',
    approved_by_user_id = sqlc.narg(approved_by_user_id),
    scoped_tenant_id = sqlc.narg(scoped_tenant_id),
    approved_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id);

-- name: DenyDeviceAuthorization :exec
UPDATE public.iam_device_authorizations SET status = 'DENIED' WHERE id = $1;

-- name: CancelApprovedDeviceAuthorizationsByApprover :execrows
UPDATE public.iam_device_authorizations
SET status = 'DENIED'
WHERE approved_by_user_id = sqlc.arg(approved_by_user_id)
  AND status = 'APPROVED';

-- name: RecordDevicePoll :exec
UPDATE public.iam_device_authorizations
SET last_polled_at = sqlc.arg(last_polled_at),
    poll_interval_seconds = poll_interval_seconds + sqlc.arg(interval_delta)::int
WHERE id = sqlc.arg(id);

-- name: ConsumeDeviceAuthorization :exec
UPDATE public.iam_device_authorizations SET status = 'CONSUMED', consumed_at = $2 WHERE id = $1;

-- name: PurgeExpiredOTPChallenges :execrows
DELETE FROM public.iam_otp_challenges
WHERE id IN (
    SELECT id FROM public.iam_otp_challenges
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: PurgeExpiredDeviceAuthorizations :execrows
DELETE FROM public.iam_device_authorizations
WHERE id IN (
    SELECT id FROM public.iam_device_authorizations
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: PurgeExpiredEmailChanges :execrows
DELETE FROM public.iam_email_change_requests
WHERE id IN (
    SELECT id FROM public.iam_email_change_requests
    WHERE expires_at <= sqlc.arg(before)::timestamptz AND status <> 'COMPLETED'
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: PurgeExpiredCustomerSessions :execrows
DELETE FROM public.iam_sessions
WHERE id IN (
    SELECT id FROM public.iam_sessions
    WHERE expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: ExpirePastDueInvitations :execrows
UPDATE public.iam_tenant_invitations
SET status = 'EXPIRED',
    updated_at = sqlc.arg(before)::timestamptz
WHERE id IN (
    SELECT id FROM public.iam_tenant_invitations
    WHERE status = 'PENDING' AND expires_at <= sqlc.arg(before)::timestamptz
    LIMIT sqlc.arg(batch_limit)::int
);
