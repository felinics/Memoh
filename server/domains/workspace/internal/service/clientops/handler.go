// Package clientops coordinates workspace operations for a leased session worker.
package clientops

import (
	"context"
	"time"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// Handler shares one session authority and lifetime between requests and holder checks.
type Handler struct {
	// ManagedAsksEnabled reflects the optional ToolService port at assembly.
	ManagedAsksEnabled bool
	// ManagedCommandsEnabled reports registration, not permission to run a command.
	ManagedCommandsEnabled bool
	// ReconnectWait bounds waiting for a replacement connection generation when
	// a tool call fails before dispatch. Zero uses defaultReconnectWait.
	ReconnectWait time.Duration
	base          *shared.Base
	processes     *process.Service
	files         filesystem.ClientLink
	authority     sessionpub.ClientAuthority
	lifetime      context.Context
	stop          context.CancelFunc
}

// New binds the connector's process and file ports before accepting requests.
func New(processes *process.Service, files filesystem.ClientLink, authority sessionpub.ClientAuthority) *Handler {
	lifetime, stop := context.WithCancel(context.Background())
	h := &Handler{processes: processes, files: files, authority: authority, lifetime: lifetime, stop: stop}
	if processes != nil {
		h.base = processes.Base
	}
	return h
}

// Drain cancels pending operations, not processes already started on the machine.
func (h *Handler) Drain() { h.stop() }

// A customer login is never a substitute for a worker lease, even on a combined host.
func (h *Handler) begin(parent context.Context, valid bool) (context.Context, context.CancelFunc, error) {
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	if _, login := authctx.FromContext(parent); login || !valid || h.authority == nil || h.lifetime.Err() != nil {
		return nil, nil, shared.Forbidden()
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(h.lifetime, cancel)
	if h.lifetime.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }, nil
}

// Keep the lease captured by resolution. A fresh resolution could silently
// switch to the next owner while a workspace lock or machine probe is pending.
func (h *Handler) guard(actor uuid.UUID, verify func(context.Context) error, err error) (func(context.Context) error, error) {
	if err != nil {
		return nil, err
	}
	if actor == uuid.Nil() || verify == nil || h.lifetime.Err() != nil {
		return nil, shared.Forbidden()
	}
	return func(ctx context.Context) error {
		if err := verify(ctx); err != nil {
			return err
		}
		if h.lifetime.Err() != nil {
			return shared.Forbidden()
		}
		return ctx.Err()
	}, nil
}
