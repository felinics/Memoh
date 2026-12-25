package shared

import (
	"fmt"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// SpawnCommand is kept in memory only during a live call.
type SpawnCommand struct {
	Scope          domain.Visibility `json:"scope"`
	AccessRevision int64             `json:"access_revision"`
	TimeoutNanos   int64             `json:"timeout_nanos"`
	Stdin          bool              `json:"stdin"`
	Argv           []string          `json:"argv"`
	Dir            string            `json:"dir"`
	Directories    []string          `json:"directories"`
	Env            map[string]string `json:"env"`
}

// Route identifies a single daemon connection on one server.
type Route struct {
	Holder       uuid.UUID
	Credential   domain.CredentialID
	Start, Epoch uint64
}

// ForwardedSpawn is a short-lived envelope, not a queued request.
type ForwardedSpawn struct {
	ExpiresAt  int64                     `json:"expires_at"`
	TenantID   uuid.UUID                 `json:"tenant_id"`
	TerminalID uuid.UUID                 `json:"terminal_id"`
	Command    jobs.Sealed[SpawnCommand] `json:"command"`
}

// Seal binds the entire command to the terminal and exact connection.
func (command SpawnCommand) Seal(keyring *crypto.Keyring, tenantID uuid.UUID, terminalID domain.TerminalID, size domain.PTYSize, workspace public.WorkspaceID, route Route) (ForwardedSpawn, error) {
	args := ForwardedSpawn{ExpiresAt: time.Now().Add(10 * time.Second).UnixMilli(), TenantID: tenantID, TerminalID: terminalID.UUID()}
	var err error
	args.Command, err = jobs.Seal(keyring, command, args.aad(size, workspace, route))
	return args, err
}

// OpenCommand authenticates the complete command for this terminal, mode and connection.
func (a ForwardedSpawn) OpenCommand(keyring *crypto.Keyring, size domain.PTYSize, workspace public.WorkspaceID, route Route) (SpawnCommand, error) {
	return a.Command.Open(keyring, a.aad(size, workspace, route))
}

// Bind the options and command to a single terminal and exact connection.
func (a ForwardedSpawn) aad(size domain.PTYSize, workspace public.WorkspaceID, route Route) string {
	return fmt.Sprintf("workspace.forward:%s:%s:%d:%d:%d:%s:%s:%s:%d:%d",
		a.TenantID, a.TerminalID, size.Rows, size.Cols, a.ExpiresAt, workspace, route.Holder, route.Credential, route.Start, route.Epoch)
}
