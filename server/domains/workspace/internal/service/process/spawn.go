package process

import (
	"cmp"
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const finalizeNotSentTimeout = 5 * time.Second

// ErrCommandUnreadable reports an invalid forwarded command.
var ErrCommandUnreadable = errors.New("workspace: invalid forwarded command")

// Timing bounds one daemon call and repeated writes under a stable ID.
type Timing struct {
	Reply      time.Duration
	WriteRetry time.Duration
}

func (t Timing) withDefaults() Timing {
	return Timing{Reply: cmp.Or(t.Reply, 10*time.Second), WriteRetry: cmp.Or(t.WriteRetry, 200*time.Millisecond)}
}

// Only the creating request owns this in-memory command. The send marker
// must commit before any transport can observe the command. No code clears it.
func (s *Service) dispatch(ctx context.Context, t domain.Terminal, boot Boot, command shared.SpawnCommand) (domain.Terminal, error) {
	if ctx.Err() != nil {
		return t, ErrNotSent
	}
	if boot.Holder != uuid.Nil() {
		return s.forward(ctx, t, boot, command)
	}
	t, send, err := s.claim(ctx, t, boot, command)
	if err != nil || !send {
		return t, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	defer cancel()
	if sendCtx.Err() != nil {
		return t, ErrNotSent
	}
	err = s.daemon.Spawn(sendCtx, SpawnRequest{Epoch: boot.Epoch, CredentialID: boot.CredentialID, TenantID: t.TenantID, WorkspaceID: t.WorkspaceID, TerminalID: t.ID, BootSequence: boot.Sequence, SpawnCommand: command, PTY: t.PTY})
	return t, err
}

// claim rechecks the route and cancellation under the same locks as revocation.
func (s *Service) claim(ctx context.Context, t domain.Terminal, boot Boot, command shared.SpawnCommand) (domain.Terminal, bool, error) {
	var send bool
	err := s.AccessTx(ctx, t.TenantID, func(txCtx context.Context, tx db.Tx) error {
		target := shared.Route{Credential: boot.CredentialID, Start: boot.Sequence, Epoch: boot.Epoch}
		current, err := s.lockDispatch(txCtx, tx, t.TenantID, t.WorkspaceID, target)
		if err != nil {
			return routeCredentialError(err)
		}
		if check := s.CheckDispatch(txCtx, tx, current, command); check != nil {
			return errors.Join(ErrNotSent, check)
		}
		stored, err := s.Store.LockTerminal(txCtx, tx, t.TenantID, t.ID)
		if err != nil {
			return err
		}
		if !sameAttempt(t, stored, boot) {
			return ErrBootChanged
		}
		t = stored
		if t.AccessRevokedAt != nil {
			return public.ErrAccessRevoked
		}
		if t.Result != nil {
			return nil
		}
		if t.KillRequested || t.SpawnMayHaveBeenSent || t.UnresolvedReported {
			return public.ErrOutcomeUnknown
		}
		t, err = s.Store.MarkSpawnSent(txCtx, tx, t.TenantID, t.ID, boot.Sequence)
		send = err == nil
		return err
	})
	return t, send, err
}

// Only the original caller has positive proof of a rejected send. A crash,
// timeout, scan, or missing confirmation can never supply this proof.
func (s *Service) finishNotSent(ctx context.Context, t domain.Terminal) (domain.Terminal, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeNotSentTimeout)
	defer cancel()
	var final domain.Terminal
	err := s.WriteTx(ctx, t.TenantID, func(txCtx context.Context, tx db.Tx) error {
		current, err := s.Store.LockTerminal(txCtx, tx, t.TenantID, t.ID)
		if err != nil {
			return err
		}
		if current.WorkspaceID != t.WorkspaceID || !current.CreatedAt.Equal(t.CreatedAt) || current.BootSequence != t.BootSequence {
			return public.ErrOutcomeUnknown
		}
		if current.SpawnMayHaveBeenSent != t.SpawnMayHaveBeenSent || current.Result != nil || current.UnresolvedReported || current.KillRequested {
			return public.ErrOutcomeUnknown
		}
		result := domain.TerminalResult{Result: domain.ResultStartFailed, FailureReason: "startup stopped before sending", FinishedAt: s.Now()}
		var changed bool
		final, changed, err = s.Store.FinalizeTerminal(txCtx, tx, t.TenantID, t.WorkspaceID, t.ID, "", result)
		if err != nil {
			return err
		}
		if !changed {
			return public.ErrOutcomeUnknown
		}
		return shared.PublishResult(txCtx, tx, s.events, final)
	})
	if err != nil {
		return t, err
	}
	return final, ErrNotSent
}

func (s *Service) finalizeUnsent(ctx context.Context, tx db.Tx, terminal domain.Terminal, result domain.TerminalResult) (domain.Terminal, error) {
	result.FinishedAt = s.Now()
	final, err := s.Store.FinalizeUnsentSpawn(ctx, tx, terminal, result)
	if err != nil {
		return final, err
	}
	return final, shared.PublishResult(ctx, tx, s.events, final)
}

func hasCode(err error, code string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == code
}

func sameAttempt(t, stored domain.Terminal, boot Boot) bool {
	return stored.CredentialID == boot.CredentialID && stored.WorkspaceID == t.WorkspaceID && stored.CreatedAt.Equal(t.CreatedAt) && stored.BootSequence == boot.Sequence
}

// A dispatch is committed against one access revision and one live route.
// Both local and forwarded claims acquire the same locks before the terminal.
func (s *Service) lockDispatch(ctx context.Context, tx db.Tx, tenant uuid.UUID, workspace public.WorkspaceID, target shared.Route) (domain.Registration, error) {
	record, err := s.Store.LockRegistration(ctx, tx, tenant, workspace)
	if err != nil {
		return domain.Registration{}, err
	}
	if record.Provider != domain.UserMachine || record.Lifecycle != domain.Registered {
		return domain.Registration{}, ErrNotSent
	}
	bound, err := s.Store.LockCredential(ctx, tx, tenant, target.Credential)
	if err != nil {
		return domain.Registration{}, err
	}
	if bound != workspace {
		return domain.Registration{}, ErrNotConnected
	}
	valid, err := s.Store.LockSpawnTarget(ctx, tx, tenant, workspace, target.Start, target.Epoch)
	if err != nil {
		return domain.Registration{}, err
	}
	if !valid {
		return domain.Registration{}, ErrNotSent
	}
	return record, nil
}
