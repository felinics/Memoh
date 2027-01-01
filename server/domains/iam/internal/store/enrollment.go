package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// ExpiredConfirmation identifies a parent to recheck under lock.
type ExpiredConfirmation struct {
	UserID    public.UserID
	SessionID public.SessionID
}

// ExpiredConfirmationError never authenticates. Its IDs allow cleanup after the read ends.
type ExpiredConfirmationError ExpiredConfirmation

// EnrollmentSession contains only the facts needed to validate a locked parent.
type EnrollmentSession struct {
	domain.NativeSessionRecord
	Source string
}

// PendingConfirmation is present only for a newly minted, unconfirmed root.
type PendingConfirmation struct {
	iamspi.PortalCompletion
	ConfirmExpiresAt time.Time
	Live             bool
}

func (*ExpiredConfirmationError) Error() string { return "native session confirmation expired" }

func pendingResult(row sqlcgen.GetNativePendingConfirmationRow, err error) (*PendingConfirmation, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // Confirmed and reused sessions normally have no companion.
	}
	if err != nil {
		return nil, storeError(err, "failed to read pending native confirmation")
	}
	return &PendingConfirmation{
		TenantID: public.TenantIDFromUUID(row.LinkTenantID), UserID: public.UserIDFromUUID(row.UserID),
		SessionID: public.SessionIDFromUUID(row.SessionID), EnrollmentID: row.EnrollmentID,
		WorkspaceID: row.WorkspaceID, CredentialID: row.WorkspaceCredentialID,
		ConfirmExpiresAt: row.ConfirmExpiresAt, Live: row.Live,
	}, nil
}

func (s *Store) GetPendingConfirmation(ctx context.Context, r db.GlobalReader, id public.SessionID) (*PendingConfirmation, error) {
	return pendingResult(s.q.GetNativePendingConfirmation(ctx, raw.UnwrapGlobalReader(r), id.UUID()))
}

func (s *Store) DeletePendingConfirmation(ctx context.Context, tx db.GlobalTx, c iamspi.PortalCompletion) (*PendingConfirmation, error) {
	row, err := s.q.DeleteNativePendingConfirmation(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.DeleteNativePendingConfirmationParams{
		SessionID: c.SessionID.UUID(), UserID: c.UserID.UUID(), EnrollmentID: c.EnrollmentID,
	})
	return pendingResult(sqlcgen.GetNativePendingConfirmationRow(row), err)
}

func (s *Store) InsertPendingConfirmation(ctx context.Context, tx db.GlobalTx, c iamspi.PortalCompletion, deadline time.Time) error {
	return storeError(s.q.InsertNativePendingConfirmation(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.InsertNativePendingConfirmationParams{
		SessionID: c.SessionID.UUID(), UserID: c.UserID.UUID(), LinkTenantID: c.TenantID.UUID(),
		EnrollmentID: c.EnrollmentID, WorkspaceID: c.WorkspaceID, WorkspaceCredentialID: c.CredentialID,
		ConfirmExpiresAt: deadline,
	}), "failed to insert pending native confirmation")
}

func (s *Store) ListExpiredConfirmations(ctx context.Context, r db.GlobalReader) ([]ExpiredConfirmation, error) {
	rows, err := s.q.ListExpiredNativePendingConfirmations(ctx, raw.UnwrapGlobalReader(r))
	if err != nil {
		return nil, storeError(err, "failed to scan expired native confirmations")
	}
	out := make([]ExpiredConfirmation, len(rows))
	for i, row := range rows {
		out[i] = ExpiredConfirmation{UserID: public.UserIDFromUUID(row.UserID), SessionID: public.SessionIDFromUUID(row.SessionID)}
	}
	return out, nil
}

// LockUnconfirmedSession skips busy parents. A revoked parent can still need cleanup
// when an administrator revoked it without access to the companion table.
func (s *Store) LockUnconfirmedSession(ctx context.Context, tx db.GlobalTx, user public.UserID, id public.SessionID) (bool, *time.Time, error) {
	row, err := s.q.LockUnconfirmedNativeSession(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.LockUnconfirmedNativeSessionParams{
		SessionID: id.UUID(), UserID: user.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	return err == nil, row.RevokedAt, storeError(err, "failed to lock unconfirmed session")
}

func (s *Store) EnrollmentTime(ctx context.Context, r db.GlobalReader) (time.Time, error) {
	now, err := s.q.GetEnrollmentClaimTime(ctx, raw.UnwrapGlobalReader(r))
	return now.UTC(), storeError(err, "failed to read enrollment time")
}

func (s *Store) IsEnrollmentBrowserSession(ctx context.Context, r db.GlobalReader, user public.UserID, id public.SessionID) (bool, error) {
	row, err := s.q.GetEnrollmentBrowserSession(ctx, raw.UnwrapGlobalReader(r), sqlcgen.GetEnrollmentBrowserSessionParams{
		SessionID: id.UUID(), UserID: user.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && public.UserStatus(row.UserStatus) == public.UserActive, storeError(err, "failed to verify browser session")
}

func (s *Store) LockEnrollmentSessions(ctx context.Context, tx db.GlobalTx, a iamspi.PortalApproval) (map[public.SessionID]EnrollmentSession, error) {
	ids := []uuid.UUID{a.BrowserSessionID.UUID()}
	if !a.ExpectedReuseSessionID.IsZero() {
		ids = append(ids, a.ExpectedReuseSessionID.UUID())
	}
	rows, err := s.q.LockEnrollmentSessions(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.LockEnrollmentSessionsParams{UserID: a.UserID.UUID(), SessionIds: ids})
	if err != nil {
		return nil, storeError(err, "failed to lock enrollment sessions")
	}
	out := make(map[public.SessionID]EnrollmentSession, len(rows))
	for _, row := range rows {
		out[public.SessionIDFromUUID(row.ID)] = EnrollmentSession{
			Source: row.SessionSource,
			ID:     row.ID, UserID: public.UserIDFromUUID(row.UserID),
			ActiveTenantID: optionalTenantFromUUID(row.ActiveTenantID), LinkTenantID: optionalTenantFromUUID(row.LinkTenantID),
			ContextGeneration: row.ContextGeneration, ExpiresAt: row.ExpiresAt, AbsoluteExpiresAt: row.AbsoluteExpiresAt, RevokedAt: row.RevokedAt,
		}
	}
	return out, nil
}
