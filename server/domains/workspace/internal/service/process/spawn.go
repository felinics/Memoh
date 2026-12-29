package process

import (
	"cmp"
	"context"
	"errors"
	"time"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const finalizeNotSentTimeout = 5 * time.Second

// ErrCommandUnreadable reports an invalid forwarded command.
var ErrCommandUnreadable = errors.New("workspace: invalid forwarded command")

// Timing bounds one daemon call.
type Timing struct {
	Reply time.Duration
}

func (t Timing) withDefaults() Timing {
	return Timing{Reply: cmp.Or(t.Reply, 10*time.Second)}
}

// Only the creating request owns this in-memory command. The single Redis claim
// must commit before any transport can write the command to the daemon.
func (s *Service) dispatch(ctx context.Context, rec TerminalRecord, boot Boot, command shared.SpawnCommand, start *sessionpub.ExecutionRequest) (TerminalRecord, error) {
	if ctx.Err() != nil {
		return rec, ErrNotSent
	}
	err := s.daemon.DispatchSpawn(boot, func() error {
		var err error
		rec, err = s.spawnLocal(ctx, rec, boot, command, start)
		return err
	}, func(send ForwardSpawn) error {
		var err error
		rec, err = s.forward(ctx, rec, boot.Route(), command, start, send)
		return err
	})
	return rec, err
}

func (s *Service) spawnLocal(ctx context.Context, rec TerminalRecord, boot Boot, command shared.SpawnCommand, start *sessionpub.ExecutionRequest) (TerminalRecord, error) {
	if !MatchesSpawnActor(rec.Execution, command, start) {
		return rec, ErrNotSent
	}
	claimed, err := s.claim(ctx, rec, boot.Route(), command)
	if err != nil {
		return rec, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	defer cancel()
	if sendCtx.Err() != nil {
		return claimed, ErrNotSent
	}
	err = s.daemon.Spawn(sendCtx, SpawnRequest{
		Epoch: boot.Epoch, CredentialID: boot.CredentialID, BootSequence: boot.Sequence,
		TenantID: claimed.TenantID, WorkspaceID: claimed.WorkspaceID, ExecutionID: claimed.ID,
		SpawnCommand: command, ClientStart: start,
	})
	if err != nil && !errors.Is(err, public.ErrStartFailed) {
		return claimed, err
	}
	// Caller cancellation cannot undo a reply, but lost authority suppresses it.
	checkCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), s.timing.Reply)
	defer stop()
	t := claimed.Execution
	access := shared.ForwardAccess{Tenant: t.TenantID, Principal: t.Initiator, Scope: command.Scope, Revision: command.AccessRevision}
	target := shared.OperationTarget{Workspace: t.WorkspaceID, Route: boot.Route(), Execution: t.ID, ProcessBoot: t.BootSequence}
	current, checkErr := s.checkLinkRecord(checkCtx, access, target)
	if checkErr != nil || !t.SameAttempt(current.Execution) || checkCtx.Err() != nil {
		return claimed, public.ErrOutcomeUnknown
	}
	if err == nil {
		current = s.ConfirmStarted(checkCtx, current, boot.Route())
	}
	return current, err
}

// claim rechecks PostgreSQL authority without touching Redis inside the transaction,
// then consumes the single Redis spawn permission before sending to the daemon.
func (s *Service) claim(ctx context.Context, rec TerminalRecord, target shared.Route, command shared.SpawnCommand) (TerminalRecord, error) {
	t := rec.Execution
	err := s.WithLockedActiveWorkspace(ctx, t.TenantID, t.WorkspaceID, command.Scope, func(txCtx context.Context, tx db.Tx, current domain.Registration) error {
		if err := s.lockDispatch(txCtx, tx, current, target); err != nil {
			return routeCredentialError(err)
		}
		return s.CheckDispatch(txCtx, tx, current, command)
	})
	if err != nil {
		if errors.Is(err, ErrBootChanged) || errors.Is(err, public.ErrOutcomeUnknown) || errors.Is(err, public.ErrStartFailed) {
			return rec, err
		}
		return rec, errors.Join(ErrNotSent, err)
	}
	claimed, err := s.terminals.Claim(ctx, t.TenantID, t.WorkspaceID, t.ID, target.Credential, target.Start, target.Epoch, command.AccessRevision)
	if err == nil {
		return claimed, nil
	}
	switch {
	case errors.Is(err, ErrTerminalAlreadyClaimed), errors.Is(err, ErrTerminalState):
		return rec, public.ErrOutcomeUnknown
	case errors.Is(err, ErrTerminalBindingMismatch), errors.Is(err, ErrTerminalExpired):
		return rec, ErrBootChanged
	case errors.Is(err, ErrTerminalNotFound):
		return rec, errors.Join(ErrNotSent, public.ErrNotFound())
	default:
		return rec, errors.Join(ErrNotSent, terminalStoreError(err))
	}
}

// finishNotSent records a definite non-start for an attempt proven not to have reached the daemon.
func (s *Service) finishNotSent(ctx context.Context, rec TerminalRecord) (TerminalRecord, error) {
	t := rec.Execution
	if !s.TerminalsEnabled() || t.Result != nil {
		return rec, ErrNotSent
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeNotSentTimeout)
	defer cancel()
	result := domain.ExecutionResult{Result: domain.ResultStartFailed, FailureReason: "startup stopped before sending"}
	final, _, notif, err := s.terminals.Finish(finishCtx, startupOutcome(t, result), !t.SpawnMayHaveBeenSent)
	if errors.Is(err, ErrTerminalAlreadyClaimed) {
		// The rejection covers our handoff only. A competing holder owns the outcome.
		return rec, ErrNotSent
	}
	if err != nil {
		return rec, terminalStoreError(err)
	}
	s.deleteToolIndex(finishCtx, t.ToolOrigin.ProofHash)
	if notif != nil {
		_ = s.PublishAndAck(finishCtx, *notif)
	}
	return final, ErrNotSent
}

func startupOutcome(t domain.Execution, result domain.ExecutionResult) RecordExitInput {
	return RecordExitInput{
		TenantID: t.TenantID, WorkspaceID: t.WorkspaceID, ExecutionID: t.ID,
		CredentialID: t.CredentialID, BootSequence: t.BootSequence, Result: result,
	}
}

func (s *Service) finishStartFailed(ctx context.Context, rec TerminalRecord, reason string) {
	t := rec.Execution
	if !s.TerminalsEnabled() || t.Result != nil {
		return
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeNotSentTimeout)
	defer cancel()
	result := domain.ExecutionResult{Result: domain.ResultStartFailed, FailureReason: reason}
	_, _, notif, err := s.terminals.Finish(finishCtx, startupOutcome(t, result), false)
	s.deleteToolIndex(finishCtx, t.ToolOrigin.ProofHash)
	if err == nil && notif != nil {
		_ = s.PublishAndAck(finishCtx, *notif)
	}
}

func hasCode(err error, code string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == code
}

// A dispatch is checked against one access revision and one live route in PostgreSQL.
func (s *Service) lockDispatch(ctx context.Context, tx db.Tx, record domain.Registration, target shared.Route) error {
	if err := s.lockSource(ctx, tx, record, target.Credential); err != nil {
		return err
	}
	return s.lockRoute(ctx, tx, record, target.Start, target.Epoch)
}

// The registration is already locked. This validates an outbound route, not
// the identity of a daemon submitting an event.
func (s *Service) lockSource(ctx context.Context, tx db.Tx, record domain.Registration, credential domain.CredentialID) error {
	if credential.IsZero() {
		return public.ErrCredentialRevoked()
	}
	return s.Store.LockSource(ctx, tx, record.TenantID, record.ID, credential)
}

func (s *Service) lockRoute(ctx context.Context, tx db.Tx, record domain.Registration, start, epoch uint64) error {
	valid, err := s.Store.LockSpawnTarget(ctx, tx, record.TenantID, record.ID, start, epoch)
	if err != nil {
		return err
	}
	if !valid {
		return ErrNotSent
	}
	return nil
}
