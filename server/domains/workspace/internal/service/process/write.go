package process

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func (s *Service) writeOnce(ctx context.Context, req WriteRequest) (domain.WriteOutcome, error) {
	if err := validateWrite(req.WriteID, req.Data, req.CloseStdin); err != nil {
		return "", err
	}
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if s.daemon == nil {
		return "", apperr.New(apperr.KindInternal, public.CodeDaemonFailed, "daemon port is not configured")
	}
	sendCtx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	defer cancel()
	return s.daemon.WriteStdin(sendCtx, req)
}

func validateWrite(id uuid.UUID, data []byte, closeStdin bool) error {
	if id == uuid.Nil() {
		return apperr.FieldError(public.CodeInvalidInput, "write ID is required", "write_id", apperr.ViolationRequired, "write_id is required")
	}
	if len(data) == 0 && !closeStdin {
		return apperr.FieldError(public.CodeInvalidInput, "data is required", "data", apperr.ViolationRequired, "data is required")
	}
	if len(data) > domain.MaxWriteBytes {
		return apperr.FieldError(public.CodeInvalidInput, "data is too long", "data", apperr.ViolationMaxLength, "data must not exceed 64 KiB")
	}
	return nil
}
