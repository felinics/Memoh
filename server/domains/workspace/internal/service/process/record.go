package process

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	_ spi.Processes     = (*Service)(nil)
	_ spi.OutputHistory = (*Service)(nil)
)

// SpawnProcess shares the Go start path without acquiring a live attachment.
func (s *Service) SpawnProcess(ctx context.Context, id public.WorkspaceID, spec public.CommandSpec) (spi.ProcessInfo, error) {
	w, err := s.callerWorkspace(ctx, id)
	if err != nil {
		return spi.ProcessInfo{}, err
	}
	rec, err := w.start(ctx, spec)
	return processInfo(rec, w.principal, w.principalType), err
}

// GetProcess reports revocation and CanInput separately from any confirmed outcome.
func (s *Service) GetProcess(ctx context.Context, key spi.ProcessKey) (spi.ProcessInfo, error) {
	w, rec, err := s.lookupProcess(ctx, key)
	if err != nil {
		return spi.ProcessInfo{}, err
	}
	return processInfo(rec, w.principal, w.principalType), nil
}

// LookupProcess returns the Redis execution view for an authorized caller.
func (s *Service) LookupProcess(ctx context.Context, key spi.ProcessKey) (domain.Execution, error) {
	_, rec, err := s.lookupProcess(ctx, key)
	return rec.Execution, err
}

// Bind the workspace to the same PG snapshot that authorized access, then read Redis.
func (s *Service) lookupProcess(ctx context.Context, key spi.ProcessKey) (*workspaceHandle, TerminalRecord, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, TerminalRecord{}, err
	}
	caller, actor, err := shared.ExecutionActor(ctx, ac.TenantID)
	if err != nil {
		return nil, TerminalRecord{}, err
	}
	record, rec, err := s.processSnapshot(ctx, ac.TenantID, caller, key)
	if err != nil {
		return nil, TerminalRecord{}, err
	}
	w, err := s.bindWorkspace(record, actor)
	if err != nil {
		return nil, TerminalRecord{}, err
	}
	return w, rec, nil
}

func matchesProcessKey(t domain.Execution, tenant uuid.UUID, key spi.ProcessKey) bool {
	return t.TenantID == tenant && t.WorkspaceID == key.WorkspaceID && t.ID == key.ExecutionID && !t.CredentialID.IsZero()
}

// Authorize the workspace before consulting the terminal directory.
func (s *Service) processSnapshot(ctx context.Context, tenant uuid.UUID, caller domain.Caller, key spi.ProcessKey) (domain.Registration, TerminalRecord, error) {
	if key.WorkspaceID.IsZero() || key.ExecutionID.IsZero() {
		return domain.Registration{}, TerminalRecord{}, public.ErrProcessNotFound
	}
	record, err := s.ActiveRegistration(ctx, tenant, key.WorkspaceID, caller)
	if err != nil {
		return domain.Registration{}, TerminalRecord{}, err
	}
	if err = s.requireTerminals(); err != nil {
		return domain.Registration{}, TerminalRecord{}, err
	}
	rec, found, err := s.terminals.Get(ctx, tenant, key.WorkspaceID, key.ExecutionID)
	if err != nil {
		return domain.Registration{}, TerminalRecord{}, terminalStoreError(err)
	}
	t := rec.Execution
	if !found || !matchesProcessKey(t, tenant, key) {
		return domain.Registration{}, TerminalRecord{}, public.ErrProcessNotFound
	}
	err = s.AccessTx(ctx, tenant, func(c context.Context, r db.Tx) error {
		current, e := s.ActiveRegistrationTx(c, r, tenant, key.WorkspaceID, caller)
		if e != nil {
			return e
		}
		if current.AccessRevision != record.AccessRevision {
			return public.ErrWorkspaceRestarted
		}
		// Revocation ends live observation, but does not erase a confirmed outcome.
		if t.Result != nil {
			return nil
		}
		at, readErr := s.Store.CredentialRevokedAt(c, r, tenant, key.WorkspaceID, t.CredentialID)
		if !at.IsZero() {
			rec.AccessRevokedAt = &at
		}
		return readErr
	})
	if err != nil {
		return domain.Registration{}, TerminalRecord{}, err
	}
	return record, rec, nil
}

// RequestKill consumes one stop request and notifies the daemon at most once.
func (s *Service) RequestKill(ctx context.Context, key spi.ProcessKey) (spi.ProcessInfo, error) {
	w, rec, err := s.lookupProcess(ctx, key)
	if err != nil {
		return spi.ProcessInfo{}, err
	}
	killed, err := w.kill(ctx, rec.Execution, uuid.NewV7().String())
	if err != nil {
		return spi.ProcessInfo{}, processError(ctx, err)
	}
	return processInfo(killed, w.principal, w.principalType), nil
}

// ReadOutput reads one byte range from the merged terminal output stream.
func (s *Service) ReadOutput(ctx context.Context, key spi.ProcessKey, offset, limit int64) (public.Output, error) {
	w, rec, err := s.lookupProcess(ctx, key)
	if err != nil {
		return public.Output{}, err
	}
	return w.readOutput(ctx, rec.Execution, offset, limit)
}

func (w *workspaceHandle) readOutput(ctx context.Context, t domain.Execution, offset, limit int64) (public.Output, error) {
	if w.tenant != t.TenantID || w.id != t.WorkspaceID || t.CredentialID.IsZero() {
		return public.Output{}, public.ErrWorkspaceOffline
	}
	if t.AccessRevokedAt != nil {
		return public.Output{}, public.ErrAccessRevoked
	}
	if err := validateOutputRange(offset, limit); err != nil {
		return public.Output{}, err
	}
	return w.readAuthorizedOutput(ctx, t, func() (public.Output, error) {
		if r := t.Result; r != nil && r.StdoutOffset != nil && offset == *r.StdoutOffset && !r.OutputMayBeIncomplete {
			return public.Output{Offset: offset, EOF: true}, nil
		}
		return w.service.readRange(ctx, t, offset, min(limit, 64<<10), nil)
	})
}

// Verify workspace access, credential source, and original attempt outside PG locks.
func (w *workspaceHandle) outputSource(ctx context.Context, original domain.Execution) error {
	if err := w.authorizeSource(ctx, original.CredentialID); err != nil {
		return err
	}
	rec, err := w.service.GetTerminalRecord(ctx, w.tenant, w.id, original.ID)
	if err != nil {
		if hasCode(err, public.CodeNotFound) {
			return public.ErrProcessNotFound
		}
		return processError(ctx, err)
	}
	if !original.SameAttempt(rec.Execution) || rec.WorkspaceID != w.id {
		return public.ErrProcessNotFound
	}
	if rec.AccessRevokedAt != nil {
		return public.ErrAccessRevoked
	}
	return w.authorize(ctx)
}

func processInfo(rec TerminalRecord, principal uuid.UUID, actorType string) spi.ProcessInfo {
	t := rec.Execution
	key := spi.ProcessKey{WorkspaceID: t.WorkspaceID, ExecutionID: t.ID}
	info := spi.ProcessInfo{
		ProcessKey:      key,
		Initiator:       t.Initiator,
		CreatedAt:       t.CreatedAt,
		CanInput:        rec.CanInput(principal, actorType),
		AccessRevokedAt: t.AccessRevokedAt,
	}
	if r := t.Result; r != nil {
		info.Outcome = &spi.ProcessOutcome{
			Kind: outcomeKind(r), ExitCode: r.ExitCode, Signal: r.Signal, FailureReason: r.FailureReason,
			StdoutOffset: r.StdoutOffset, OutputMayBeIncomplete: r.OutputMayBeIncomplete,
		}
	}
	return info
}

func outcomeKind(r *domain.ExecutionResult) spi.OutcomeKind {
	switch r.Result {
	case domain.ResultExit:
		if r.Signal != "" {
			return spi.Signaled
		}
		return spi.Exited
	case domain.ResultStartFailed:
		return spi.StartFailed
	case domain.ResultKill:
		return spi.Killed
	case domain.ResultTimeout:
		return spi.Timeout
	case domain.ResultDied:
		return spi.Died
	case domain.ResultLost:
		return spi.Lost
	case domain.ResultCanceled:
		return spi.Canceled
	default:
		return 0
	}
}
