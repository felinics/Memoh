package public

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/executionid"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type workspacePrefix struct{}

// WorkspaceID is a typed ID serialized as "wks_<base32>".
type WorkspaceID = typeid.ID[workspacePrefix]

// ExecutionID identifies one attempt. Never reuse it for another start.
// It grants no access to the process and is not an idempotency key.
type ExecutionID = executionid.ID

func (workspacePrefix) Prefix() string { return "wks" }

// NewWorkspaceID generates a Workspace ID.
func NewWorkspaceID() WorkspaceID { return typeid.NewV7[workspacePrefix]() }

// ParseWorkspaceID parses a Workspace ID.
func ParseWorkspaceID(s string) (WorkspaceID, error) { return typeid.ParseStrict[workspacePrefix](s) }

// WorkspaceIDFromUUID wraps a UUID as a Workspace ID.
func WorkspaceIDFromUUID(u uuid.UUID) WorkspaceID { return typeid.FromUUID[workspacePrefix](u) }

// NewExecutionID generates an ID for a new attempt before dispatch.
func NewExecutionID() ExecutionID { return executionid.New() }

// ParseExecutionID requires a nonzero execution ID in canonical text form.
func ParseExecutionID(s string) (ExecutionID, error) { return executionid.Parse(s) }

// ExecutionIDFromUUID restores an execution ID from storage.
func ExecutionIDFromUUID(u uuid.UUID) ExecutionID { return executionid.FromUUID(u) }
