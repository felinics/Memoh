package spi

import (
	"context"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// MemberRemovalHook runs inside the active tenant transaction that removes a tenant membership
// (RemoveMember, LeaveTenant, and DeleteMyAccount) while holding the public.iam_tenants row lock.
// Hooks must reuse tx without opening a second database connection or performing external I/O, and
// any table locks acquired inside a hook must follow public.iam_tenants in lock order. Returning an
// error rolls back the membership removal.
type MemberRemovalHook func(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, userID iampub.UserID) error

// MembershipGuard serializes peer-domain grants and credentials with membership removal on the
// caller's active tenant transaction. LockMembersTx acquires the public.iam_tenants row lock first
// so callers that subsequently lock their own tables preserve a single lock order with
// MemberRemovalHook callbacks.
type MembershipGuard interface {
	// MemberAccessTx checks active membership and the current role in the given transaction.
	MemberAccessTx(ctx context.Context, r db.Reader, actor iampub.TenantActor) (iampub.MemberAccess, error)
	// LockMembersTx acquires the tenant row lock and checks active memberships for users.
	LockMembersTx(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, users ...iampub.UserID) (bool, error)
}

// TenantLifecycleTxReader reads a tenant's authoritative lifecycle state inside a peer domain's
// active tenant-scoped transaction (after acquiring the shared tenant lifecycle advisory lock),
// avoiding nested transactions or same-pool connection checkouts.
type TenantLifecycleTxReader interface {
	// GetTenantLifecycleStateTx returns the live lifecycle snapshot for tenantID on r.
	// When tenantID does not exist, it returns a snapshot with Found=false and a nil error.
	GetTenantLifecycleStateTx(ctx context.Context, r db.Reader, tenantID iampub.TenantID) (iampub.TenantLifecycleState, error)
}
