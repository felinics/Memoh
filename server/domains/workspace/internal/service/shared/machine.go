package shared

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// Route identifies one user machine connection. Tenant and workspace scope the lookup.
type Route struct {
	Holder       uuid.UUID
	Credential   domain.CredentialID
	Start, Epoch uint64
}

// Machine is a snapshot of a selected route. A newer connection to the same
// daemon may advance the epoch without changing the running environment.
type Machine struct {
	Holder       uuid.UUID
	Tenant       uuid.UUID
	Workspace    public.WorkspaceID
	Credential   domain.CredentialID
	Start, Epoch uint64
	CLI          bool
	ACP          bool
	Environment  public.EnvironmentInfo
}

type MachineReader interface {
	Machine(context.Context, uuid.UUID, public.WorkspaceID) (Machine, error)
}

// ClientMachineReader probes a workspace with the member scope checked by
// the connector. The probe does not authorize a subsequent operation.
type ClientMachineReader interface {
	ClientMachine(context.Context, public.WorkspaceID, ForwardAccess) (Machine, error)
}

// MachineDiscovery observes only an already authorized page. A missing entry
// means unknown, not offline. A snapshot cannot authorize dispatch.
type MachineDiscovery interface {
	MachineReader
	Machines(context.Context, uuid.UUID, []public.WorkspaceID) map[public.WorkspaceID]Machine
}

// ExecutorRefresher is an optional discovery capability that asks an online
// daemon to re-probe its available builtin script executors.
type ExecutorRefresher interface {
	RefreshExecutors(context.Context, uuid.UUID, public.WorkspaceID) (Machine, error)
}

// Snapshot binds the negotiated environment to this exact connection.
func (r Route) Snapshot(tenant uuid.UUID, id public.WorkspaceID, env public.EnvironmentInfo) Machine {
	return Machine{
		Tenant: tenant, Workspace: id, Holder: r.Holder,
		Credential: r.Credential, Start: r.Start, Epoch: r.Epoch, Environment: env,
	}
}

// Valid checks the assignment and source shape, not current authority.
func (r Route) Valid() bool {
	return r.Start > 0 && r.Start <= domain.MaxBootSequence &&
		r.Epoch > 0 && r.Epoch <= domain.MaxBootSequence &&
		!r.Credential.IsZero()
}

// ValidForward requires a holder and an active credential shape.
func (r Route) ValidForward() bool {
	return r.Holder != uuid.Nil() && r.Valid()
}

// MatchesRun allows a new connection on the original daemon run.
func (r Route) MatchesRun(credential domain.CredentialID, start uint64) bool {
	return !credential.IsZero() && r.Credential == credential && r.Start == start
}

// CanReadOutput also permits retained pipe files on the original user machine.
func (r Route) CanReadOutput(credential domain.CredentialID, start uint64) bool {
	return !credential.IsZero() && r.Credential == credential && start <= r.Start
}

// Route returns the exact assignment without its negotiated capabilities.
func (m Machine) Route() Route {
	return Route{Holder: m.Holder, Credential: m.Credential, Start: m.Start, Epoch: m.Epoch}
}

// Matches checks the shape of a route before verifying its live credential in the store.
func (m Machine) Matches(record domain.Registration) bool {
	return m.Tenant == record.TenantID && m.Workspace == record.ID && m.Route().Valid()
}
