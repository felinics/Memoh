package shared

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// VisibleRegistrationTx checks the member before reading the requested registration.
// Callers with access can still see disabled workspaces and their recent execution summaries.
func (b *Base) VisibleRegistrationTx(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	if err := b.CheckMember(ctx, r, tenant, caller); err != nil {
		return domain.Registration{}, err
	}
	registrations, err := b.credentialLockStore()
	if err != nil {
		return domain.Registration{}, err
	}
	record, err := registrations.GetWorkspace(ctx, r, tenant, id)
	if err != nil {
		return domain.Registration{}, err
	}
	if record.TenantID != tenant || record.ID != id {
		return domain.Registration{}, Forbidden()
	}
	if !record.VisibleTo(caller) {
		return domain.Registration{}, public.ErrNotFound()
	}
	return record, nil
}

// ActiveRegistrationTx also requires an active workspace for process operations.
func (b *Base) ActiveRegistrationTx(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	record, err := b.VisibleRegistrationTx(ctx, r, tenant, id, caller)
	if err != nil {
		return domain.Registration{}, err
	}
	if err = record.RequireActive(); err != nil {
		return domain.Registration{}, err
	}
	return record, nil
}

// ActiveRegistration opens a fresh snapshot without consulting a daemon.
func (b *Base) ActiveRegistration(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	if id.IsZero() {
		return domain.Registration{}, Forbidden()
	}
	var record domain.Registration
	err := b.AccessTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		var err error
		record, err = b.ActiveRegistrationTx(c, tx, tenant, id, caller)
		return err
	})
	if err != nil {
		return domain.Registration{}, err
	}
	return record, nil
}

// WithLockedActiveWorkspace locks the tenant before the registration. The caller
// rechecks the original member and revision after any subsequent lock waits.
func (b *Base) WithLockedActiveWorkspace(
	ctx context.Context, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller,
	fn func(context.Context, db.Tx, domain.Registration) error,
) error {
	return b.MemberTx(ctx, tenant, caller, func(c context.Context, tx db.Tx) error {
		record, err := b.lockRegistrationForMember(c, tx, tenant, id, caller)
		if err != nil {
			return err
		}
		if err = record.RequireActive(); err != nil {
			return err
		}
		return fn(c, tx, record)
	})
}

// LockForChange locks membership before the registration, then rechecks after waiting.
func (b *Base) LockForChange(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	if !caller.Session {
		return domain.Registration{}, Forbidden()
	}
	if err := b.lockMember(ctx, tx, tenant, caller); err != nil {
		return domain.Registration{}, err
	}
	return b.LockForManage(ctx, tx, tenant, id, caller)
}

// LockForManage requires the membership lock before locking the registration for workspace-level management writes
// that allow both login sessions and machine credentials (such as custom script updates).
func (b *Base) LockForManage(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	record, err := b.lockRegistrationForMember(ctx, tx, tenant, id, caller)
	if err != nil {
		return domain.Registration{}, err
	}
	if record.OwnerScope == domain.OwnerScopeTenant {
		if err = b.requireTenantManagerTx(ctx, tx, tenant, caller, true); err != nil {
			return domain.Registration{}, err
		}
	}
	return record, nil
}

// CheckTenantManageReadTx checks that a caller reading sensitive management metadata
// (such as session bindings) for a tenant-scoped workspace holds workspace:manage.
func (b *Base) CheckTenantManageReadTx(ctx context.Context, r db.Reader, tenant uuid.UUID, record domain.Registration, caller domain.Caller) error {
	if record.OwnerScope != domain.OwnerScopeTenant {
		return nil
	}
	if err := authctx.AuthorizeTenant(ctx, false, public.PermManage); err != nil {
		return Forbidden()
	}
	return b.CheckMemberPermission(ctx, r, tenant, caller, public.PermManage)
}

// LockForScopeTransfer requires a personal principal with both live permissions.
func (b *Base) LockForScopeTransfer(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	if caller.TenantKey {
		return domain.Registration{}, Forbidden()
	}
	if err := b.lockMember(ctx, tx, tenant, caller); err != nil {
		return domain.Registration{}, err
	}
	record, err := b.lockRegistrationForMember(ctx, tx, tenant, id, caller)
	if err != nil {
		return domain.Registration{}, err
	}
	if err = b.requireTenantManagerTx(ctx, tx, tenant, caller, true); err != nil {
		return domain.Registration{}, err
	}
	return record, nil
}

func (b *Base) requireTenantManagerTx(ctx context.Context, r db.Reader, tenant uuid.UUID, caller domain.Caller, allowMachine bool) error {
	if err := authctx.AuthorizeTenant(ctx, allowMachine, public.PermManage); err != nil {
		return Forbidden()
	}
	return b.CheckMemberPermission(ctx, r, tenant, caller, public.PermManage)
}

// The tenant lock serializes membership changes, but an account can still be
// suspended while waiting. Recheck before revealing lifecycle or route state.
func (b *Base) lockRegistrationForMember(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	registrations, err := b.credentialLockStore()
	if err != nil {
		return domain.Registration{}, err
	}
	record, err := registrations.LockRegistration(ctx, tx, tenant, id)
	if err != nil {
		return domain.Registration{}, err
	}
	if err = b.CheckMember(ctx, tx, tenant, caller); err != nil {
		return domain.Registration{}, err
	}
	if !record.VisibleTo(caller) {
		return domain.Registration{}, public.ErrNotFound()
	}
	return record, nil
}
