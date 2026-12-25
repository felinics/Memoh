package shared

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// Machine is a snapshot of a local route. A newer connection to the same
// daemon may advance the epoch without changing the running environment.
type Machine struct {
	Tenant       uuid.UUID
	Workspace    public.WorkspaceID
	Credential   domain.CredentialID
	Start, Epoch uint64
	Environment  public.EnvironmentInfo
}

type MachineReader interface {
	Machine(uuid.UUID, public.WorkspaceID) (Machine, error)
}
