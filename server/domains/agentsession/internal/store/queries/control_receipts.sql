-- name: GetControlReceipt :one
SELECT intent_digest, revert_clock, turn_clock, kind, result
FROM public.agent_session_control_receipts
WHERE tenant_id = $1 AND agent_session_id = $2 AND command_id = $3;

-- name: InsertControlReceipt :execrows
INSERT INTO public.agent_session_control_receipts
    (tenant_id, agent_session_id, command_id, intent_digest, revert_clock, turn_clock, kind, result)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (tenant_id, agent_session_id, command_id) DO NOTHING;

-- name: DecideControl :execrows
UPDATE public.agent_session_control_receipts
SET result = sqlc.arg(result)
WHERE tenant_id = sqlc.arg(tenant_id) AND agent_session_id = sqlc.arg(agent_session_id)
    AND command_id = sqlc.arg(command_id) AND revert_clock = sqlc.arg(revert_clock)
    AND kind = sqlc.arg(kind) AND result->>'status' = sqlc.arg(prior_status)::text;
