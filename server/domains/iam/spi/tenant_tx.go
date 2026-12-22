package spi

import (
	"context"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// TenantLifecycleTxReader reads a tenant's authoritative lifecycle state inside a peer domain's
// active tenant-scoped transaction (after acquiring the shared tenant lifecycle advisory lock),
// avoiding nested transactions or same-pool connection checkouts.
type TenantLifecycleTxReader interface {
	// GetTenantLifecycleStateTx returns the live lifecycle snapshot for tenantID on r.
	// When tenantID does not exist, it returns a snapshot with Found=false and a nil error.
	GetTenantLifecycleStateTx(ctx context.Context, r db.Reader, tenantID iampub.TenantID) (iampub.TenantLifecycleState, error)
}
