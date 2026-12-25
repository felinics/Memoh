package public

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type workspacePrefix struct{}

// WorkspaceID is a typed ID serialized as "wks_<base32>".
type WorkspaceID = typeid.ID[workspacePrefix]

func (workspacePrefix) Prefix() string { return "wks" }

// NewWorkspaceID generates a Workspace ID.
func NewWorkspaceID() WorkspaceID { return typeid.NewV7[workspacePrefix]() }

// ParseWorkspaceID parses a Workspace ID.
func ParseWorkspaceID(s string) (WorkspaceID, error) { return typeid.ParseStrict[workspacePrefix](s) }

// WorkspaceIDFromUUID wraps a UUID as a Workspace ID.
func WorkspaceIDFromUUID(u uuid.UUID) WorkspaceID { return typeid.FromUUID[workspacePrefix](u) }
