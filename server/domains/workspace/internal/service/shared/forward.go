package shared

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ForwardAccess binds a principal and its member to a registration revision.
// A key's issuer is not its principal. No bearer crosses servers.
type ForwardAccess struct {
	Tenant    uuid.UUID
	Principal uuid.UUID
	Scope     domain.Caller
	Revision  int64
}

// OperationTarget identifies one connection and, for process calls, the
// execution it serves.
type OperationTarget struct {
	Workspace   public.WorkspaceID
	Route       Route
	Execution   domain.ExecutionID
	ProcessBoot uint64
}

// ValidClientScope checks the shape of a bound session, not live membership.
func (a ForwardAccess) ValidClientScope() bool {
	return a.Scope.Session && a.valid()
}

// matchesRegistration compares the original scope with the locked registration.
// It does not check membership.
func (a ForwardAccess) matchesRegistration(record domain.Registration) bool {
	return a.valid() && a.Tenant == record.TenantID && a.Revision == record.AccessRevision
}

func (a ForwardAccess) valid() bool {
	return a.Tenant != uuid.Nil() && a.Principal != uuid.Nil() && a.Scope.MemberID != uuid.Nil() &&
		a.Revision >= 0 && (!a.Scope.Session || a.Scope.MemberID == a.Principal)
}

// ForwardAccessFor narrows the verified ingress identity before contacting a peer.
func (b *Base) ForwardAccessFor(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (ForwardAccess, error) {
	caller, actor, err := ExecutionActor(ctx, tenant)
	if err != nil {
		return ForwardAccess{}, err
	}
	record, err := b.ActiveRegistration(ctx, tenant, workspace, caller)
	if err != nil {
		return ForwardAccess{}, err
	}
	return ForwardAccess{Tenant: tenant, Principal: actor.ActorID, Scope: caller, Revision: record.AccessRevision}, nil
}

// CheckForwardAccess rechecks the sealed scope after further lock waits.
func (b *Base) CheckForwardAccess(ctx context.Context, tx db.Tx, record domain.Registration, access ForwardAccess) error {
	if !access.matchesRegistration(record) {
		return Forbidden()
	}
	return b.CheckMember(ctx, tx, record.TenantID, access.Scope)
}

// LockMachineTarget verifies the selected machine under the registration lock.
// A credential or route lock can outlast the caller's access to the workspace.
func (b *Base) LockMachineTarget(ctx context.Context, tx db.Tx, record domain.Registration, target Machine, access ForwardAccess) (bool, error) {
	if !target.Matches(record) {
		return false, public.ErrWorkspaceOffline
	}
	if !access.matchesRegistration(record) {
		return false, Forbidden()
	}
	if err := b.Store.LockSource(ctx, tx, record.TenantID, record.ID, target.Credential); err != nil {
		return false, err
	}
	active, err := b.Store.LockSpawnTarget(ctx, tx, record.TenantID, record.ID, target.Start, target.Epoch)
	if err != nil {
		return false, err
	}
	if err = b.CheckMember(ctx, tx, record.TenantID, access.Scope); err != nil {
		return false, err
	}
	return active, nil
}

func (t OperationTarget) valid(access ForwardAccess) bool {
	return access.valid() && !t.Workspace.IsZero() && t.Route.Valid() &&
		t.Execution.IsZero() == (t.ProcessBoot == 0)
}

// CheckOperation verifies PostgreSQL authority for member, registration,
// credential source, and accepted connection epoch without touching Redis.
func (b *Base) CheckOperation(ctx context.Context, access ForwardAccess, target OperationTarget) error {
	if !target.valid(access) {
		return Forbidden()
	}
	if err := b.Enabled(ctx, access.Tenant); err != nil {
		return err
	}
	return b.WithLockedActiveWorkspace(ctx, access.Tenant, target.Workspace, access.Scope, func(c context.Context, tx db.Tx, record domain.Registration) error {
		if err := b.Store.LockSource(c, tx, record.TenantID, record.ID, target.Route.Credential); err != nil {
			return err
		}
		active, err := b.Store.LockSpawnTarget(c, tx, record.TenantID, record.ID, target.Route.Start, target.Route.Epoch)
		if err != nil {
			return err
		}
		if err = b.Enabled(c, access.Tenant); err != nil {
			return err
		}
		if err = b.CheckForwardAccess(c, tx, record, access); err != nil {
			return err
		}
		if !active {
			// A new boot invalidates the run. Reconnecting the same boot
			// only makes the originally selected connection unavailable.
			if err = b.Store.CheckCurrentBoot(c, tx, record.TenantID, record.ID, target.Route.Start); err != nil {
				return err
			}
			return public.ErrWorkspaceOffline
		}
		return nil
	})
}
