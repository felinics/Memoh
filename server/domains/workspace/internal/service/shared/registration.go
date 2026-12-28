package shared

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// VisibleRegistrationTx checks the member before reading the requested registration.
// Disabled workspaces still have a visible registration and execution history.
func (b *Base) VisibleRegistrationTx(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	if err := b.CheckMember(ctx, r, tenant, caller); err != nil {
		return domain.Registration{}, err
	}
	record, err := b.Store.GetWorkspace(ctx, r, tenant, id)
	if err != nil {
		return domain.Registration{}, err
	}
	if record.TenantID != tenant || record.ID != id {
		return domain.Registration{}, Forbidden()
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
	if err := b.Enabled(ctx, tenant); err != nil {
		return domain.Registration{}, err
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
	return b.lockRegistrationForMember(ctx, tx, tenant, id, caller)
}

// The tenant lock serializes membership changes, but an account can still be
// suspended while waiting. Recheck before revealing lifecycle or route state.
func (b *Base) lockRegistrationForMember(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, caller domain.Caller) (domain.Registration, error) {
	record, err := b.Store.LockRegistration(ctx, tx, tenant, id)
	if err != nil {
		return domain.Registration{}, err
	}
	if err = b.CheckMember(ctx, tx, tenant, caller); err != nil {
		return domain.Registration{}, err
	}
	return record, nil
}
