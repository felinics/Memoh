package process

import (
	"context"
	"log/slog"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func (w *workspaceHandle) kill(ctx context.Context, original domain.Execution, stopID string) (TerminalRecord, error) {
	if w.tenant != original.TenantID || w.id != original.WorkspaceID {
		return TerminalRecord{}, public.ErrNotFound()
	}
	if err := w.authorizeSource(ctx, original.CredentialID); err != nil {
		return TerminalRecord{}, err
	}
	rec, err := w.service.consumeAndSendStop(ctx, original, stopID, nil)
	if err != nil {
		return TerminalRecord{}, err
	}
	// A revoked caller loses the receipt, not the committed stop.
	if err = w.authorizeSource(ctx, original.CredentialID); err != nil {
		return TerminalRecord{}, err
	}
	return rec, nil
}

func (s *Service) consumeAndSendStop(ctx context.Context, original domain.Execution, stopID string, access *shared.ForwardAccess) (TerminalRecord, error) {
	if err := s.requireTerminals(); err != nil {
		return TerminalRecord{}, err
	}
	prior, found, err := s.terminals.Get(ctx, original.TenantID, original.WorkspaceID, original.ID)
	if err != nil {
		return TerminalRecord{}, terminalStoreError(err)
	}
	if !found || !original.SameAttempt(prior.Execution) {
		return TerminalRecord{}, public.ErrNotFound()
	}
	if original.AccessRevokedAt != nil || prior.AccessRevokedAt != nil {
		return TerminalRecord{}, public.ErrAccessRevoked
	}
	rec, outcome, shouldSend, notif, err := s.terminals.Stop(ctx, original.TenantID, original.WorkspaceID, original.ID, stopID)
	if err != nil {
		return TerminalRecord{}, terminalStoreError(err)
	}
	if !original.SameAttempt(rec.Execution) {
		return TerminalRecord{}, shared.Forbidden()
	}
	s.deleteToolIndex(ctx, prior.ToolOrigin.ProofHash)
	if notif != nil {
		_ = s.PublishAndAck(ctx, *notif)
	}
	if outcome == StopDispatched && shouldSend {
		s.notifyKill(ctx, rec.Execution, access)
	}
	return rec, nil
}

// notifyKill sends a single kill command without retrying or asserting exit.
func (s *Service) notifyKill(ctx context.Context, execution domain.Execution, access *shared.ForwardAccess) {
	if execution.Result != nil || !execution.SpawnMayHaveBeenSent {
		return
	}
	req := KillRequest{
		TenantID: execution.TenantID, WorkspaceID: execution.WorkspaceID, ExecutionID: execution.ID,
		CredentialID: execution.CredentialID, BootSequence: execution.BootSequence,
	}
	if err := s.sendKill(ctx, req, access); err != nil {
		s.Logger.WarnContext(ctx, "execution_kill_not_confirmed", slog.String("execution_id", execution.ID.String()), slog.Any("error", err))
	}
}

func (w *workspaceHandle) authorizeSource(ctx context.Context, credential domain.CredentialID) error {
	scope, err := w.checkCaller(ctx)
	if err != nil {
		return err
	}
	s := w.service
	if err = s.Enabled(ctx, w.tenant); err != nil {
		return err
	}
	access := shared.ForwardAccess{Tenant: w.tenant, Principal: w.principal, Scope: scope, Revision: w.revision}
	return s.WithLockedActiveWorkspace(ctx, w.tenant, w.id, scope, func(c context.Context, tx db.Tx, record domain.Registration) error {
		if e := w.run.BindRegistration(record.AccessRevision); e != nil {
			return e
		}
		if e := s.lockSource(c, tx, record, credential); e != nil {
			if hasCode(e, public.CodeCredentialRevoked) {
				return public.ErrAccessRevoked
			}
			return e
		}
		return s.CheckForwardAccess(c, tx, record, access)
	})
}
