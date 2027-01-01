-- Immutable issuer fields and the approval deadline come from the locked exchange.
-- name: InsertPortalApproval :one
INSERT INTO public.ws_workspace_portal_approvals (
    enrollment_id, tenant_id, initiator_browser_session_id, attempt_id, reserved_workspace_id,
    workspace_display_name, owner_scope, session_mode, expected_reuse_session_id,
    expected_old_workspace_id, expected_old_credential_id, expected_old_access_revision,
    expected_context_generation, code_challenge_sha256, poll_proof_sha256, verification_fingerprint,
    hostname, device_name, platform, arch, workdir, client_version, state, redeemed_at, approval_expires_at
)
SELECT e.id, e.tenant_id, e.initiator_browser_session_id, sqlc.arg(attempt_id)::uuid,
       sqlc.arg(reserved_workspace_id)::uuid, e.display_name, e.owner_scope, sqlc.arg(session_mode)::text,
       sqlc.narg(expected_reuse_session_id)::uuid, sqlc.narg(expected_old_workspace_id)::uuid,
       sqlc.narg(expected_old_credential_id)::uuid, sqlc.narg(expected_old_access_revision)::bigint,
       sqlc.narg(expected_context_generation)::bigint, sqlc.arg(code_challenge_sha256)::bytea,
       sqlc.arg(poll_proof_sha256)::bytea, sqlc.arg(verification_fingerprint)::text,
       sqlc.arg(hostname)::text, sqlc.arg(device_name)::text, sqlc.arg(platform)::text,
       sqlc.arg(arch)::text, sqlc.arg(workdir)::text, sqlc.arg(client_version)::text,
       'AWAITING_APPROVAL', e.portal_redeemed_at, e.portal_redeemed_at + interval '10 minutes'
FROM public.ws_workspace_enrollments AS e
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.id = sqlc.arg(enrollment_id)
  AND e.protocol_version = 'portal_v1' AND e.portal_redeemed_at IS NOT NULL AND e.redeemed_at IS NULL
RETURNING enrollment_id, reserved_workspace_id, owner_scope, session_mode, verification_fingerprint, approval_expires_at;

-- Only the issuing browser can see the device. Expiry is visible before the next cleanup pass.
-- name: GetPortalEnrollmentProjection :one
WITH snapshot AS (
    SELECT e.id AS enrollment_id, e.tenant_id, e.owner_scope, e.workspace_id, e.expires_at AS exchange_expires_at,
           e.display_name AS workspace_display_name, a.revision, a.attempt_id, a.reserved_workspace_id,
           a.session_mode, a.verification_fingerprint, a.expected_old_workspace_id, a.approval_expires_at,
           a.claim_expires_at, a.confirm_expires_at, a.hostname, a.device_name, a.platform, a.arch, a.workdir, a.client_version,
           CASE
               WHEN e.portal_canceled_at IS NOT NULL THEN 'CANCELED'
               WHEN a.state IS NULL AND e.portal_redeemed_at IS NULL AND e.expires_at > clock_timestamp() THEN 'ISSUED'
               WHEN a.state IS NULL THEN 'EXPIRED'
               WHEN a.state = 'AWAITING_APPROVAL' AND a.approval_expires_at <= clock_timestamp() THEN 'EXPIRED'
               WHEN a.state = 'APPROVED' AND a.claim_expires_at <= clock_timestamp() THEN 'EXPIRED'
               WHEN a.state = 'CLAIMED_BOUND' AND a.confirm_expires_at <= clock_timestamp() THEN 'CONFIRM_EXPIRED'
               ELSE a.state
           END::text AS live_state
    FROM public.ws_workspace_enrollments AS e
    LEFT JOIN public.ws_workspace_portal_approvals AS a ON a.tenant_id = e.tenant_id AND a.enrollment_id = e.id
    WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.id = sqlc.arg(enrollment_id) AND e.protocol_version = 'portal_v1'
      AND e.created_by_actor_id = sqlc.arg(created_by_actor_id)
      AND e.initiator_browser_session_id = sqlc.arg(initiator_browser_session_id)::uuid
)
SELECT enrollment_id, tenant_id, owner_scope, workspace_id, exchange_expires_at, workspace_display_name,
       COALESCE(revision, 0)::bigint AS revision, attempt_id, reserved_workspace_id, session_mode,
       verification_fingerprint, expected_old_workspace_id, approval_expires_at, claim_expires_at,
       confirm_expires_at, platform, arch, client_version, live_state AS state,
       CASE WHEN live_state IN ('AWAITING_APPROVAL', 'APPROVED', 'CLAIMED_BOUND') THEN COALESCE(hostname, '') ELSE '' END::text AS hostname,
       CASE WHEN live_state IN ('AWAITING_APPROVAL', 'APPROVED', 'CLAIMED_BOUND') THEN COALESCE(device_name, '') ELSE '' END::text AS device_name,
       CASE WHEN live_state IN ('AWAITING_APPROVAL', 'APPROVED', 'CLAIMED_BOUND') THEN COALESCE(workdir, '') ELSE '' END::text AS workdir
FROM snapshot;

-- Use the transaction-local poll digest scope for global discovery; never return device details.
-- name: GetPortalEnrollmentProgress :one
SELECT enrollment_id, tenant_id, reserved_workspace_id, owner_scope, session_mode,
       verification_fingerprint, approval_expires_at, claim_expires_at,
       CASE
           WHEN state = 'AWAITING_APPROVAL' AND approval_expires_at <= clock_timestamp() THEN 'EXPIRED'
           WHEN state = 'APPROVED' AND claim_expires_at <= clock_timestamp() THEN 'EXPIRED'
           WHEN state = 'CLAIMED_BOUND' AND confirm_expires_at <= clock_timestamp() THEN 'CONFIRM_EXPIRED'
           ELSE state
       END::text AS state
FROM public.ws_workspace_portal_approvals
WHERE attempt_id = sqlc.arg(attempt_id) AND poll_proof_sha256 = sqlc.arg(poll_proof_sha256);

-- Non-locking preflight before IAM acquires user and ordered session locks.
-- name: GetPortalClaimContext :one
SELECT e.created_by_actor_id, e.initiator_browser_session_id, e.environment, a.expected_reuse_session_id,
       a.session_mode, a.reserved_workspace_id, a.native_session_id, a.workspace_credential_id,
       a.state, a.completed_at, a.attempt_id, a.owner_scope, a.expected_context_generation,
       a.code_challenge_sha256, a.revision, a.decided_at, a.claim_expires_at
FROM public.ws_workspace_enrollments AS e
JOIN public.ws_workspace_portal_approvals AS a ON a.tenant_id = e.tenant_id AND a.enrollment_id = e.id
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.id = sqlc.arg(enrollment_id);

-- name: LockPortalApproval :one
SELECT enrollment_id, tenant_id, initiator_browser_session_id, attempt_id, reserved_workspace_id,
       workspace_display_name, owner_scope, session_mode, expected_reuse_session_id,
       expected_old_workspace_id, expected_old_credential_id, expected_old_access_revision,
       expected_context_generation, code_challenge_sha256, state, revision, approval_expires_at,
       decided_at, claim_expires_at, claimed_at, confirm_expires_at, completed_at, native_session_id, workspace_credential_id
FROM public.ws_workspace_portal_approvals
WHERE tenant_id = $1 AND enrollment_id = $2
FOR UPDATE;

-- name: DecidePortalApproval :execrows
WITH ts AS MATERIALIZED (SELECT clock_timestamp()::timestamptz AS at_time)
UPDATE public.ws_workspace_portal_approvals AS a
SET state = CASE WHEN sqlc.arg(approve)::boolean THEN 'APPROVED' ELSE 'DENIED' END,
    revision = a.revision + 1, decided_at = ts.at_time,
    claim_expires_at = CASE WHEN sqlc.arg(approve)::boolean THEN ts.at_time + interval '2 minutes' END,
    hostname = CASE WHEN sqlc.arg(approve)::boolean THEN a.hostname END,
    device_name = CASE WHEN sqlc.arg(approve)::boolean THEN a.device_name END,
    workdir = CASE WHEN sqlc.arg(approve)::boolean THEN a.workdir END
FROM ts
WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.enrollment_id = sqlc.arg(enrollment_id)
  AND a.attempt_id = sqlc.arg(attempt_id) AND a.reserved_workspace_id = sqlc.arg(reserved_workspace_id)
  AND a.owner_scope = sqlc.arg(owner_scope) AND a.revision = sqlc.arg(revision)
  AND a.initiator_browser_session_id = sqlc.arg(initiator_browser_session_id)
  AND a.state = 'AWAITING_APPROVAL' AND a.approval_expires_at > ts.at_time;

-- name: CancelPortalApproval :execrows
UPDATE public.ws_workspace_portal_approvals
SET state = 'CANCELED', revision = revision + 1, hostname = NULL, device_name = NULL, workdir = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND enrollment_id = sqlc.arg(enrollment_id)
  AND initiator_browser_session_id = sqlc.arg(initiator_browser_session_id)
  AND ((state = 'AWAITING_APPROVAL' AND approval_expires_at > clock_timestamp())
    OR (state = 'APPROVED' AND claim_expires_at > clock_timestamp()));

-- name: CancelPortalApprovalByProof :execrows
UPDATE public.ws_workspace_portal_approvals
SET state = 'CANCELED', revision = revision + 1, hostname = NULL, device_name = NULL, workdir = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND attempt_id = sqlc.arg(attempt_id)
  AND poll_proof_sha256 = sqlc.arg(poll_proof_sha256)
  AND state = 'AWAITING_APPROVAL' AND approval_expires_at > clock_timestamp();

-- name: MarkPortalApprovalClaimed :one
UPDATE public.ws_workspace_portal_approvals AS a
SET state = 'CLAIMED_BOUND', revision = a.revision + 1, claimed_at = e.redeemed_at,
    confirm_expires_at = e.redeemed_at + interval '5 minutes',
    native_session_id = sqlc.arg(native_session_id)::uuid, workspace_credential_id = sqlc.arg(workspace_credential_id)::uuid
FROM public.ws_workspace_enrollments AS e
WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.enrollment_id = sqlc.arg(enrollment_id)
  AND a.attempt_id = sqlc.arg(attempt_id) AND a.state = 'APPROVED'
  AND e.tenant_id = a.tenant_id AND e.id = a.enrollment_id AND e.workspace_id = a.reserved_workspace_id
  AND e.redeemed_at < a.claim_expires_at AND a.claim_expires_at > clock_timestamp()
RETURNING a.claimed_at, a.confirm_expires_at;

-- name: CompletePortalApproval :one
WITH ts AS MATERIALIZED (SELECT clock_timestamp()::timestamptz AS at_time)
UPDATE public.ws_workspace_portal_approvals AS a
SET state = 'COMPLETE', revision = a.revision + 1, completed_at = ts.at_time,
    hostname = NULL, device_name = NULL, workdir = NULL
FROM ts
WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.enrollment_id = sqlc.arg(enrollment_id)
  AND a.native_session_id = sqlc.arg(native_session_id)::uuid AND a.reserved_workspace_id = sqlc.arg(workspace_id)
  AND a.workspace_credential_id = sqlc.arg(workspace_credential_id)::uuid
  AND a.state = 'CLAIMED_BOUND' AND a.confirm_expires_at > ts.at_time
RETURNING a.completed_at;

-- IAM initiates cleanup on self-revocation or after checking the confirmation deadline.
-- name: ExpireNewSessionPortalApproval :execrows
UPDATE public.ws_workspace_portal_approvals
SET state = 'CONFIRM_EXPIRED', revision = revision + 1, hostname = NULL, device_name = NULL, workdir = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND enrollment_id = sqlc.arg(enrollment_id)
  AND native_session_id = sqlc.arg(native_session_id)::uuid AND reserved_workspace_id = sqlc.arg(workspace_id)
  AND workspace_credential_id = sqlc.arg(workspace_credential_id)::uuid
  AND session_mode = 'new_session' AND state = 'CLAIMED_BOUND';

-- Global read-only scheduling; each branch has an independent ordered bound.
-- name: ListExpiredPortalApprovals :many
SELECT tenant_id, enrollment_id FROM (
    (SELECT tenant_id, enrollment_id, approval_expires_at AS deadline
     FROM public.ws_workspace_portal_approvals
     WHERE state = 'AWAITING_APPROVAL' AND approval_expires_at <= (SELECT clock_timestamp())
     ORDER BY approval_expires_at LIMIT 50)
    UNION ALL
    (SELECT tenant_id, enrollment_id, claim_expires_at AS deadline
     FROM public.ws_workspace_portal_approvals
     WHERE state = 'APPROVED' AND claim_expires_at <= (SELECT clock_timestamp())
     ORDER BY claim_expires_at LIMIT 50)
    UNION ALL
    (SELECT tenant_id, enrollment_id, confirm_expires_at AS deadline
     FROM public.ws_workspace_portal_approvals
     WHERE state = 'CLAIMED_BOUND' AND session_mode = 'reuse_session' AND confirm_expires_at <= (SELECT clock_timestamp())
     ORDER BY confirm_expires_at LIMIT 50)
) AS due
ORDER BY deadline, enrollment_id LIMIT 50;

-- name: ExpirePortalApproval :execrows
WITH locked AS MATERIALIZED (
    SELECT candidate.tenant_id, candidate.enrollment_id FROM public.ws_workspace_portal_approvals AS candidate
    WHERE candidate.tenant_id = sqlc.arg(tenant_id) AND candidate.enrollment_id = sqlc.arg(enrollment_id)
    FOR UPDATE SKIP LOCKED
)
UPDATE public.ws_workspace_portal_approvals AS a
SET state = CASE WHEN a.state = 'CLAIMED_BOUND' THEN 'CONFIRM_EXPIRED' ELSE 'EXPIRED' END,
    revision = a.revision + 1, hostname = NULL, device_name = NULL, workdir = NULL
FROM locked
WHERE a.tenant_id = locked.tenant_id AND a.enrollment_id = locked.enrollment_id
  AND ((a.state = 'AWAITING_APPROVAL' AND a.approval_expires_at <= clock_timestamp())
    OR (a.state = 'APPROVED' AND a.claim_expires_at <= clock_timestamp())
    OR (a.state = 'CLAIMED_BOUND' AND a.session_mode = 'reuse_session' AND a.confirm_expires_at <= clock_timestamp()));
