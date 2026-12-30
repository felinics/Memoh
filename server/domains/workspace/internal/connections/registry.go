// Package connections tracks the daemon connections open on this node.
package connections

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	// CloseUnspecified closes a connection without implying revocation or a newer daemon instance.
	CloseUnspecified CloseReason = iota
	// CloseSuperseded closes a connection replaced by a newer daemon start sequence.
	CloseSuperseded
	// CloseRevoked closes a connection whose credential was revoked.
	CloseRevoked
)

var (
	// ErrConnectionClosed reports that a daemon connection has already ended.
	ErrConnectionClosed = fmt.Errorf("workspace connection registry: connection is closed: %w", process.ErrNotConnected)
	// ErrNotSent marks calls whose command was never written to the underlying link transport.
	ErrNotSent = errors.New("workspace connection registry: command was not sent")
)

// CloseReason identifies why the server initiated a daemon link close.
type CloseReason int

// Capabilities describes the feature set negotiated during a daemon handshake.
type Capabilities struct {
	// SupportsExec means commands run in an explicitly selected mode with output
	// split by stream and closable input. SupportsPTY adds the PTY mode.
	SupportsExec  bool
	SupportsPTY   bool
	SupportsFiles bool
	SupportsCLI   bool
	SupportsACP   bool
	OS            string
	Arch          string
	Interpreters  []string
}

// Peer represents one active daemon link connection owned by the link transport.
type Peer interface {
	Capabilities() Capabilities
	Close(reason CloseReason)
	Closed() bool
	Spawn(ctx context.Context, req process.SpawnRequest) error
	Kill(ctx context.Context, id domain.ExecutionID, bootSequence uint64) error
	WriteStdin(ctx context.Context, req process.WriteRequest) (domain.WriteOutcome, error)
	ReadOutput(ctx context.Context, req process.ReadOutputRequest) (domain.OutputChunk, error)
	FileCall(ctx context.Context, req files.Request) (files.Result, error)
}

// ExecutorProber is an optional Peer capability that asks a connected daemon to
// re-probe its available builtin script executors.
type ExecutorProber interface {
	ProbeExecutors(ctx context.Context) ([]string, error)
}

// Entry binds a live Peer to its tenant, credential, and assigned workspace route.
type Entry struct {
	Peer         Peer
	TenantID     uuid.UUID
	CredentialID domain.CredentialID
	WorkspaceID  public.WorkspaceID
	Assignment   connection.Assignment
	assigned     bool
	adopted      bool
}

// Registry holds the open connections of one server process and the active route
// of each Workspace. A route becomes available only after the connection's Hello
// is accepted; a connection is tracked from acceptance so credential revocation
// also closes it before it gains a route.
type Registry struct {
	mu     sync.RWMutex
	routes map[uuid.UUID]*Entry
	open   map[domain.CredentialID]map[*Entry]struct{}
	// latest holds the highest position seen per Workspace. It outlives the
	// route so a late Hello of a replaced instance cannot take an empty route.
	latest map[uuid.UUID]position
	// watchers wakes callers waiting for a new connection generation to adopt.
	watchers map[uuid.UUID]chan struct{}
}

type position struct{ start, epoch uint64 }

// Route identifies the local socket assigned during the handshake.
func (e *Entry) Route() shared.Route {
	return shared.Route{Credential: e.CredentialID, Start: e.Assignment.StartSequence, Epoch: e.Assignment.Epoch}
}

// Environment describes the negotiated features, not the shared routing hint.
func (c Capabilities) Environment() public.EnvironmentInfo {
	return public.EnvironmentInfo{
		Availability:      public.Online,
		Process:           c.SupportsExec,
		ProcessInspection: c.SupportsExec,
		OutputHistory:     c.SupportsExec,
		Files:             c.SupportsFiles,
		PTY:               c.SupportsExec && c.SupportsPTY,
		OS:                c.OS,
		Arch:              c.Arch,
		Interpreters:      strings.Join(c.Interpreters, ","),
	}
}

// NewRegistry returns an empty single-process route registry.
func NewRegistry() *Registry {
	return &Registry{
		routes:   make(map[uuid.UUID]*Entry),
		open:     make(map[domain.CredentialID]map[*Entry]struct{}),
		latest:   make(map[uuid.UUID]position),
		watchers: make(map[uuid.UUID]chan struct{}),
	}
}

// CloseCredential closes every connection authenticated with id.
// When it returns, none of them has a route or can gain one.
func (r *Registry) CloseCredential(id domain.CredentialID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for e := range r.open[id] {
		e.Peer.Close(CloseRevoked)
		r.dropRouteLocked(e)
	}
}

// Track records an accepted connection before its handshake completes.
func (r *Registry) Track(e *Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open[e.CredentialID] == nil {
		r.open[e.CredentialID] = make(map[*Entry]struct{})
	}
	r.open[e.CredentialID][e] = struct{}{}
}

// Assign records what the handshake assigned to e. Starting a new daemon
// instance closes connections of earlier instances immediately.
func (r *Registry) Assign(e *Entry, workspaceID public.WorkspaceID, assignment connection.Assignment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e.WorkspaceID, e.Assignment, e.assigned = workspaceID, assignment, true
	latest := r.latest[workspaceID.UUID()]
	if assignment.StartSequence < latest.start {
		e.Peer.Close(CloseSuperseded)
		return
	}
	if assignment.StartSequence == latest.start {
		return
	}
	r.latest[workspaceID.UUID()] = position{start: assignment.StartSequence}
	for other := range r.open[e.CredentialID] {
		if other.assigned && other.WorkspaceID == workspaceID && other.Assignment.StartSequence < assignment.StartSequence {
			other.Peer.Close(CloseSuperseded)
			r.dropRouteLocked(other)
		}
	}
}

// IsAssigned reports whether e has completed handshake boot assignment.
func (r *Registry) IsAssigned(e *Entry) bool {
	r.mu.RLock()
	assigned := e.assigned
	r.mu.RUnlock()
	return assigned
}

// Adopt makes e the active route of its Workspace unless e is closed or a later
// position has already been observed.
func (r *Registry) Adopt(e *Entry) bool {
	r.mu.Lock()
	if e.Peer.Closed() {
		r.mu.Unlock()
		return false
	}
	latest := r.latest[e.WorkspaceID.UUID()]
	if e.Assignment.StartSequence != latest.start || e.Assignment.Epoch <= latest.epoch {
		r.mu.Unlock()
		return false
	}
	old := r.routes[e.WorkspaceID.UUID()]
	r.routes[e.WorkspaceID.UUID()] = e
	r.latest[e.WorkspaceID.UUID()] = position{start: e.Assignment.StartSequence, epoch: e.Assignment.Epoch}
	e.adopted = true
	if ch := r.watchers[e.WorkspaceID.UUID()]; ch != nil {
		close(ch)
		delete(r.watchers, e.WorkspaceID.UUID())
	}
	r.mu.Unlock()
	if old != nil && old != e {
		old.Peer.Close(CloseUnspecified)
	}
	return true
}

// Changed returns a channel closed the next time a connection generation is
// adopted for workspaceID. Callers should subscribe before inspecting Current.
func (r *Registry) Changed(workspaceID public.WorkspaceID) <-chan struct{} {
	id := workspaceID.UUID()
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := r.watchers[id]
	if ch == nil {
		ch = make(chan struct{})
		r.watchers[id] = ch
	}
	return ch
}

// Remove forgets a connection that has ended.
func (r *Registry) Remove(e *Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropRouteLocked(e)
	delete(r.open[e.CredentialID], e)
	if len(r.open[e.CredentialID]) == 0 {
		delete(r.open, e.CredentialID)
	}
}

// Current returns the currently adopted route entry for workspaceID, if any.
func (r *Registry) Current(workspaceID public.WorkspaceID) (*Entry, bool) {
	r.mu.RLock()
	e, ok := r.routes[workspaceID.UUID()]
	r.mu.RUnlock()
	return e, ok
}

// CurrentPage snapshots adopted entries under one lock. Check the peers
// after releasing it, just as for a single Current lookup.
func (r *Registry) CurrentPage(tenant uuid.UUID, ids []public.WorkspaceID) map[public.WorkspaceID]*Entry {
	entries := make(map[public.WorkspaceID]*Entry, len(ids))
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, id := range ids {
		if e := r.routes[id.UUID()]; e != nil && e.TenantID == tenant {
			entries[id] = e
		}
	}
	return entries
}

func (r *Registry) dropRouteLocked(e *Entry) {
	if e.adopted && r.routes[e.WorkspaceID.UUID()] == e {
		delete(r.routes, e.WorkspaceID.UUID())
	}
}
