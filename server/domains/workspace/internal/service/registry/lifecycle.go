package registry

import (
	"context"
	"errors"
	"log/slog"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ChangeWorkspace serializes registration changes with membership changes
// and credential issuance. A revoked credential stays revoked after enabling.
func (s *Service) ChangeWorkspace(ctx context.Context, id public.WorkspaceID, change domain.Change, name string) (domain.WorkspaceInfo, error) {
	var empty domain.WorkspaceInfo
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return empty, err
	}
	caller, err := shared.SessionCaller(ctx, ac.TenantID)
	if err != nil {
		return empty, err
	}
	if err = s.Enabled(ctx, ac.TenantID); err != nil {
		return empty, err
	}
	var saved domain.Registration
	var revoked domain.WorkspaceCredential
	err = s.WriteTx(ctx, ac.TenantID, func(c context.Context, tx db.Tx) error {
		// Discard the notification from any rolled-back attempt.
		revoked = domain.WorkspaceCredential{}
		record, e := s.LockForChange(c, tx, ac.TenantID, id, caller)
		if e != nil {
			return e
		}
		previous := record
		if e = record.Apply(change, name); e != nil {
			return e
		}
		if change == domain.Delete {
			// Revoke unfinished processes even when there is no machine
			// credential. A stop request does not destroy the environment.
			if s.credentials == nil {
				return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace revocation unavailable")
			}
			revoked, e = s.credentials.RevokeForDeletionTx(c, tx, record)
			if e != nil {
				return e
			}
		}
		if record != previous {
			record, e = s.Store.UpdateRegistration(c, tx, record)
			if e != nil {
				return e
			}
		}
		saved = record
		return nil
	})
	if err != nil {
		return empty, err
	}
	if !revoked.ID.IsZero() {
		// Durable revocation is authoritative. Remote holders also poll for it;
		// a missed hint must not invite replaying a committed lifecycle change.
		if err = s.credentials.NotifyRevocation(ctx, revoked); err != nil {
			s.Logger.WarnContext(ctx, "workspace_revocation_notification_failed", slog.String("workspace_id", id.String()))
		}
	}
	return s.describeChange(ctx, saved)
}

// A committed change needs a registration, not a round trip to the holder.
// Use the same verified snapshots as the list, even for a single workspace.
func (s *Service) describeChange(ctx context.Context, saved domain.Registration) (domain.WorkspaceInfo, error) {
	if !s.canObserve(saved) {
		return workspaceInfo(saved), nil
	}
	targets := s.machines.Machines(ctx, saved.TenantID, []public.WorkspaceID{saved.ID})
	items, err := s.describePage(ctx, saved.TenantID, []domain.Registration{saved}, targets)
	if err == nil {
		if len(items) == 0 {
			return domain.WorkspaceInfo{}, public.ErrNotFound()
		}
		return items[0], nil
	}
	// Only a failed source query is optional, never a joined rollback error.
	// Discard the aborted snapshot and authorize delivery in a fresh transaction.
	_, joined := errors.AsType[interface {
		error
		Unwrap() []error
	}](err)
	if _, failed := errors.AsType[*routeLookupError](err); !failed || joined {
		return domain.WorkspaceInfo{}, err
	}
	current, err := s.readWorkspace(ctx, GetWorkspaceInput{TenantID: saved.TenantID, WorkspaceID: saved.ID})
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	return workspaceInfo(current), nil
}
