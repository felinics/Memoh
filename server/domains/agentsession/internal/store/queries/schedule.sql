-- name: LockScheduleTarget :one
SELECT revert_clock, archived_at, session_type FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(agent_session_id)
  AND actor_id = sqlc.arg(owner_id)::uuid AND conversation_id = sqlc.arg(conversation)::uuid
FOR UPDATE;

-- name: HasSessionSchedules :one
SELECT EXISTS (
    SELECT 1
    FROM public.agent_session_schedules
    WHERE tenant_id = sqlc.arg(tenant_id)
      AND agent_session_id = sqlc.arg(agent_session_id)
)::bool;

-- name: GetScheduleReceipt :one
SELECT intent_digest, result FROM public.agent_session_schedule_receipts
WHERE tenant_id = $1 AND agent_session_id = $2 AND request_id = $3;

-- name: RecordScheduleReceipt :exec
INSERT INTO public.agent_session_schedule_receipts (tenant_id, agent_session_id, request_id, intent_digest, result)
VALUES ($1, $2, $3, $4, $5);

-- name: InsertSchedule :exec
INSERT INTO public.agent_session_schedules (id, tenant_id, agent_session_id, description, message)
VALUES ($1, $2, $3, $4, $5);

-- name: ChangeScheduleContent :one
UPDATE public.agent_session_schedules
SET description = COALESCE(sqlc.narg(description)::text, description),
    message = COALESCE(sqlc.narg(message)::text, message)
WHERE tenant_id = $1 AND agent_session_id = $2 AND id = $3
RETURNING description, message;

-- name: DeleteSchedule :one
DELETE FROM public.agent_session_schedules
WHERE tenant_id = $1 AND agent_session_id = $2 AND id = $3
RETURNING description, message;

-- name: ScheduleContent :one
SELECT description, message FROM public.agent_session_schedules
WHERE tenant_id = $1 AND agent_session_id = $2 AND id = $3;

-- name: ListScheduleContent :many
SELECT s.id, s.description, s.message
FROM public.agent_session_schedules s
JOIN public.agent_sessions a ON a.tenant_id = s.tenant_id AND a.id = s.agent_session_id
WHERE s.tenant_id = $1 AND s.agent_session_id = $2 AND s.id = ANY(sqlc.arg(ids)::uuid[])
  AND a.actor_id = sqlc.arg(owner_id)::uuid AND a.conversation_id = sqlc.arg(conversation)::uuid
LIMIT cardinality(sqlc.arg(ids)::uuid[]);

-- name: ScheduleTargets :many
SELECT id, actor_id, conversation_id FROM public.agent_sessions
WHERE tenant_id = $1 AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListOwnedScheduleContent :many
SELECT s.agent_session_id, s.id, a.conversation_id, s.description, s.message
FROM public.agent_session_schedules s
JOIN public.agent_sessions a ON a.tenant_id = s.tenant_id AND a.id = s.agent_session_id
WHERE s.tenant_id = $1 AND a.actor_id = sqlc.arg(owner_id)::uuid AND a.conversation_id IS NOT NULL
  AND s.id = ANY(sqlc.arg(ids)::uuid[])
LIMIT cardinality(sqlc.arg(ids)::uuid[]);

-- name: RecordScheduleDelivery :exec
INSERT INTO public.agent_session_schedule_deliveries
    (tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: PendingScheduleDeliveriesFirst :many
SELECT tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message
FROM public.agent_session_schedule_deliveries
WHERE tenant_id = $1
ORDER BY agent_session_id, schedule_id, fire_seq LIMIT sqlc.arg(page_limit);

-- name: PendingScheduleDeliveriesSeek :many
SELECT tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message
FROM public.agent_session_schedule_deliveries
WHERE tenant_id = $1
  AND (agent_session_id, schedule_id, fire_seq) >
      (sqlc.arg(agent_session_id)::uuid, sqlc.arg(schedule_id)::uuid, sqlc.arg(fire_seq)::bigint)
ORDER BY agent_session_id, schedule_id, fire_seq LIMIT sqlc.arg(page_limit);

-- name: GetScheduleDelivery :one
SELECT tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message
FROM public.agent_session_schedule_deliveries
WHERE tenant_id = $1 AND agent_session_id = $2 AND schedule_id = $3 AND fire_seq = $4;

-- name: DeleteScheduleDelivery :exec
DELETE FROM public.agent_session_schedule_deliveries
WHERE tenant_id = $1 AND agent_session_id = $2 AND schedule_id = $3 AND fire_seq = $4;

-- name: ScanPendingScheduleDeliveriesFirst :many
SELECT tenant_id, agent_session_id, schedule_id, fire_seq, due_at
FROM public.agent_session_schedule_deliveries
ORDER BY tenant_id, agent_session_id, schedule_id, fire_seq
LIMIT sqlc.arg(page_limit);

-- name: ScanPendingScheduleDeliveriesSeek :many
SELECT tenant_id, agent_session_id, schedule_id, fire_seq, due_at
FROM public.agent_session_schedule_deliveries
WHERE (tenant_id, agent_session_id, schedule_id, fire_seq) >
      (sqlc.arg(tenant_id)::uuid, sqlc.arg(agent_session_id)::uuid, sqlc.arg(schedule_id)::uuid, sqlc.arg(fire_seq)::bigint)
ORDER BY tenant_id, agent_session_id, schedule_id, fire_seq
LIMIT sqlc.arg(page_limit);
