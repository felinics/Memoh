package process

import (
	"context"
	"errors"
	"fmt"
	"time"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ErrSpawnClaimDenied identifies an access rejection before the holder tried
// to consume the send marker. Other connection failures carry no such proof.
var ErrSpawnClaimDenied = fmt.Errorf("%w: access denied before spawn claim", ErrNotConnected)

func (s *Service) now() time.Time {
	if s.Base != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

// Only the receiving holder can claim a forwarded attempt. A lost RPC reply
// does not authorize the caller to choose another connection.
func (s *Service) forward(ctx context.Context, rec TerminalRecord, target shared.Route, command shared.SpawnCommand, start *sessionpub.ExecutionRequest, send ForwardSpawn) (TerminalRecord, error) {
	t := rec.Execution
	window := s.timing.Reply
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < window {
			window = remaining
		}
	}
	job := shared.ForwardedSpawn{
		TenantID: t.TenantID, ExecutionID: t.ID, Command: command,
		ClientStart: start, ExpiresAt: s.now().Add(window).UnixMilli(),
	}
	sendCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	var err error
	rec.SpawnMayHaveBeenSent, err = send(sendCtx, t.WorkspaceID, job)
	if rec.SpawnMayHaveBeenSent && errors.Is(err, ErrNotSent) {
		return rec, public.ErrOutcomeUnknown
	}
	if rec.SpawnMayHaveBeenSent && (err == nil || errors.Is(err, public.ErrStartFailed)) {
		access := shared.ForwardAccess{Tenant: t.TenantID, Principal: t.Initiator, Scope: command.Scope, Revision: command.AccessRevision}
		sendDeadline, _ := sendCtx.Deadline()
		expires := time.UnixMilli(job.ExpiresAt)
		remaining := min(time.Until(sendDeadline), expires.Sub(s.now()))
		checkCtx, stop := context.WithTimeout(context.WithoutCancel(sendCtx), remaining)
		defer stop()
		targetObj := shared.OperationTarget{Workspace: t.WorkspaceID, Route: target, Execution: t.ID, ProcessBoot: t.BootSequence}
		current, checkErr := s.checkLinkRecord(checkCtx, access, targetObj)
		if checkErr != nil || !t.SameAttempt(current.Execution) || checkCtx.Err() != nil || !s.now().Before(expires) {
			return rec, public.ErrOutcomeUnknown
		}
		if err == nil {
			current = s.ConfirmStarted(checkCtx, current, target)
		}
		rec = current
	}
	return rec, err
}

// PrepareForwardedSpawn checks PostgreSQL authority outside Redis, then consumes
// the single Redis spawn claim on the holder before sending to the daemon.
func (s *Service) PrepareForwardedSpawn(ctx context.Context, job shared.ForwardedSpawn, workspace public.WorkspaceID, target shared.Route, holder Boot) (SpawnRequest, error) {
	if !s.TerminalsEnabled() {
		return SpawnRequest{}, ErrNotConnected
	}
	id := job.ExecutionID
	initial, err := s.GetTerminalRecord(ctx, job.TenantID, workspace, id)
	if err != nil {
		return SpawnRequest{}, forwardedSpawnError(err)
	}
	expires := time.UnixMilli(job.ExpiresAt)
	if !availableForForward(initial, workspace, target) || !holder.supportsMode(job.Command.TTY) || !expires.After(s.Now()) {
		return SpawnRequest{}, ErrNotConnected
	}
	command := job.Command
	if validateLaunch(LaunchInput{
		TenantID: job.TenantID, ExecutionID: id, WorkspaceID: workspace,
		Timeout: time.Duration(command.TimeoutNanos), Script: command.Script,
		Dir: command.Dir, Directories: command.Directories, Env: command.Env,
	}) != nil {
		return SpawnRequest{}, ErrCommandUnreadable
	}
	if !MatchesSpawnActor(initial.Execution, command, job.ClientStart) {
		return SpawnRequest{}, ErrNotConnected
	}
	if err = s.claimForwardedSpawn(ctx, initial, target, command, expires); err != nil {
		return SpawnRequest{}, forwardedSpawnError(err)
	}
	return SpawnRequest{
		Epoch: target.Epoch, CredentialID: target.Credential, BootSequence: target.Start,
		TenantID: job.TenantID, WorkspaceID: workspace, ExecutionID: id, SpawnCommand: command,
	}, nil
}

func (s *Service) claimForwardedSpawn(ctx context.Context, initial TerminalRecord, target shared.Route, command shared.SpawnCommand, expires time.Time) error {
	t := initial.Execution
	err := s.WithLockedActiveWorkspace(ctx, t.TenantID, t.WorkspaceID, command.Scope, func(txCtx context.Context, tx db.Tx, record domain.Registration) error {
		if err := s.lockDispatch(txCtx, tx, record, target); err != nil {
			return err
		}
		access := shared.ForwardAccess{Tenant: t.TenantID, Principal: command.Initiator, Scope: command.Scope, Revision: command.AccessRevision}
		if err := s.CheckForwardAccess(txCtx, tx, record, access); err != nil {
			if hasCode(err, public.CodeNotFound) {
				return ErrSpawnClaimDenied
			}
			return err
		}
		if !expires.After(s.Now()) {
			return ErrNotConnected
		}
		return nil
	})
	if err != nil {
		if hasCode(err, authctx.CodeForbidden) {
			return ErrSpawnClaimDenied
		}
		return err
	}
	_, err = s.terminals.Claim(ctx, t.TenantID, t.WorkspaceID, t.ID, target.Credential, target.Start, target.Epoch, command.AccessRevision)
	if err != nil {
		if errors.Is(err, ErrTerminalBindingMismatch) || errors.Is(err, ErrTerminalExpired) || errors.Is(err, ErrTerminalNotFound) || errors.Is(err, ErrTerminalAlreadyClaimed) {
			return ErrNotConnected
		}
		return terminalStoreError(err)
	}
	return nil
}

func forwardedSpawnError(err error) error {
	if errors.Is(err, ErrNotSent) || hasCode(err, public.CodeNotFound) || hasCode(err, public.CodeCredentialRevoked) || hasCode(err, authctx.CodeForbidden) {
		return ErrNotConnected
	}
	return err
}

func availableForForward(rec TerminalRecord, w public.WorkspaceID, target shared.Route) bool {
	t := rec.Execution
	return target.ValidForward() && rec.State == TerminalRegistered && t.WorkspaceID == w &&
		!t.SpawnMayHaveBeenSent && t.Result == nil && t.AccessRevokedAt == nil &&
		target.MatchesRun(t.CredentialID, t.BootSequence)
}
