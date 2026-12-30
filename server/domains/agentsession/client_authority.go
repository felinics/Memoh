package agentsession

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

var _ public.ClientAuthority = (*Module)(nil)

func (m *Module) clientAuthority() *authority.Resolver {
	if m == nil {
		return nil
	}
	return m.authority
}

// ResolveConnect recovers the session owner and committed enrollment arguments.
func (m *Module) ResolveConnect(ctx context.Context, req public.WorkspaceConnectRequest) (public.WorkspaceConnectRequest, func(context.Context) error, error) {
	return m.clientAuthority().ResolveConnect(ctx, req)
}

// ResolveBinding verifies the live conversation binding for tool discovery.
func (m *Module) ResolveBinding(ctx context.Context, req public.BindingRequest) (public.BindingIntent, func(context.Context) error, error) {
	return m.clientAuthority().ResolveBinding(ctx, req)
}

// ResolveACP verifies the live ACP provider binding and lease without trusting caller arguments.
func (m *Module) ResolveACP(ctx context.Context, target public.ACPOpenRequest) (public.ACPOpenRequest, func(context.Context) error, error) {
	return m.clientAuthority().ResolveACP(ctx, target)
}

// ResolveStart returns the command reserved by the current invocation.
func (m *Module) ResolveStart(ctx context.Context, req public.ExecutionRequest) (public.StartIntent, func(context.Context) error, error) {
	return m.clientAuthority().ResolveStart(ctx, req)
}

// ResolveInspect verifies a pending wait or stop without granting another send.
func (m *Module) ResolveInspect(ctx context.Context, req public.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	return m.clientAuthority().ResolveInspect(ctx, req)
}

// ResolveOutput resolves the stored byte offsets for this execution.
func (m *Module) ResolveOutput(ctx context.Context, req public.ExecutionRequest) (public.OutputIntent, func(context.Context) error, error) {
	return m.clientAuthority().ResolveOutput(ctx, req)
}

// ResolveStop verifies the original stop dispatch and its issuing lease.
func (m *Module) ResolveStop(ctx context.Context, req public.ExecutionRequest) (uuid.UUID, func(context.Context) error, error) {
	return m.clientAuthority().ResolveStop(ctx, req)
}

// ResolveInput verifies the original write dispatch and returns its input bytes.
func (m *Module) ResolveInput(ctx context.Context, req public.ExecutionRequest) (public.InputIntent, func(context.Context) error, error) {
	return m.clientAuthority().ResolveInput(ctx, req)
}

// ResolvePatch returns the original text and directory without consuming the dispatch.
func (m *Module) ResolvePatch(ctx context.Context, req public.Invocation) (public.PatchIntent, func(context.Context) error, error) {
	return m.clientAuthority().ResolvePatch(ctx, req)
}

// ClaimDispatch consumes the issuing worker's one send on the connection holder.
func (m *Module) ClaimDispatch(ctx context.Context, inv public.Invocation) error {
	return m.clientAuthority().ClaimDispatch(ctx, inv)
}
