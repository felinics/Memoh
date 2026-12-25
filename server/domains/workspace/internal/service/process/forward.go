package process

import (
	"context"
	"errors"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Only the receiving holder can claim a forwarded attempt. A lost RPC reply
// does not authorize the caller to choose another connection.
func (s *Service) forward(ctx context.Context, t domain.Terminal, boot Boot, command shared.SpawnCommand) (domain.Terminal, error) {
	target := shared.Route{Holder: boot.Holder, Credential: boot.CredentialID, Start: boot.Sequence, Epoch: boot.Epoch}
	job, err := command.Seal(s.keyring, t.TenantID, t.ID, t.PTY, t.WorkspaceID, target)
	if err != nil {
		return t, ErrCommandUnreadable
	}
	sendCtx, cancel := context.WithTimeout(ctx, s.timing.Reply)
	defer cancel()
	t.SpawnMayHaveBeenSent, err = s.forwarder.ForwardSpawn(sendCtx, target, t.WorkspaceID, job)
	return t, err
}

// PrepareForwardedSpawn checks and claims a fresh request at the holder before sending. The
// credential, current epoch and terminal are checked in the same lock order as
// reconciliation. No database locks are held while the daemon answers.
func (s *Service) PrepareForwardedSpawn(ctx context.Context, job shared.ForwardedSpawn, workspace public.WorkspaceID, target shared.Route, supportsPTY bool) (SpawnRequest, error) {
	if err := s.Enabled(ctx, job.TenantID); err != nil {
		return SpawnRequest{}, err
	}
	id := domain.TerminalIDFromUUID(job.TerminalID)
	var size domain.PTYSize
	var command shared.SpawnCommand
	err := s.AccessTx(ctx, job.TenantID, func(txCtx context.Context, tx db.Tx) error {
		record, err := s.lockDispatch(txCtx, tx, job.TenantID, workspace, target)
		if err != nil {
			return err
		}
		t, err := s.Store.LockTerminal(txCtx, tx, job.TenantID, id)
		if err != nil {
			return err
		}
		if !time.UnixMilli(job.ExpiresAt).After(s.Now()) {
			return ErrNotConnected
		}
		size = t.PTY
		if size.Enabled() && !supportsPTY {
			return ErrNotConnected
		}
		if !availableForForward(t, workspace, target) {
			return ErrNotConnected
		}
		command, err = job.OpenCommand(s.keyring, size, workspace, target)
		if err != nil {
			return ErrCommandUnreadable
		}
		if s.CheckDispatch(txCtx, tx, record, command) != nil {
			return ErrNotConnected
		}
		_, err = s.Store.MarkSpawnSent(txCtx, tx, job.TenantID, id, target.Start)
		return err
	})
	if errors.Is(err, ErrNotSent) || hasCode(err, public.CodeNotFound) || hasCode(err, public.CodeCredentialRevoked) {
		return SpawnRequest{}, ErrNotConnected
	}
	if err != nil {
		return SpawnRequest{}, err
	}
	return SpawnRequest{Epoch: target.Epoch, CredentialID: target.Credential, TenantID: job.TenantID, WorkspaceID: workspace, TerminalID: id, BootSequence: target.Start, SpawnCommand: command, PTY: size}, nil
}

func availableForForward(t domain.Terminal, w public.WorkspaceID, target shared.Route) bool {
	return t.WorkspaceID == w && !t.SpawnMayHaveBeenSent && t.Result == nil && t.AccessRevokedAt == nil && !t.KillRequested && !t.UnresolvedReported &&
		t.BootSequence == target.Start && t.CredentialID == target.Credential
}
