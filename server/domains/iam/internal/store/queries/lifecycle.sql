-- name: InsertEmailChange :exec
INSERT INTO public.iam_email_change_requests (id, user_id, old_email_normalized, new_email_normalized,
    requires_old_email_confirm, old_email_code_hmac, new_email_code_hmac, cancel_token_sha256, status, expires_at, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'PENDING', $9, $10);

-- name: CancelPendingEmailChanges :exec
UPDATE public.iam_email_change_requests SET status = 'CANCELED' WHERE user_id = $1 AND status = 'PENDING';

-- name: AbortPendingEmailChanges :many
UPDATE public.iam_email_change_requests
SET status = 'CANCELED'
WHERE user_id = $1 AND status = 'PENDING'
RETURNING id;

-- name: GetPendingEmailChangeByUser :one
SELECT id, user_id, old_email_normalized, new_email_normalized, requires_old_email_confirm,
       old_email_confirmed_at, new_email_confirmed_at, status, expires_at, created_at
FROM public.iam_email_change_requests
WHERE user_id = $1 AND status = 'PENDING' AND expires_at > $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: LockEmailChange :one
SELECT id, user_id, old_email_normalized, new_email_normalized, requires_old_email_confirm, old_email_code_hmac, old_email_confirmed_at, new_email_code_hmac, new_email_confirmed_at, cancel_token_sha256, attempts, max_attempts, status, expires_at, created_at, completed_at FROM public.iam_email_change_requests WHERE id = $1 AND user_id = $2 FOR UPDATE;

-- name: FindEmailChangeByCancelDigest :one
SELECT id, user_id FROM public.iam_email_change_requests WHERE cancel_token_sha256 = $1 AND status = 'PENDING';

-- name: IncrementEmailChangeAttempts :exec
UPDATE public.iam_email_change_requests SET attempts = attempts + 1 WHERE id = $1;

-- name: CompleteEmailChange :exec
UPDATE public.iam_email_change_requests SET status = 'COMPLETED', completed_at = sqlc.arg(completed_at),
    new_email_confirmed_at = sqlc.arg(completed_at),
    old_email_confirmed_at = CASE WHEN requires_old_email_confirm THEN sqlc.arg(completed_at)::timestamptz ELSE NULL END
WHERE id = $1;

-- name: CancelEmailChange :exec
UPDATE public.iam_email_change_requests SET status = 'CANCELED' WHERE id = $1;

-- name: UpdateCustomerEmail :exec
UPDATE public.iam_users SET email = $1, email_normalized = $2, updated_at = $3 WHERE id = $4;

-- name: BumpUserCredentialsRevokedAt :exec
UPDATE public.iam_users
SET credentials_revoked_at = GREATEST(COALESCE(credentials_revoked_at, '-infinity'::timestamptz), sqlc.arg(at)::timestamptz),
    updated_at = GREATEST(updated_at, sqlc.arg(at)::timestamptz)
WHERE id = sqlc.arg(id);

-- name: LockSessionDigest :one
SELECT token_sha256 FROM public.iam_sessions WHERE id = $1 FOR UPDATE;

-- name: RotateSessionDigest :exec
UPDATE public.iam_sessions SET token_sha256 = $2 WHERE id = $1;

-- name: RevokeAllCustomerSessions :many
UPDATE public.iam_sessions SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL RETURNING token_sha256;

-- name: ExpireEmailOTPChallenges :exec
UPDATE public.iam_otp_challenges SET expires_at = sqlc.arg(expired_at)
WHERE email_normalized = $1 AND consumed_at IS NULL AND expires_at > sqlc.arg(expired_at);

-- name: RevokeTeamKeysForDeletion :many
UPDATE public.iam_team_api_keys SET revoked_at = $2 WHERE team_id = $1 AND revoked_at IS NULL RETURNING token_sha256;

-- name: RevokeTeamInvitationsForDeletion :exec
UPDATE public.iam_team_invitations SET status = 'REVOKED', updated_at = now() WHERE team_id = $1 AND status = 'PENDING';

-- name: EraseCustomerDeviceAuthorizations :exec
DELETE FROM public.iam_device_authorizations WHERE approved_by_user_id = $1;

-- name: EraseCustomerPasskeys :exec
DELETE FROM public.iam_passkey_credentials WHERE user_id = $1;

-- name: EraseCustomerTOTP :exec
DELETE FROM public.iam_totp_factors WHERE user_id = $1;

-- name: EraseCustomerRecoveryCodes :exec
DELETE FROM public.iam_recovery_codes WHERE user_id = $1;

-- name: EraseCustomerOAuthIdentities :exec
DELETE FROM public.iam_oauth_identities WHERE user_id = $1;

-- name: EraseCustomerPATs :many
DELETE FROM public.iam_personal_access_tokens WHERE user_id = $1 RETURNING token_sha256;

-- name: EraseCustomerSessions :many
DELETE FROM public.iam_sessions WHERE user_id = $1 RETURNING token_sha256;

-- name: EraseCustomerEmailChanges :exec
DELETE FROM public.iam_email_change_requests WHERE user_id = $1 OR old_email_normalized = $2 OR new_email_normalized = $2;

-- name: EraseEmailOTPChallenges :exec
DELETE FROM public.iam_otp_challenges WHERE email_normalized = $1;

-- name: SetErasureEmail :exec
SELECT set_config('app.iam_erasure_email', $1::text, true);

-- name: EraseEmailInvitations :exec
DELETE FROM public.iam_team_invitations WHERE email_normalized = $1;

-- name: TombstoneCustomer :exec
UPDATE public.iam_users
SET email = $1,
    email_normalized = $2,
    display_name = 'Deleted User',
    status = 'DELETED_TOMBSTONE',
    last_team_id = NULL,
    credentials_revoked_at = GREATEST(COALESCE(credentials_revoked_at, '-infinity'::timestamptz), $3),
    updated_at = $3
WHERE id = $4;
