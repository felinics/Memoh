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

// CreateTeamMiddleware wraps team creation (both signup initial team and explicit CreateTeam),
// executing read-only admission checks on scope with pre-fetched ownedTeamIDs within the active
// database transaction before invoking next.
type CreateTeamMiddleware func(ctx context.Context, scope db.ScopedReader, ownerUserID iampub.UserID, ownedTeamIDs []iampub.TeamID, next func(context.Context) error) error

// TransferOwnershipMiddleware wraps team ownership transfer from fromOwnerID to toOwnerID,
// executing read-only admission checks on scope with pre-fetched toOwnerTeamIDs within the active
// database transaction before invoking next.
type TransferOwnershipMiddleware func(ctx context.Context, scope db.ScopedReader, teamID iampub.TeamID, fromOwnerID, toOwnerID iampub.UserID, toOwnerTeamIDs []iampub.TeamID, next func(context.Context) error) error

// DeleteTeamMiddleware wraps scheduled team deletion, executing read-only admission checks on r
// within the active team-scoped database transaction before invoking next.
type DeleteTeamMiddleware func(ctx context.Context, r db.Reader, teamID iampub.TeamID, actorUserID iampub.UserID, next func(context.Context) error) error

// TeamActiveChecker verifies inside a peer domain's active team-scoped transaction (after acquiring
// the shared team lifecycle advisory lock) whether teamID is active or pending deletion/deleted,
// avoiding nested transactions or same-pool connection checkouts.
type TeamActiveChecker interface {
	// IsTeamActiveTx reports whether teamID exists, is ACTIVE, is not suspended, and has no scheduled deletion timestamp on r.
	IsTeamActiveTx(ctx context.Context, r db.Reader, teamID iampub.TeamID) (bool, error)
	// IsTeamPendingDeletionOrDeletedTx reports whether teamID is missing, PENDING_DELETION, DELETED, or has a scheduled deletion timestamp on r.
	// Reversible administrative suspension on an ACTIVE team returns false.
	IsTeamPendingDeletionOrDeletedTx(ctx context.Context, r db.Reader, teamID iampub.TeamID) (bool, error)
}

// TeamAdmissionMiddlewares groups optional same-transaction read-only admission guards injected into IAM.
type TeamAdmissionMiddlewares struct {
	// CreateTeam wraps user team creation across signup and explicit CreateTeam flows.
	CreateTeam []CreateTeamMiddleware
	// TransferOwnership wraps ownership transfer validation.
	TransferOwnership []TransferOwnershipMiddleware
	// DeleteTeam wraps scheduled team deletion flows.
	DeleteTeam []DeleteTeamMiddleware
}

// MergeTeamAdmissionMiddlewares concatenates multiple middleware sets in registration order,
// discarding any nil middleware entries.
func MergeTeamAdmissionMiddlewares(sets ...TeamAdmissionMiddlewares) TeamAdmissionMiddlewares {
	var out TeamAdmissionMiddlewares
	for _, set := range sets {
		for _, mw := range set.CreateTeam {
			if mw != nil {
				out.CreateTeam = append(out.CreateTeam, mw)
			}
		}
		for _, mw := range set.TransferOwnership {
			if mw != nil {
				out.TransferOwnership = append(out.TransferOwnership, mw)
			}
		}
		for _, mw := range set.DeleteTeam {
			if mw != nil {
				out.DeleteTeam = append(out.DeleteTeam, mw)
			}
		}
	}
	return out
}

// RunCreateTeam invokes all registered CreateTeam middlewares in order around final
// using the caller's active transaction scope and pre-fetched ownedTeamIDs.
func (m TeamAdmissionMiddlewares) RunCreateTeam(
	ctx context.Context,
	scope db.ScopedReader,
	ownerUserID iampub.UserID,
	ownedTeamIDs []iampub.TeamID,
	final func(context.Context) error,
) error {
	next := final
	for _, mw := range slices.Backward(m.CreateTeam) {
		if mw == nil {
			continue
		}
		prev := next
		next = func(c context.Context) error {
			return mw(c, scope, ownerUserID, slices.Clone(ownedTeamIDs), prev)
		}
	}
	return next(ctx)
}

// RunTransferOwnership invokes all registered TransferOwnership middlewares in order around final
// using the caller's active transaction scope and pre-fetched toOwnerTeamIDs.
func (m TeamAdmissionMiddlewares) RunTransferOwnership(
	ctx context.Context,
	scope db.ScopedReader,
	teamID iampub.TeamID,
	fromOwnerID, toOwnerID iampub.UserID,
	toOwnerTeamIDs []iampub.TeamID,
	final func(context.Context) error,
) error {
	next := final
	for _, mw := range slices.Backward(m.TransferOwnership) {
		if mw == nil {
			continue
		}
		prev := next
		next = func(c context.Context) error {
			return mw(c, scope, teamID, fromOwnerID, toOwnerID, slices.Clone(toOwnerTeamIDs), prev)
		}
	}
	return next(ctx)
}

// RunDeleteTeam invokes all registered DeleteTeam middlewares in order around final
// using the caller's active team-scoped transaction reader r.
func (m TeamAdmissionMiddlewares) RunDeleteTeam(
	ctx context.Context,
	r db.Reader,
	teamID iampub.TeamID,
	actorUserID iampub.UserID,
	final func(context.Context) error,
) error {
	next := final
	for _, mw := range slices.Backward(m.DeleteTeam) {
		if mw == nil {
			continue
		}
		prev := next
		next = func(c context.Context) error {
			return mw(c, r, teamID, actorUserID, prev)
		}
	}
	return next(ctx)
}
