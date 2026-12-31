package registry

import (
	"context"
	"errors"
	"log/slog"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// TransferWorkspaceScopeInput transfers a workspace between user-private and tenant-shared ownership.
type TransferWorkspaceScopeInput struct {
	WorkspaceID public.WorkspaceID
	TargetScope domain.OwnerScope
}

// TransferWorkspaceScope switches a workspace between user-private and tenant-shared ownership,
// advancing AccessRevision whenever the scope or owner changes.
func (s *Service) TransferWorkspaceScope(ctx context.Context, in TransferWorkspaceScopeInput) (domain.WorkspaceInfo, error) {
	var empty domain.WorkspaceInfo
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return empty, err
	}
	caller, err := shared.PersonalCaller(ctx, ac.TenantID)
	if err != nil {
		return empty, err
	}
	if !in.TargetScope.Valid() {
		return empty, apperr.FieldError(public.CodeInvalidInput, "invalid target_scope", "target_scope", apperr.ViolationInvalidEnum, "target_scope must be user or tenant")
	}
	var targetOwnerID uuid.UUID
	if in.TargetScope == domain.OwnerScopeUser {
		targetOwnerID = caller.MemberID
	}
	return s.changeRegistration(ctx, ac.TenantID, func(c context.Context, tx db.Tx) (domain.Registration, error) {
		return s.LockForScopeTransfer(c, tx, ac.TenantID, in.WorkspaceID, caller)
	}, func(record *domain.Registration) error {
		return record.TransferScope(in.TargetScope, targetOwnerID)
	})
}

// ChangeWorkspace serializes registration changes with membership changes
// and binding writes. A revoked binding stays revoked after enabling.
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
	return s.changeRegistration(ctx, ac.TenantID, func(c context.Context, tx db.Tx) (domain.Registration, error) {
		return s.LockForChange(c, tx, ac.TenantID, id, caller)
	}, func(record *domain.Registration) error {
		return record.Apply(change, name)
	})
}

// A change of ownership or deletion invalidates the binding even when the
// creator would still be authorized to create a new one.
func (s *Service) changeRegistration(ctx context.Context, tenant uuid.UUID,
	lock func(context.Context, db.Tx) (domain.Registration, error),
	apply func(*domain.Registration) error,
) (domain.WorkspaceInfo, error) {
	var saved domain.Registration
	var revoked domain.WorkspaceCredential
	err := s.WriteTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		// Discard the notification from any rolled-back attempt.
		revoked = domain.WorkspaceCredential{}
		record, e := lock(c, tx)
		if e != nil {
			return e
		}
		previous := record
		if e = apply(&record); e != nil {
			return e
		}
		if record == previous {
			saved = record
			return nil
		}
		if record.Lifecycle == domain.Deleted || record.OwnerScope != previous.OwnerScope || record.OwnerUserID != previous.OwnerUserID {
			if s.credentials == nil {
				return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace revocation unavailable")
			}
			revoked, e = s.credentials.RevokeForWorkspaceChangeTx(c, tx, record)
			if e != nil {
				return e
			}
		}
		saved, e = s.Store.UpdateRegistration(c, tx, record)
		return e
	})
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	if !revoked.ID.IsZero() {
		// Durable revocation is authoritative. Remote holders also poll for it;
		// a missed hint must not invite replaying a committed lifecycle change.
		if err = s.credentials.NotifyRevocation(ctx, revoked); err != nil {
			s.Logger.WarnContext(ctx, "workspace_revocation_notification_failed", slog.String("workspace_id", saved.ID.String()))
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
