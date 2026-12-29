package workspace

import (
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
)

// WorkspaceOperations binds the connector and its local holder to one session
// authority during assembly, before either accepts requests.
// A business-only module cannot accept worker dispatches.
func (m *Module) WorkspaceOperations(authority sessionpub.ClientAuthority) sessionpub.WorkspaceOperations {
	if m == nil || m.link == nil || m.processes == nil || m.files == nil || authority == nil {
		return nil
	}
	h := clientops.New(m.processes, m.files, authority)
	h.ManagedAsksEnabled = m.handler.ManagedAsksEnabled()
	h.ManagedCommandsEnabled = m.handler.ManagedCommandsEnabled()
	if !m.operations.CompareAndSwap(nil, h) {
		h.Drain()
		return nil
	}
	m.link.SetClientChecks(h)
	return h
}

// OnDrain fences queued starts and patches without stopping running processes.
func (m *Module) OnDrain() {
	if h := m.operations.Load(); h != nil {
		h.Drain()
	}
}
