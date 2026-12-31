package spi

import (
	"context"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// MemberRemovalHook runs inside the active tenant transaction that removes a tenant membership
// (RemoveMember, LeaveTenant, and DeleteMyAccount) while holding the public.iam_tenants row lock.
// Hooks must reuse tx without opening a second database connection or performing external I/O, and
// any table locks acquired inside a hook must follow public.iam_tenants in lock order. Returning an
// error rolls back the membership removal.
type MemberRemovalHook func(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, userID iampub.UserID) error

// MemberAccessRevocationHook revokes a member's bindings under the tenant lock.
// sharedOnly is false on removal and true on loss of workspace management permission.
// Reuse tx without external I/O. An error aborts the transaction; the returned
// notification runs only after the transaction commits.
type MemberAccessRevocationHook func(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, userID iampub.UserID, sharedOnly bool) (PostCommitFunc, error)

// MembershipGuard checks live role permissions in the caller's tenant transaction.
// Both checks require a visible tenant, an active member and a nonempty permission.
// Callers must enforce credential scopes separately.
type MembershipGuard interface {
	// HasMemberPermissionTx checks the requested permission without locking the tenant.
	HasMemberPermissionTx(ctx context.Context, r db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error)
	// LockMemberForPermissionTx locks the tenant row before reading the member. Call it before
	// locking peer-domain rows to preserve the lock order used by MemberRemovalHook.
	LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error)
}

// TenantLifecycleTxReader reads a tenant's authoritative lifecycle state inside a peer domain's
// active tenant-scoped transaction (after acquiring the shared tenant lifecycle advisory lock),
// avoiding nested transactions or same-pool connection checkouts.
type TenantLifecycleTxReader interface {
	// GetTenantLifecycleStateTx returns the live lifecycle snapshot for tenantID on r.
	// When tenantID does not exist, it returns a snapshot with Found=false and a nil error.
	GetTenantLifecycleStateTx(ctx context.Context, r db.Reader, tenantID iampub.TenantID) (iampub.TenantLifecycleState, error)
}
