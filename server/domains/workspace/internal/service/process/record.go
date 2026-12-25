package process

import (
	"context"
	"errors"
	"io"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// SpawnProcess returns the same record for the RPC and Go entry points.
// Share the execution API's start path, reference scope and lifetime checks.
func (s *Service) SpawnProcess(ctx context.Context, id public.WorkspaceID, spec public.CommandSpec) (domain.Terminal, error) {
	w, err := s.open(ctx, id, public.PermExecute)
	if err != nil {
		return domain.Terminal{}, err
	}
	return w.start(ctx, spec)
}

func (s *Service) LookupProcess(ctx context.Context, id public.WorkspaceID, ref public.ProcessRef) (domain.Terminal, error) {
	w, err := s.open(ctx, id, public.PermExecute)
	if err != nil {
		return domain.Terminal{}, err
	}
	return w.lookup(ctx, ref)
}

func (s *Service) KillProcess(ctx context.Context, t domain.Terminal) (domain.Terminal, error) {
	return s.killBound(ctx, domain.GetTerminalInput{TenantID: t.TenantID, TerminalID: t.ID}, binding{workspace: t.WorkspaceID, created: t.CreatedAt, ref: t.Ref})
}

func (s *Service) ReadProcessOutput(ctx context.Context, t domain.Terminal, channel public.Stream, offset, limit int64) (public.Output, error) {
	if t.AccessRevokedAt != nil {
		return public.Output{}, public.ErrAccessRevoked
	}
	if t.PTY.Enabled() {
		return public.Output{}, public.ErrUnsupported
	}
	p := userProcess{svc: s}
	out, err := p.history(ctx, t, channel, offset, min(limit, 64<<10))
	if err == nil || len(out.Data) > 0 {
		if check := s.authorizeDelivery(ctx, t); check != nil {
			return public.Output{}, check
		}
	}
	return out, err
}

func (s *Service) authorizeDelivery(ctx context.Context, t domain.Terminal) error {
	if err := s.AuthorizeExecution(ctx, t.TenantID, t.WorkspaceID, public.PermExecute, nil); err != nil {
		return err
	}
	_, err := s.currentBound(ctx, domain.GetTerminalInput{TenantID: t.TenantID, TerminalID: t.ID}, binding{workspace: t.WorkspaceID, created: t.CreatedAt, ref: t.Ref})
	return processError(ctx, err)
}

func (s *Service) ProcessInput(ctx context.Context, t domain.Terminal, data []byte, closeInput bool) (domain.WriteOutcome, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return "", err
	}
	p, err := s.BindProcess(t, nil, authctx.ResolveTenantAuditActor(ctx, ac.ActorID).ActorID)
	if err != nil {
		return "", err
	}
	defer p.Detach()
	if closeInput {
		err = p.CloseStdin(ctx)
	} else {
		err = p.SendInput(ctx, data)
	}
	switch {
	case err == nil:
		return domain.WriteOK, nil
	case errors.Is(err, io.ErrClosedPipe):
		return domain.WriteFailed, nil
	case errors.Is(err, public.ErrOutcomeUnknown):
		return domain.WriteUnknown, nil
	default:
		return "", err
	}
}
