-- name: EnsureWorkspaceRuntime :exec
INSERT INTO public.ws_workspace_runtime (tenant_id, workspace_id)
VALUES ($1, $2)
ON CONFLICT (tenant_id, workspace_id) DO NOTHING;

-- name: LockWorkspaceRuntime :one
SELECT tenant_id, workspace_id, current_instance_id, epoch_counter, connection_generation
FROM public.ws_workspace_runtime
WHERE tenant_id = $1 AND workspace_id = $2
FOR UPDATE;

-- name: GetDaemonBootSequence :one
SELECT boot_sequence
FROM public.ws_daemon_instances
WHERE tenant_id = $1 AND workspace_id = $2 AND instance_id = $3;

-- name: NextDaemonBootSequence :one
SELECT (COALESCE(MAX(boot_sequence), 0) + 1)::BIGINT AS boot_sequence
FROM public.ws_daemon_instances
WHERE tenant_id = $1 AND workspace_id = $2;

-- name: InsertDaemonInstance :exec
INSERT INTO public.ws_daemon_instances (tenant_id, workspace_id, instance_id, boot_sequence, created_at)
VALUES ($1, $2, $3, $4, $5);

-- name: AdoptDaemonInstance :one
UPDATE public.ws_workspace_runtime
SET current_instance_id = $3,
    epoch_counter = epoch_counter + 1
WHERE tenant_id = $1 AND workspace_id = $2
RETURNING epoch_counter;

-- name: ShareLockCurrentInstance :one
-- Read the instance itself in a later statement. A join would still see the instances from before the wait for this lock.
SELECT current_instance_id
FROM public.ws_workspace_runtime
WHERE tenant_id = $1 AND workspace_id = $2
FOR SHARE;

-- name: GetInstallationID :one
SELECT installation_id
FROM public.ws_installation;

-- name: AdvanceConnectionGeneration :execrows
UPDATE public.ws_workspace_runtime
SET connection_generation = @generation
WHERE tenant_id = @tenant_id AND workspace_id = @workspace_id AND connection_generation < @generation;
