package registry

import (
	"context"
	"errors"
	"slices"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func assignOwner(w *domain.Registration, ownership string, v domain.Visibility) error {
	switch ownership {
	case "", domain.Personal:
		if v.Viewer == nil {
			return shared.Forbidden()
		}
		w.Owner = v.Viewer
	case domain.Team:
		if !v.Team {
			return shared.Forbidden()
		}
	default:
		return apperr.FieldError(public.CodeInvalidInput, "invalid ownership", "ownership", apperr.ViolationInvalidEnum, "expected personal or tenant")
	}
	return nil
}

// SetWorkspaceAccess replaces a member's grant on a team workspace. Revocation remains
// possible after the member leaves and when the rollout is turned off.
func (s *Service) SetWorkspaceAccess(ctx context.Context, in AccessInput) error {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return err
	}
	if in.User == uuid.Nil() || in.User == ac.ActorID {
		return shared.Forbidden()
	}
	switch in.Access {
	case domain.ReadAccess, domain.WriteAccess, domain.ExecuteAccess, domain.WriteExecuteAccess, domain.NoAccess, domain.InheritAccess:
	default:
		return apperr.FieldError(public.CodeInvalidInput, "invalid access", "access", apperr.ViolationInvalidEnum, "expected none, inherit, read, write, execute or write_execute")
	}
	if in.Access != domain.NoAccess {
		if err = s.Enabled(ctx, ac.TenantID); err != nil {
			return err
		}
	}
	return s.WriteTx(ctx, ac.TenantID, func(c context.Context, tx db.Tx) error {
		// Check the grantor's current role after taking the same lock as removal.
		// A revoked grant does not require the recipient to still be a member.
		record, e := s.LockForManagement(c, tx, ac.TenantID, in.WorkspaceID)
		if e != nil {
			return e
		}
		if record.Owner != nil {
			return shared.Forbidden()
		}
		if in.Access != domain.NoAccess {
			if e = record.RequireActive(); e != nil {
				return e
			}
		}
		change, e := s.memberChange(c, tx, record, ac.ActorID, in)
		if e != nil {
			return e
		}
		return s.Store.SetWorkspaceAccess(c, tx, ac.TenantID, store.SetWorkspaceAccessInput{
			RestrictTeam: change.RestrictTeam,
			WorkspaceID:  change.WorkspaceID,
			User:         change.User,
			Access:       change.Access,
		})
	})
}

// Revocation only needs an explicit denial when it overrides a role default.
func (s *Service) memberChange(ctx context.Context, tx db.Tx, record domain.Registration, actor uuid.UUID, in AccessInput) (AccessInput, error) {
	tenant := record.TenantID
	target, e := s.MemberAccess(ctx, tx, tenant, in.User)
	if e != nil {
		return in, e
	}
	if target.Owner || (!target.Active && in.Access != domain.NoAccess) {
		return in, shared.Forbidden()
	}
	in.RestrictTeam, e = s.teamLimit(ctx, tx, record, actor, in, slices.Contains(target.Permissions, public.PermTeam))
	if e != nil {
		return in, e
	}
	if in.Access == domain.NoAccess && !in.RestrictTeam {
		in.Access = domain.InheritAccess
	}
	return in, nil
}

// Only the tenant owner can impose or lift an administrator ceiling. A
// temporary role downgrade must not let another administrator remove it.
func (s *Service) teamLimit(ctx context.Context, tx db.Tx, record domain.Registration, actor uuid.UUID, in AccessInput, team bool) (bool, error) {
	if !team {
		prior, err := s.Store.WorkspaceGrant(ctx, tx, record.TenantID, record.ID, in.User)
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound {
			return false, nil
		}
		if err != nil || !prior.RestrictTeam {
			return false, err
		}
	}
	manager, err := s.MemberAccess(ctx, tx, record.TenantID, actor)
	if err != nil {
		return false, err
	}
	if !manager.Active || !manager.Owner {
		return false, shared.Forbidden()
	}
	return true, nil
}
