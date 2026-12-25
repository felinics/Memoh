// Package spi defines same-transaction composition-root contracts for the workspace domain.
package spi

import (
	"context"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// TenantReader provides tenant lookup and same-transaction membership guards required by
// workspace registration, access control, and credential authentication.
// Composition roots adapt IAM onto this port so workspace never imports iam/spi directly.
type TenantReader interface {
	// LockMembersTx acquires the tenant row lock on tx and verifies that every listed user
	// holds an active membership before workspace writes lock workspace tables.
	LockMembersTx(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, users ...iampub.UserID) (bool, error)
	// MemberAccessTx reads the actor's active membership, owner status, and role permissions on r.
	MemberAccessTx(ctx context.Context, r db.Reader, actor iampub.TenantActor) (iampub.MemberAccess, error)
	// GetTenantByIDGlobal reads authoritative tenant lifecycle state by ID for credential checks.
	GetTenantByIDGlobal(ctx context.Context, tenantID iampub.TenantID) (iampub.Tenant, error)
}

// MemberRemovalHook runs inside an active tenant transaction when a member leaves a tenant
// or deletes their account, revoking personal workspace credentials and removing received team grants.
// Hooks reuse tx without opening a second database connection or performing external I/O.
type MemberRemovalHook func(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, userID iampub.UserID) error
