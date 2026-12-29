-- name: GetTurnOwner :one
SELECT actor_id, conversation_id, lease_token_hash
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND turn_open
  AND turn_clock = sqlc.arg(turn_clock)
  AND revert_clock = sqlc.arg(revert_clock)
  AND commit_seq = sqlc.arg(commit_seq)
  AND actor_id IS NOT NULL
  AND conversation_id IS NOT NULL;

-- name: BindDispatch :execrows
-- Only the first binding under the session lock grants a send. The pending
-- snapshot excludes a second bound call, so any old receipt is obsolete.
UPDATE public.agent_sessions
SET pending_dispatch_source = sqlc.arg(dispatch_source)::text
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND turn_open
  AND lease_token_hash = sqlc.arg(lease_token_hash);

-- name: ClaimDispatch :execrows
-- Competing holders recheck the receipt after waiting for the row lock.
-- Leave commit_seq unchanged so delivery can verify the original revision.
UPDATE public.agent_sessions
SET pending_dispatch_source = NULL
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND turn_open
  AND turn_clock = sqlc.arg(turn_clock)
  AND revert_clock = sqlc.arg(revert_clock)
  AND commit_seq = sqlc.arg(commit_seq)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id = sqlc.arg(conversation_id)::uuid
  AND lease_token_hash = sqlc.arg(lease_token_hash)
  AND pending_dispatch_source = sqlc.arg(dispatch_source)::text;
