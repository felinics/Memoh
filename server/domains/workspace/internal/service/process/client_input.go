package process

import (
	"context"
	"errors"
	"io"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// WriteClientStdin sends verbatim input bytes, an end of file, or both once to
// an active execution after consuming the session dispatch claim exactly once.
func (s *Service) WriteClientStdin(
	ctx context.Context,
	req sessionpub.ExecutionRequest,
	intent sessionpub.InputIntent,
	verify func(context.Context) error,
	claimClient func(context.Context) error,
) (sessionpub.InputResult, error) {
	var empty sessionpub.InputResult
	if err := s.requireTerminals(); err != nil {
		return empty, err
	}
	writeID, err := uuid.Parse(req.DispatchID)
	if err != nil || writeID == uuid.Nil() {
		return empty, shared.Forbidden()
	}
	execution := newClientExecution(req, intent.ActorID)
	var rec TerminalRecord
	if err = s.inspectClient(ctx, &execution, &rec); err != nil {
		return empty, err
	}
	if !rec.IsActive() {
		return empty, io.ErrClosedPipe
	}
	if claimClient != nil {
		if err = claimClient(ctx); err != nil {
			return empty, err
		}
	}
	if err = s.checkClientMutationTarget(ctx, execution, rec); err != nil {
		return empty, err
	}
	if err = verify(ctx); err != nil {
		return empty, err
	}
	if err = ctx.Err(); err != nil {
		return empty, err
	}
	writeReq := WriteRequest{
		AccessRevision: execution.access.Revision,
		TenantID:       rec.TenantID,
		WorkspaceID:    rec.WorkspaceID,
		ExecutionID:    rec.ID,
		CredentialID:   rec.CredentialID,
		BootSequence:   rec.BootSequence,
		WriteID:        writeID,
		Data:           intent.Data,
		CloseStdin:     intent.CloseStdin,
	}
	writeCtx, cancel := context.WithCancel(ctx)
	outcome, sendErr := s.writeOnce(writeCtx, writeReq.WithClientAccess(writeCtx, execution.access))
	cancel()
	return s.deliverClientInput(ctx, execution, req, &rec, mapClientInputOutcome(outcome, sendErr), verify)
}

func (s *Service) deliverClientInput(
	ctx context.Context,
	execution clientExecution,
	req sessionpub.ExecutionRequest,
	rec *TerminalRecord,
	resultOutcome string,
	verify func(context.Context) error,
) (sessionpub.InputResult, error) {
	var empty sessionpub.InputResult
	if err := verify(ctx); err != nil {
		return empty, err
	}
	if err := s.inspectClient(ctx, &execution, rec); err != nil {
		return empty, err
	}
	if err := verify(ctx); err != nil {
		return empty, err
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	out := sessionpub.InputResult{ExecutionID: req.ExecutionID, Outcome: resultOutcome}
	if !out.Valid(req.ExecutionID) {
		return empty, shared.Forbidden()
	}
	return out, nil
}

func mapClientInputOutcome(outcome domain.WriteOutcome, err error) string {
	if err != nil {
		if errors.Is(err, ErrBootChanged) || errors.Is(err, public.ErrOutcomeUnknown) {
			return sessionpub.InputOutcomeUnknown
		}
		if errors.Is(err, ErrNotConnected) || hasCode(err, public.CodeNotFound) || errors.Is(err, io.ErrClosedPipe) {
			return sessionpub.InputOutcomeFailed
		}
		return sessionpub.InputOutcomeUnknown
	}
	switch outcome {
	case domain.WriteOK:
		return sessionpub.InputOutcomeOK
	case domain.WriteFailed:
		return sessionpub.InputOutcomeFailed
	default:
		return sessionpub.InputOutcomeUnknown
	}
}
