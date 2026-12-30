package process

import (
	"context"
	"errors"
	"io"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// SendInput writes bytes once to an active execution owned by the original
// initiator, and optionally closes its input after them.
func (s *Service) SendInput(ctx context.Context, key spi.ProcessKey, data []byte, closeInput bool) error {
	w, rec, err := s.lookupProcess(ctx, key)
	if err != nil {
		return err
	}
	return w.sendInput(ctx, rec, data, closeInput, uuid.NewV7())
}

func (w *workspaceHandle) inputRequest(t domain.Execution) WriteRequest {
	return WriteRequest{
		AccessRevision: w.revision,
		TenantID:       t.TenantID, WorkspaceID: t.WorkspaceID, ExecutionID: t.ID,
		CredentialID: t.CredentialID, BootSequence: t.BootSequence,
	}
}

func (w *workspaceHandle) checkInput(ctx context.Context, rec TerminalRecord) error {
	t := rec.Execution
	if t.AccessRevokedAt != nil {
		return public.ErrAccessRevoked
	}
	if w.service.daemon == nil {
		return public.ErrUnsupported
	}
	if !isInitiator(ctx, t) {
		return shared.Forbidden()
	}
	if !rec.IsActive() {
		return io.ErrClosedPipe
	}
	return nil
}

// isInitiator requires the original audit identity, not the member behind a credential.
func isInitiator(ctx context.Context, t domain.Execution) bool {
	actor := authctx.ResolveTenantAuditActor(ctx, uuid.Nil())
	return actor.ActorID != uuid.Nil() && actor.ActorID == t.Initiator && actor.ActorType == t.InitiatorType
}

// sendInput sends once with no retries after an uncertain reply.
func (w *workspaceHandle) sendInput(ctx context.Context, rec TerminalRecord, data []byte, closeInput bool, writeID uuid.UUID) error {
	if err := w.checkInput(ctx, rec); err != nil {
		return err
	}
	if len(data) > domain.MaxWriteBytes {
		return public.ErrUnsupported
	}
	if len(data) == 0 && !closeInput {
		return nil
	}
	req := w.inputRequest(rec.Execution)
	req.WriteID, req.Data, req.CloseStdin = writeID, data, closeInput
	outcome, err := w.service.writeOnce(ctx, req)
	if err == nil && (outcome == domain.WriteOK || outcome == domain.WriteFailed) {
		if check := w.authorizeSource(ctx, rec.CredentialID); check != nil {
			return check
		}
	}
	return inputResult(ctx, outcome, err)
}

func inputResult(ctx context.Context, outcome domain.WriteOutcome, err error) error {
	if errors.Is(err, ErrBootChanged) {
		return errors.Join(public.ErrOutcomeUnknown, public.ErrWorkspaceRestarted)
	}
	if err != nil {
		if outcome == domain.WriteUnknown {
			return errors.Join(public.ErrOutcomeUnknown, err)
		}
		return processError(ctx, err)
	}
	switch outcome {
	case domain.WriteOK:
		return nil
	case domain.WriteFailed:
		return io.ErrClosedPipe
	default:
		return public.ErrOutcomeUnknown
	}
}
