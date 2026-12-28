package public

import (
	"time"
	"uuid"
)

const (
	// EventSource is the CloudEvents source for workspace domain events.
	EventSource = "memoh.workspace"
	// EventProcessResultAvailableV1 is emitted once when an outcome is stored.
	EventProcessResultAvailableV1 = "workspace.process_result_available.v1"
)

// EventAccessRevokedV1 notifies observers that a workspace credential was
// revoked. It contains no claim about the outcome of any execution.
const EventAccessRevokedV1 = "workspace.access_revoked.v1"

// ProcessResultAvailableV1 wakes observers of the original execution. It
// confers no authority, proves no external effects and contains no output.
// Recheck the result in the authorized workspace after registering a wait.
type ProcessResultAvailableV1 struct {
	// TenantID scopes the wakeup.
	TenantID uuid.UUID `json:"tenant_id"`
	// WorkspaceID identifies the environment to reopen.
	WorkspaceID uuid.UUID `json:"workspace_id"`
	// ExecutionID identifies the attempt to inspect with current permissions.
	ExecutionID string `json:"execution_id"`
}

// AccessRevokedV1 is a hint to recheck access to existing executions.
type AccessRevokedV1 struct {
	// TenantID scopes the notification to the owning tenant.
	TenantID uuid.UUID `json:"tenant_id"`
	// WorkspaceID identifies the affected workspace.
	WorkspaceID uuid.UUID `json:"workspace_id"`
	// RevokedAt is the access change time, never a process finish time.
	RevokedAt time.Time `json:"revoked_at"`
}
