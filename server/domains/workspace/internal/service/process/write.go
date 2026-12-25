package process

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// maxWriteAttempts bounds how often one call sends a write.
const maxWriteAttempts = 3

// SendPTYInput keeps the same input key on every attempt within a call.
// Ordinary pipes use writeOnce because a write may have partially succeeded.
func (s *Service) SendPTYInput(ctx context.Context, terminal domain.Terminal, id uuid.UUID, data []byte) (domain.WriteOutcome, error) {
	if err := validateWrite(id, data); err != nil {
		return "", err
	}
	if terminal.AccessRevokedAt != nil {
		return "", public.ErrAccessRevoked
	}
	if !terminal.PTY.Valid() {
		return "", interactiveRequired()
	}
	if s.daemon == nil {
		return "", apperr.New(apperr.KindInternal, public.CodeDaemonFailed, "daemon port is not configured")
	}
	req := WriteRequest{
		TenantID: terminal.TenantID, WorkspaceID: terminal.WorkspaceID, TerminalID: terminal.ID,
		CredentialID: terminal.CredentialID, BootSequence: terminal.BootSequence, WriteID: id, Data: data,
	}
	var sent bool
	var lastErr error
	for attempt := range maxWriteAttempts {
		if attempt > 0 && !s.pauseBeforeRetry(ctx) {
			break
		}
		outcome, err := s.writeOnce(ctx, req)
		switch {
		case errors.Is(err, ErrBootChanged):
			// The run the terminal is bound to is gone, and with it the record of what was applied.
			return domain.WriteUnknown, nil
		case err != nil:
			lastErr = err
		case outcome != domain.WriteUnknown:
			return outcome, nil
		default:
			sent = true
		}
	}
	if sent {
		return domain.WriteUnknown, nil
	}
	return "", apperr.Wrap(lastErr, apperr.KindDependency, public.CodeDaemonFailed, "the input was not sent to the daemon")
}

func (s *Service) writeOnce(ctx context.Context, req WriteRequest) (domain.WriteOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	defer cancel()
	return s.daemon.WriteStdin(ctx, req)
}

func (s *Service) pauseBeforeRetry(ctx context.Context) bool {
	timer := time.NewTimer(s.timing.WriteRetry)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func validateWrite(id uuid.UUID, data []byte) error {
	if id == uuid.Nil() {
		return apperr.FieldError(public.CodeInvalidInput, "write ID is required", "write_id", apperr.ViolationRequired, "write_id is required")
	}
	if len(data) == 0 {
		return apperr.FieldError(public.CodeInvalidInput, "data is required", "data", apperr.ViolationRequired, "data is required")
	}
	if len(data) > domain.MaxWriteBytes {
		return apperr.FieldError(public.CodeInvalidInput, "data is too long", "data", apperr.ViolationMaxLength, "data must not exceed 64 KiB")
	}
	return nil
}
