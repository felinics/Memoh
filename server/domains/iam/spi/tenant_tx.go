package spi

import (
	"context"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// MemberRemoval runs in the tenant transaction that removes a membership.
// A failure rolls back removal. Hooks must not perform external I/O.
type MemberRemoval func(context.Context, db.Tx, iampub.TenantID, iampub.UserID) error

// MembershipGuard serializes grants with membership removal on the same transaction.
type MembershipGuard interface {
	// MemberAccessTx checks active membership and the current role in the given transaction.
	MemberAccessTx(context.Context, db.Reader, iampub.TenantActor) (iampub.MemberAccess, error)
	// LockMembersTx checks active memberships under the tenant lifecycle row lock.
	LockMembersTx(context.Context, db.Tx, iampub.TenantID, ...iampub.UserID) (bool, error)
}

// TenantLifecycleTxReader reads a tenant's authoritative lifecycle state inside a peer domain's
// active tenant-scoped transaction (after acquiring the shared tenant lifecycle advisory lock),
// avoiding nested transactions or same-pool connection checkouts.
type TenantLifecycleTxReader interface {
	// GetTenantLifecycleStateTx returns the live lifecycle snapshot for tenantID on r.
	// When tenantID does not exist, it returns a snapshot with Found=false and a nil error.
	GetTenantLifecycleStateTx(ctx context.Context, r db.Reader, tenantID iampub.TenantID) (iampub.TenantLifecycleState, error)
}
