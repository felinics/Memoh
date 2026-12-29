// Package spi defines same-transaction composition-root contracts for the workspace domain.
package spi

import (
	"context"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// MemberReader checks one member in the caller's tenant transaction.
// The caller checks the original credential scope separately.
type MemberReader interface {
	// HasMemberPermissionTx checks the member's current role in a visible tenant.
	HasMemberPermissionTx(ctx context.Context, r db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error)
	// LockMemberForPermissionTx locks the tenant before checking the member's role.
	LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error)
}

// TenantReader also supplies tenant state for machine authentication.
type TenantReader interface {
	MemberReader
	// GetTenantByIDGlobal reads authoritative tenant lifecycle state by ID for credential checks.
	GetTenantByIDGlobal(ctx context.Context, tenantID iampub.TenantID) (iampub.Tenant, error)
}
