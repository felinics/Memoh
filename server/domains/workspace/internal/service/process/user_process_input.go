package process

import (
	"context"
	"errors"
	"io"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// A pipe write can be partial. Never retry it after losing the reply. Only a
// confirmed close can make a later close succeed without another round trip.
func (p *userProcess) pipeInput(ctx context.Context, data []byte, closeInput bool) error {
	if len(data) > domain.MaxWriteBytes || p.svc.daemon == nil {
		return public.ErrUnsupported
	}
	t, err := p.current(ctx)
	if err != nil {
		return processError(ctx, err)
	}
	if t.PTY.Enabled() {
		return public.ErrUnsupported
	}
	if p.inputClosed.Load() {
		if closeInput {
			return nil
		}
		return io.ErrClosedPipe
	}
	if !closeInput && len(data) == 0 {
		return nil
	}
	req := WriteRequest{CredentialID: t.CredentialID, TenantID: t.TenantID, WorkspaceID: t.WorkspaceID, TerminalID: t.ID, BootSequence: t.BootSequence, Close: closeInput, Data: data}
	if !closeInput {
		req.WriteID = uuid.NewV7()
	}
	outcome, err := p.svc.writeOnce(ctx, req)
	if errors.Is(err, ErrBootChanged) {
		// The transport knows the run changed, not which bytes the old run consumed.
		return errors.Join(public.ErrOutcomeUnknown, public.ErrWorkspaceRestarted)
	}
	if err != nil {
		return processError(ctx, err)
	}
	return p.pipeReply(outcome, closeInput)
}

func (p *userProcess) pipeReply(outcome domain.WriteOutcome, closeInput bool) error {
	switch outcome {
	case domain.WriteOK:
		if closeInput {
			p.inputClosed.Store(true)
		}
		return nil
	case domain.WriteFailed:
		if closeInput {
			return public.ErrUnsupported
		}
		return io.ErrClosedPipe
	default:
		return public.ErrOutcomeUnknown
	}
}
