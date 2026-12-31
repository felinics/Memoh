-- name: LockCustomer :one
SELECT id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa FROM public.iam_users WHERE id = $1 FOR UPDATE;

-- name: LockCustomerForShare :one
SELECT id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa FROM public.iam_users WHERE id = $1 FOR SHARE;

-- name: LockCustomerSession :one
SELECT id, user_id, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at, aal, step_up_verified_at, session_source
FROM public.iam_sessions WHERE id = $1 FOR UPDATE;

-- name: VerifySessionStepUp :exec
UPDATE public.iam_sessions SET aal = $2, step_up_verified_at = $3 WHERE id = $1;

-- name: ClearOtherSessionsStepUp :exec
UPDATE public.iam_sessions
SET step_up_verified_at = NULL
WHERE user_id = sqlc.arg(user_id)::uuid
  AND id <> sqlc.arg(keep_id)::uuid
  AND revoked_at IS NULL
  AND step_up_verified_at IS NOT NULL;

-- name: ListPasskeys :many
SELECT id, user_id, credential_id, public_key, attestation_type, aaguid, sign_count, transports, backup_eligible, backup_state, nickname, created_at, last_used_at
FROM public.iam_passkey_credentials
WHERE user_id = $1
ORDER BY created_at DESC, id DESC
LIMIT 32;

-- name: InsertPasskey :one
INSERT INTO public.iam_passkey_credentials (id, user_id, credential_id, public_key, attestation_type,
    aaguid, sign_count, transports, backup_eligible, backup_state, nickname, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING *;

-- name: FindPasskeyOwner :one
SELECT user_id FROM public.iam_passkey_credentials WHERE credential_id = $1;

-- name: UsePasskey :exec
UPDATE public.iam_passkey_credentials SET sign_count = $2, backup_state = $3, last_used_at = $4 WHERE id = $1;

-- name: RenamePasskey :one
UPDATE public.iam_passkey_credentials SET nickname = $3 WHERE user_id = $1 AND id = $2 RETURNING *;

-- name: DeletePasskey :execrows
DELETE FROM public.iam_passkey_credentials WHERE user_id = $1 AND id = $2;

-- name: DeleteAllPasskeys :execrows
DELETE FROM public.iam_passkey_credentials WHERE user_id = $1;

-- name: HasOAuthIdentity :one
SELECT EXISTS (SELECT 1 FROM public.iam_oauth_identities WHERE user_id = $1);

-- name: GetMFAStatus :one
SELECT EXISTS (SELECT 1 FROM public.iam_totp_factors AS t WHERE t.user_id = u.id AND t.verified_at IS NOT NULL) AS totp_enabled,
    (SELECT count(*)::int FROM public.iam_passkey_credentials AS p WHERE p.user_id = u.id) AS passkey_count,
    (SELECT count(*)::int FROM public.iam_recovery_codes AS r WHERE r.user_id = u.id AND r.used_at IS NULL) AS recovery_codes_remaining,
    EXISTS (SELECT 1 FROM public.iam_user_passwords AS pw WHERE pw.user_id = u.id) AS has_password,
    u.require_login_mfa
FROM public.iam_users AS u
WHERE u.id = sqlc.arg(user_id);

-- name: SetUserRequireLoginMFA :exec
UPDATE public.iam_users
SET require_login_mfa = sqlc.arg(require_login_mfa)::bool,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE id = sqlc.arg(user_id)::uuid;

-- name: GetTOTPFactor :one
SELECT user_id, secret_ciphertext, verified_at, last_used_step, created_at, updated_at FROM public.iam_totp_factors WHERE user_id = $1;

-- name: UpsertPendingTOTP :execrows
INSERT INTO public.iam_totp_factors (user_id, secret_ciphertext, created_at, updated_at)
VALUES ($1, $2, $3, $3)
ON CONFLICT (user_id) DO UPDATE SET secret_ciphertext = EXCLUDED.secret_ciphertext,
    updated_at = EXCLUDED.updated_at, last_used_step = 0
WHERE public.iam_totp_factors.verified_at IS NULL;

-- name: RecordTOTPStep :exec
UPDATE public.iam_totp_factors SET verified_at = coalesce(verified_at, sqlc.arg(at)::timestamptz),
    updated_at = sqlc.arg(at)::timestamptz, last_used_step = sqlc.arg(step) WHERE user_id = sqlc.arg(user_id);

-- name: DeleteTOTP :execrows
DELETE FROM public.iam_totp_factors WHERE user_id = $1;

-- name: ListUnusedRecoveryCodes :many
SELECT id, code_hmac FROM public.iam_recovery_codes WHERE user_id = $1 AND used_at IS NULL LIMIT 32;

-- name: DeleteRecoveryCodes :exec
DELETE FROM public.iam_recovery_codes WHERE user_id = $1 AND (NOT sqlc.arg(unused_only)::bool OR used_at IS NULL);

-- name: DeleteAllRecoveryCodes :one
WITH deleted AS (
    DELETE FROM public.iam_recovery_codes
    WHERE user_id = $1
    RETURNING used_at
)
SELECT count(*) FILTER (WHERE used_at IS NULL)::int AS unused_revoked
FROM deleted;

-- name: InsertRecoveryCode :exec
INSERT INTO public.iam_recovery_codes (id, user_id, code_hmac, created_at) VALUES ($1, $2, $3, $4);

-- name: UseRecoveryCode :exec
UPDATE public.iam_recovery_codes SET used_at = $2 WHERE id = $1 AND used_at IS NULL;

-- name: LockStepUpOTP :one
SELECT id, email_normalized, purpose, code_hmac, magic_token_sha256, attempts, max_attempts, expires_at, consumed_at, locale, created_at FROM public.iam_otp_challenges WHERE id = $1 AND purpose = 'STEP_UP' FOR UPDATE;

-- name: GetUserPasswordHash :one
SELECT user_id, password_hash, updated_at
FROM public.iam_user_passwords
WHERE user_id = sqlc.arg(user_id)::uuid;

-- name: HasUserPassword :one
SELECT EXISTS (
    SELECT 1
    FROM public.iam_user_passwords
    WHERE user_id = sqlc.arg(user_id)::uuid
);

-- name: UpsertUserPassword :exec
INSERT INTO public.iam_user_passwords (user_id, password_hash, updated_at)
VALUES (sqlc.arg(user_id)::uuid, sqlc.arg(password_hash)::text, sqlc.arg(updated_at)::timestamptz)
ON CONFLICT (user_id) DO UPDATE
SET password_hash = EXCLUDED.password_hash,
    updated_at = EXCLUDED.updated_at;

-- name: DeleteUserPassword :exec
DELETE FROM public.iam_user_passwords
WHERE user_id = sqlc.arg(user_id)::uuid;
