// Package spi defines neutral service-provider extension interfaces for the IAM domain.
// Composition roots and external overlays plug into IAM through this package without
// importing IAM internal packages or introducing reverse dependencies.
package spi

import (
	"context"
	"slices"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// CreateTenantMiddleware wraps tenant creation (both signup initial tenant and explicit CreateTenant),
// executing read-only admission checks on scope with pre-fetched ownedTenantIDs within the active
// database transaction before invoking next.
type CreateTenantMiddleware func(ctx context.Context, scope db.ScopedReader, ownerUserID iampub.UserID, ownedTenantIDs []iampub.TenantID, next func(context.Context) error) error

// TransferOwnershipMiddleware wraps tenant ownership transfer from fromOwnerID to toOwnerID,
// executing read-only admission checks on scope with pre-fetched toOwnerTenantIDs within the active
// database transaction before invoking next.
type TransferOwnershipMiddleware func(ctx context.Context, scope db.ScopedReader, tenantID iampub.TenantID, fromOwnerID, toOwnerID iampub.UserID, toOwnerTenantIDs []iampub.TenantID, next func(context.Context) error) error

// DeleteTenantMiddleware wraps scheduled tenant deletion, executing read-only admission checks on r
// within the active tenant-scoped database transaction before invoking next.
type DeleteTenantMiddleware func(ctx context.Context, r db.Reader, tenantID iampub.TenantID, actorUserID iampub.UserID, next func(context.Context) error) error

// TenantAdmissionMiddlewares groups optional same-transaction read-only admission guards injected into IAM.
type TenantAdmissionMiddlewares struct {
	// CreateTenant wraps user tenant creation across signup and explicit CreateTenant flows.
	CreateTenant []CreateTenantMiddleware
	// TransferOwnership wraps ownership transfer validation.
	TransferOwnership []TransferOwnershipMiddleware
	// DeleteTenant wraps scheduled tenant deletion flows.
	DeleteTenant []DeleteTenantMiddleware
}

// MergeTenantAdmissionMiddlewares concatenates multiple middleware sets in registration order,
// discarding any nil middleware entries.
func MergeTenantAdmissionMiddlewares(sets ...TenantAdmissionMiddlewares) TenantAdmissionMiddlewares {
	var out TenantAdmissionMiddlewares
	for _, set := range sets {
		for _, mw := range set.CreateTenant {
			if mw != nil {
				out.CreateTenant = append(out.CreateTenant, mw)
			}
		}
		for _, mw := range set.TransferOwnership {
			if mw != nil {
				out.TransferOwnership = append(out.TransferOwnership, mw)
			}
		}
		for _, mw := range set.DeleteTenant {
			if mw != nil {
				out.DeleteTenant = append(out.DeleteTenant, mw)
			}
		}
	}
	return out
}

// RunCreateTenant invokes all registered CreateTenant middlewares in order around final
// using the caller's active transaction scope and pre-fetched ownedTenantIDs.
func (m TenantAdmissionMiddlewares) RunCreateTenant(
	ctx context.Context,
	scope db.ScopedReader,
	ownerUserID iampub.UserID,
	ownedTenantIDs []iampub.TenantID,
	final func(context.Context) error,
) error {
	next := final
	for _, mw := range slices.Backward(m.CreateTenant) {
		if mw == nil {
			continue
		}
		prev := next
		next = func(c context.Context) error {
			return mw(c, scope, ownerUserID, slices.Clone(ownedTenantIDs), prev)
		}
	}
	return next(ctx)
}

// RunTransferOwnership invokes all registered TransferOwnership middlewares in order around final
// using the caller's active transaction scope and pre-fetched toOwnerTenantIDs.
func (m TenantAdmissionMiddlewares) RunTransferOwnership(
	ctx context.Context,
	scope db.ScopedReader,
	tenantID iampub.TenantID,
	fromOwnerID, toOwnerID iampub.UserID,
	toOwnerTenantIDs []iampub.TenantID,
	final func(context.Context) error,
) error {
	next := final
	for _, mw := range slices.Backward(m.TransferOwnership) {
		if mw == nil {
			continue
		}
		prev := next
		next = func(c context.Context) error {
			return mw(c, scope, tenantID, fromOwnerID, toOwnerID, slices.Clone(toOwnerTenantIDs), prev)
		}
	}
	return next(ctx)
}

// RunDeleteTenant invokes all registered DeleteTenant middlewares in order around final
// using the caller's active tenant-scoped transaction reader r.
func (m TenantAdmissionMiddlewares) RunDeleteTenant(
	ctx context.Context,
	r db.Reader,
	tenantID iampub.TenantID,
	actorUserID iampub.UserID,
	final func(context.Context) error,
) error {
	next := final
	for _, mw := range slices.Backward(m.DeleteTenant) {
		if mw == nil {
			continue
		}
		prev := next
		next = func(c context.Context) error {
			return mw(c, r, tenantID, actorUserID, prev)
		}
	}
	return next(ctx)
}
