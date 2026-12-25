// Package link implements the server side of the daemon link and the
// single-instance daemon port used by the terminal service.
package link

import (
	"sync"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// Registry holds the open connections of one server process and the route of
// each Workspace. A route becomes available only after the connection's Hello
// has been accepted; a connection is tracked from the moment it is accepted,
// so that revoking its credential also closes it before it has a route.
type Registry struct {
	mu     sync.RWMutex
	routes map[uuid.UUID]*serverConn
	open   map[domain.CredentialID]map[*serverConn]struct{}
	// latest holds the highest position seen per Workspace. It outlives the
	// route, so that a late Hello of a replaced instance cannot take an empty
	// route.
	latest map[uuid.UUID]position
}

// position orders the connections of a Workspace: first by the start sequence
// of the daemon instance, then by epoch.
type position struct{ start, epoch uint64 }

// NewRegistry returns an empty single-process route registry.
func NewRegistry() *Registry {
	return &Registry{
		routes: make(map[uuid.UUID]*serverConn), open: make(map[domain.CredentialID]map[*serverConn]struct{}),
		latest: make(map[uuid.UUID]position),
	}
}

// CloseCredential closes every connection authenticated with the credential.
// When it returns, none of them has a route or can gain one. It does not wait
// for the daemon.
func (r *Registry) CloseCredential(id domain.CredentialID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.open[id] {
		c.close(linkv1.CloseReason_CLOSE_REASON_REVOKED)
		r.dropRouteLocked(c)
	}
}

func (r *Registry) track(c *serverConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open[c.credentialID] == nil {
		r.open[c.credentialID] = make(map[*serverConn]struct{})
	}
	r.open[c.credentialID][c] = struct{}{}
}

// assign records what the handshake assigned to c. If that starts a new daemon
// instance, the connections of earlier instances are closed at once: the new
// instance may never send its Hello, and the earlier ones must terminate their
// terminals in any case.
func (r *Registry) assign(c *serverConn, workspaceID public.WorkspaceID, assignment connection.Assignment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.workspaceID, c.assignment, c.assigned = workspaceID, assignment, true
	latest := r.latest[workspaceID.UUID()]
	if assignment.StartSequence < latest.start {
		c.close(linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
		return
	}
	if assignment.StartSequence == latest.start {
		return
	}
	r.latest[workspaceID.UUID()] = position{start: assignment.StartSequence}
	for other := range r.open[c.credentialID] {
		if other.assigned && other.workspaceID == workspaceID && other.assignment.StartSequence < assignment.StartSequence {
			other.close(linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
			r.dropRouteLocked(other)
		}
	}
}

// adopt makes c the route of its Workspace unless c is closed or a later
// position has been seen. The connection it replaces belongs to the same
// daemon instance, which must not take this for being superseded.
func (r *Registry) adopt(c *serverConn) bool {
	r.mu.Lock()
	if c.closed() {
		r.mu.Unlock()
		return false
	}
	latest := r.latest[c.workspaceID.UUID()]
	if c.assignment.StartSequence != latest.start || c.assignment.Epoch <= latest.epoch {
		r.mu.Unlock()
		return false
	}
	old := r.routes[c.workspaceID.UUID()]
	r.routes[c.workspaceID.UUID()] = c
	r.latest[c.workspaceID.UUID()] = position{start: c.assignment.StartSequence, epoch: c.assignment.Epoch}
	c.adopted = true
	r.mu.Unlock()
	if old != nil && old != c {
		old.close(linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	}
	return true
}

// remove forgets a connection that ended.
func (r *Registry) remove(c *serverConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropRouteLocked(c)
	delete(r.open[c.credentialID], c)
	if len(r.open[c.credentialID]) == 0 {
		delete(r.open, c.credentialID)
	}
}

func (r *Registry) dropRouteLocked(c *serverConn) {
	if c.adopted && r.routes[c.workspaceID.UUID()] == c {
		delete(r.routes, c.workspaceID.UUID())
	}
}

func (r *Registry) current(workspaceID public.WorkspaceID) (*serverConn, bool) {
	r.mu.RLock()
	c, ok := r.routes[workspaceID.UUID()]
	r.mu.RUnlock()
	return c, ok
}
