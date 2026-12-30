package process

import (
	"context"
	"errors"
	"strings"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var (
	// ErrNotSent is positive evidence that the attempt did not reach a daemon.
	ErrNotSent = errors.New("workspace: spawn not sent")
	// ErrNotConnected reports that the Workspace has no daemon connection, or lost it before the daemon replied.
	ErrNotConnected = errors.New("workspace: daemon is not connected")
	// ErrBootChanged reports that the daemon run the command is bound to is no longer the connected one.
	ErrBootChanged = errors.New("workspace: daemon run changed before dispatch")
)

// ForwardSpawn is bound to the selected connection. The result reports
// whether its holder may have claimed the attempt.
type ForwardSpawn func(context.Context, public.WorkspaceID, shared.ForwardedSpawn) (bool, error)

// SpawnRequest is the daemon spawn command bound to one daemon boot.
type SpawnRequest struct {
	// The local holder checks the invocation before sending. Never encode it
	// in the daemon command. Remote holders get it from the sealed handoff.
	ClientStart  *sessionpub.ExecutionRequest `json:"-"`
	Epoch        uint64
	CredentialID domain.CredentialID
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	ExecutionID  domain.ExecutionID
	BootSequence uint64
	shared.SpawnCommand
}

// KillRequest asks the daemon to stop an execution, never to start it.
// BootSequence identifies the original run.
type KillRequest struct {
	client       *clientGrant[KillRequest]
	CredentialID domain.CredentialID
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	ExecutionID  domain.ExecutionID
	BootSequence uint64
}

// WriteRequest is one attempt to write UTF-8 or raw bytes to an execution's input.
type WriteRequest struct {
	client         *clientGrant[writeBinding]
	AccessRevision int64
	CredentialID   domain.CredentialID
	TenantID       uuid.UUID
	WorkspaceID    public.WorkspaceID
	ExecutionID    domain.ExecutionID
	BootSequence   uint64
	WriteID        uuid.UUID
	Data           []byte
	// CloseStdin closes the input pipe after Data. A PTY rejects the request.
	CloseStdin bool
}

// The grant snapshots the bytes as well as the destination and dispatch ID.
type writeBinding struct {
	credential domain.CredentialID
	workspace  public.WorkspaceID
	execution  domain.ExecutionID
	boot       uint64
	writeID    uuid.UUID
	data       string
	closeStdin bool
}

// ReadOutputRequest addresses bytes in the output shared by all streams.
type ReadOutputRequest struct {
	client       *clientGrant[ReadOutputRequest]
	BootSequence uint64
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	ExecutionID  domain.ExecutionID
	CredentialID domain.CredentialID
	Offset       int64
	Limit        int32
}

// Keep the original request for exact comparison, including the boot, source
// and range bounds. A modified or expired grant must never fall back to login.
type clientGrant[T comparable] struct {
	request T
	access  shared.ForwardAccess
	done    <-chan struct{}
}

// Boot identifies the daemon run behind the current route.
type Boot struct {
	Holder uuid.UUID
	Epoch  uint64
	// SupportsExec means the daemon runs commands in an explicitly selected mode.
	SupportsExec bool
	SupportsPTY  bool
	SupportsCLI  bool
	// Interpreters is a comma-separated list of detected builtin executors (kept comparable for value-type Boot).
	Interpreters string
	Sequence     uint64
	CredentialID domain.CredentialID
}

// Daemon resolves the current daemon boot, dispatches commands, and reads
// daemon-held output slices over the daemon link.
type Daemon interface {
	Forwarding() bool
	CurrentBoot(context.Context, uuid.UUID, public.WorkspaceID) (Boot, error)
	// DispatchSpawn invokes only the claim path selected by CurrentBoot.
	DispatchSpawn(boot Boot, local func() error, forward func(ForwardSpawn) error) error
	Spawn(context.Context, SpawnRequest) error
	Kill(context.Context, KillRequest) error
	WriteStdin(context.Context, WriteRequest) (domain.WriteOutcome, error)
	ReadOutput(context.Context, ReadOutputRequest) (domain.OutputChunk, error)
}

// Route identifies the connection selected before execution registration.
func (b Boot) Route() shared.Route {
	return shared.Route{Holder: b.Holder, Credential: b.CredentialID, Start: b.Sequence, Epoch: b.Epoch}
}

// InterpreterList returns the ordered, non-empty builtin executor names advertised on this boot.
func (b Boot) InterpreterList() []string {
	if b.Interpreters == "" {
		return nil
	}
	parts := strings.Split(b.Interpreters, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// supportsMode reports whether the daemon runs commands in the requested mode.
func (b Boot) supportsMode(tty bool) bool {
	return b.SupportsExec && (!tty || b.SupportsPTY)
}

func (g *clientGrant[T]) check(req T, tenant uuid.UUID) (shared.ForwardAccess, bool) {
	if g == nil || req != g.request || g.access.Tenant != tenant || !g.access.ValidClientScope() {
		return shared.ForwardAccess{}, false
	}
	select {
	case <-g.done:
		return shared.ForwardAccess{}, false
	default:
		return g.access, true
	}
}

// WithClientAccess binds an already claimed input to its exact request.
func (r WriteRequest) WithClientAccess(ctx context.Context, access shared.ForwardAccess) WriteRequest {
	if r.client == nil {
		r.client = &clientGrant[writeBinding]{request: r.binding(), access: access, done: ctx.Done()}
	}
	return r
}

// HasClientAccess distinguishes an agent input even after the grant expires.
func (r WriteRequest) HasClientAccess() bool { return r.client != nil }

// ClientAccess never falls back to login for a changed or expired input.
func (r WriteRequest) ClientAccess() (shared.ForwardAccess, bool) {
	access, ok := r.client.check(r.binding(), r.TenantID)
	if !ok || access.Revision != r.AccessRevision {
		return shared.ForwardAccess{}, false
	}
	return access, true
}

func (r WriteRequest) binding() writeBinding {
	return writeBinding{r.CredentialID, r.WorkspaceID, r.ExecutionID, r.BootSequence, r.WriteID, string(r.Data), r.CloseStdin}
}

// WithClientAccess binds a committed stop to the lifetime of its notice.
func (r KillRequest) WithClientAccess(ctx context.Context, access shared.ForwardAccess) KillRequest {
	if r.client == nil {
		r.client = &clientGrant[KillRequest]{request: r, access: access, done: ctx.Done()}
	}
	return r
}

// HasClientAccess distinguishes a client notice, even if its grant expired.
func (r KillRequest) HasClientAccess() bool { return r.client != nil }

// ClientAccess returns the grant only for the original stop on its original run.
func (r KillRequest) ClientAccess() (shared.ForwardAccess, bool) {
	grant := r.client
	r.client = nil
	return grant.check(r, r.TenantID)
}

// WithClientAccess binds the final bounded range to this read only.
func (r ReadOutputRequest) WithClientAccess(ctx context.Context, access shared.ForwardAccess) ReadOutputRequest {
	if r.client == nil {
		r.client = &clientGrant[ReadOutputRequest]{request: r, access: access, done: ctx.Done()}
	}
	return r
}

// HasClientAccess distinguishes a client read, even if its grant expired.
func (r ReadOutputRequest) HasClientAccess() bool { return r.client != nil }

// ClientAccess returns the grant only for the exact range.
func (r ReadOutputRequest) ClientAccess() (shared.ForwardAccess, bool) {
	grant := r.client
	r.client = nil
	return grant.check(r, r.TenantID)
}
