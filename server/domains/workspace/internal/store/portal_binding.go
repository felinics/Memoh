package store

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

type PortalBindingRows struct {
	Enrollment PortalEnrollment
	Approval   PortalApproval
}

// LockPortalBinding locks the issuer first, as do browser decisions and cancellations.
func (s *Store) LockPortalBinding(ctx context.Context, tx db.Tx, tenant, enrollment uuid.UUID) (PortalBindingRows, error) {
	e, err := s.LockPortalEnrollment(ctx, tx, tenant, enrollment)
	if err != nil {
		return PortalBindingRows{}, err
	}
	a, err := s.LockPortalApproval(ctx, tx, tenant, enrollment)
	return PortalBindingRows{Enrollment: e, Approval: a}, err
}

func (s *Store) LockPortalRegistrations(ctx context.Context, tx db.Tx, tenant uuid.UUID, ids []uuid.UUID) ([]domain.Registration, error) {
	rows, err := s.q.LockPortalRegistrations(ctx, raw.UnwrapTx(tx), sqlcgen.LockPortalRegistrationsParams{TenantID: tenant, Ids: ids})
	if err != nil {
		return nil, translateError(err)
	}
	if len(rows) != len(ids) {
		return nil, public.ErrNotFound()
	}
	out := make([]domain.Registration, len(rows))
	for i, row := range rows {
		out[i] = toRegistration(row)
	}
	return out, nil
}

func (s *Store) BindPortal(ctx context.Context, tx db.Tx, p spi.PortalApproval, session uuid.UUID) (time.Time, error) {
	qtx := raw.UnwrapTx(tx)
	_, err := s.q.BindPortalEnrollment(ctx, qtx, sqlcgen.BindPortalEnrollmentParams{
		TenantID: p.TenantID.UUID(), EnrollmentID: p.EnrollmentID, AttemptID: p.AttemptID, ClaimedAt: p.ClaimedAt,
	})
	if err != nil {
		return time.Time{}, translateError(err)
	}
	row, err := s.q.MarkPortalApprovalClaimed(ctx, qtx, sqlcgen.MarkPortalApprovalClaimedParams{
		TenantID: p.TenantID.UUID(), EnrollmentID: p.EnrollmentID, AttemptID: p.AttemptID,
		NativeSessionID: session, WorkspaceCredentialID: p.CredentialID,
	})
	if err != nil {
		return time.Time{}, translateError(err)
	}
	if row.ConfirmExpiresAt == nil || !row.ConfirmExpiresAt.Equal(p.ClaimedAt.Add(5*time.Minute)) {
		return time.Time{}, public.ErrNotFound()
	}
	return *row.ConfirmExpiresAt, nil
}

func (s *Store) CompletePortal(ctx context.Context, tx db.Tx, c spi.PortalCompletion) (time.Time, error) {
	at, err := s.q.CompletePortalApproval(ctx, raw.UnwrapTx(tx), sqlcgen.CompletePortalApprovalParams{
		TenantID: c.TenantID.UUID(), EnrollmentID: c.EnrollmentID, NativeSessionID: c.SessionID.UUID(),
		WorkspaceID: c.WorkspaceID, WorkspaceCredentialID: c.CredentialID,
	})
	if err != nil {
		return time.Time{}, translateError(err)
	}
	if at == nil {
		return time.Time{}, public.ErrNotFound()
	}
	return *at, nil
}

func (s *Store) ExpirePendingBinding(ctx context.Context, tx db.Tx, c spi.PortalCompletion) error {
	qtx := raw.UnwrapTx(tx)
	changed, err := s.q.ExpireNewSessionPortalApproval(ctx, qtx, sqlcgen.ExpireNewSessionPortalApprovalParams{
		TenantID: c.TenantID.UUID(), EnrollmentID: c.EnrollmentID, NativeSessionID: c.SessionID.UUID(),
		WorkspaceID: c.WorkspaceID, WorkspaceCredentialID: c.CredentialID,
	})
	if err != nil {
		return translateError(err)
	}
	if changed != 1 {
		return public.ErrNotFound()
	}
	// A registration that has since been administered must not be deleted.
	_, err = s.q.DeleteUnconfirmedWorkspace(ctx, qtx, sqlcgen.DeleteUnconfirmedWorkspaceParams{
		TenantID: c.TenantID.UUID(), EnrollmentID: c.EnrollmentID, NativeSessionID: c.SessionID.UUID(), WorkspaceID: c.WorkspaceID,
	})
	return translateError(err)
}
