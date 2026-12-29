package process

import (
	"context"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// StopClientExecution consumes the session stop claim once before recording and
// forwarding at most one kill command, returning the observed execution summary.
func (s *Service) StopClientExecution(
	ctx context.Context,
	req sessionpub.ExecutionRequest,
	actor uuid.UUID,
	verify func(context.Context) error,
	claimClient func(context.Context) error,
) (sessionpub.ExecutionResult, error) {
	execution := newClientExecution(req, actor)
	var rec TerminalRecord
	if err := s.inspectClient(ctx, &execution, &rec); err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	if rec.Result == nil {
		updated, err := s.stopActiveClient(ctx, execution, rec, req.DispatchID, verify, claimClient)
		if err != nil {
			return sessionpub.ExecutionResult{}, err
		}
		rec = updated
	}
	return s.deliverClientSummary(ctx, execution, rec, verify)
}

func (s *Service) stopActiveClient(
	ctx context.Context,
	execution clientExecution,
	rec TerminalRecord,
	dispatchID string,
	verify func(context.Context) error,
	claimClient func(context.Context) error,
) (TerminalRecord, error) {
	if claimClient != nil {
		if err := claimClient(ctx); err != nil {
			return TerminalRecord{}, err
		}
	}
	if err := s.checkClientMutationTarget(ctx, execution, rec); err != nil {
		return TerminalRecord{}, err
	}
	// Recheck the worker fence after lock waits, outside the workspace transaction.
	if err := verify(ctx); err != nil {
		return TerminalRecord{}, err
	}
	return s.consumeAndSendStop(ctx, rec.Execution, dispatchID, &execution.access)
}

func (s *Service) checkClientMutationTarget(ctx context.Context, execution clientExecution, rec TerminalRecord) error {
	return s.WithLockedActiveWorkspace(ctx, execution.access.Tenant, execution.workspace, execution.access.Scope, func(c context.Context, tx db.Tx, record domain.Registration) error {
		if err := s.lockSource(c, tx, record, rec.CredentialID); err != nil {
			return err
		}
		return s.CheckForwardAccess(c, tx, record, execution.access)
	})
}
