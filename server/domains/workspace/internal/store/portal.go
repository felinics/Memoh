package store

import (
	"context"
	"encoding/hex"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const maxIssuedPortalPerUser = 5

// PortalEnrollment contains the locked issuer and exchange facts.
type (
	PortalEnrollment   sqlcgen.LockPortalEnrollmentRow
	PortalApproval     sqlcgen.LockPortalApprovalRow
	PortalClaimContext sqlcgen.GetPortalClaimContextRow
	PortalProjection   sqlcgen.GetPortalEnrollmentProjectionRow
	PortalProgress     sqlcgen.GetPortalEnrollmentProgressRow
	PortalIssuer       sqlcgen.FindPortalEnrollmentByDigestRow
	PortalSnapshot     sqlcgen.InsertPortalApprovalParams
	PortalKey          sqlcgen.ListExpiredPortalApprovalsRow
	PortalBrowser      sqlcgen.GetPortalEnrollmentProjectionParams
)

func (s *Store) GetPortalClaimContext(ctx context.Context, r db.Reader, tenant, id uuid.UUID) (PortalClaimContext, error) {
	row, err := s.q.GetPortalClaimContext(ctx, raw.UnwrapReader(r), sqlcgen.GetPortalClaimContextParams{TenantID: tenant, EnrollmentID: id})
	return PortalClaimContext(row), translateError(err)
}

func (s *Store) LockPortalEnrollment(ctx context.Context, tx db.Tx, tenant, id uuid.UUID) (PortalEnrollment, error) {
	row, err := s.q.LockPortalEnrollment(ctx, raw.UnwrapTx(tx), sqlcgen.LockPortalEnrollmentParams{TenantID: tenant, ID: id})
	return PortalEnrollment(row), translateError(err)
}

func (s *Store) LockPortalApproval(ctx context.Context, tx db.Tx, tenant, id uuid.UUID) (PortalApproval, error) {
	row, err := s.q.LockPortalApproval(ctx, raw.UnwrapTx(tx), sqlcgen.LockPortalApprovalParams{TenantID: tenant, EnrollmentID: id})
	return PortalApproval(row), translateError(err)
}

func (s *Store) CreatePortalEnrollment(ctx context.Context, tx db.Tx, e Enrollment, digest []byte, browser uuid.UUID) (Enrollment, error) {
	if browser == uuid.Nil() {
		return Enrollment{}, public.ErrNotFound()
	}
	return s.issueEnrollment(ctx, tx, e, digest, browser)
}

// Called under the same tenant advisory lock as legacy issuance. Cancel first so
// replacement still works at either cap. Any subsequent failure rolls this back.
func (s *Store) replaceIssuedPortal(ctx context.Context, tx db.Tx, e Enrollment, browser uuid.UUID) error {
	conn := raw.UnwrapTx(tx)
	if _, err := s.q.CancelPreviousPortalEnrollment(ctx, conn, sqlcgen.CancelPreviousPortalEnrollmentParams{
		TenantID: e.TenantID, CreatedByActorID: e.CreatedByActorID, InitiatorBrowserSessionID: browser,
	}); err != nil {
		return translateError(err)
	}
	count, err := s.q.CountActivePortalEnrollments(ctx, conn, sqlcgen.CountActivePortalEnrollmentsParams{
		TenantID: e.TenantID, CreatedByActorID: e.CreatedByActorID,
	})
	if err != nil {
		return translateError(err)
	}
	return checkEnrollmentCapacity(count, maxIssuedPortalPerUser)
}

func checkEnrollmentCapacity(active, limit int64) error {
	if active >= limit {
		return apperr.New(apperr.KindResourceExhausted, "", "too many active workspace connect tokens")
	}
	return nil
}

func (s *Store) FindPortalEnrollment(ctx context.Context, r db.GlobalReader, digest []byte) (PortalIssuer, error) {
	var issuer PortalIssuer
	err := db.WithScopedGUC(ctx, r, gucEnrollmentDigest, hex.EncodeToString(digest), func(c context.Context) error {
		row, err := s.q.FindPortalEnrollmentByDigest(c, raw.UnwrapActiveGlobalTx(r), digest)
		issuer = PortalIssuer(row)
		return translateError(err)
	})
	return issuer, err
}

// RedeemPortalEnrollment never writes a registration. Both timestamps derive
// from the same database clock reading after the enrollment row was locked.
func (s *Store) RedeemPortalEnrollment(ctx context.Context, tx db.Tx, digest []byte, scope string, snapshot PortalSnapshot) (time.Time, error) {
	conn := raw.UnwrapTx(tx)
	if _, err := s.q.RedeemPortalEnrollment(ctx, conn, sqlcgen.RedeemPortalEnrollmentParams{
		ID: snapshot.EnrollmentID, TenantID: snapshot.TenantID, TokenSha256: digest, OwnerScope: scope,
	}); err != nil {
		return time.Time{}, translateError(err)
	}
	row, err := s.q.InsertPortalApproval(ctx, conn, sqlcgen.InsertPortalApprovalParams(snapshot))
	if err != nil {
		// A constraint failure may contain the attempted device row.
		return time.Time{}, apperr.New(apperr.KindConflict, public.CodeConflict, "portal enrollment exchange failed")
	}
	return row.ApprovalExpiresAt, nil
}

func (s *Store) GetPortalProjection(ctx context.Context, r db.Reader, key PortalBrowser) (PortalProjection, error) {
	row, err := s.q.GetPortalEnrollmentProjection(ctx, raw.UnwrapReader(r), sqlcgen.GetPortalEnrollmentProjectionParams(key))
	return PortalProjection(row), translateError(err)
}

func (s *Store) CancelIssuedPortalEnrollment(ctx context.Context, tx db.Tx, key PortalBrowser) error {
	_, err := s.q.CancelIssuedPortalEnrollment(ctx, raw.UnwrapTx(tx), sqlcgen.CancelIssuedPortalEnrollmentParams{
		TenantID: key.TenantID, ID: key.EnrollmentID, CreatedByActorID: key.CreatedByActorID, InitiatorBrowserSessionID: key.InitiatorBrowserSessionID,
	})
	return translateError(err)
}

func (s *Store) CancelPortalApproval(ctx context.Context, tx db.Tx, key PortalBrowser) error {
	_, err := s.q.CancelPortalApproval(ctx, raw.UnwrapTx(tx), sqlcgen.CancelPortalApprovalParams{
		TenantID: key.TenantID, EnrollmentID: key.EnrollmentID, InitiatorBrowserSessionID: key.InitiatorBrowserSessionID,
	})
	return translateError(err)
}

func (s *Store) DecidePortalApproval(ctx context.Context, tx db.Tx, a PortalApproval, approve bool) error {
	_, err := s.q.DecidePortalApproval(ctx, raw.UnwrapTx(tx), sqlcgen.DecidePortalApprovalParams{
		Approve: approve, TenantID: a.TenantID, EnrollmentID: a.EnrollmentID, AttemptID: a.AttemptID,
		ReservedWorkspaceID: a.ReservedWorkspaceID, OwnerScope: a.OwnerScope, Revision: a.Revision,
		InitiatorBrowserSessionID: a.InitiatorBrowserSessionID,
	})
	return translateError(err)
}

func (s *Store) PortalProgressByProof(ctx context.Context, r db.GlobalReader, attempt uuid.UUID, digest []byte) (PortalProgress, error) {
	var progress PortalProgress
	err := db.WithScopedGUC(ctx, r, "app.portal_approval_poll_sha256", hex.EncodeToString(digest), func(c context.Context) error {
		row, err := s.q.GetPortalEnrollmentProgress(c, raw.UnwrapActiveGlobalTx(r), sqlcgen.GetPortalEnrollmentProgressParams{
			AttemptID: attempt, PollProofSha256: digest,
		})
		progress = PortalProgress(row)
		return translateError(err)
	})
	return progress, err
}

func (s *Store) CancelPortalByProof(ctx context.Context, tx db.Tx, key PortalProgress, attempt uuid.UUID, digest []byte) (string, error) {
	if _, err := s.LockPortalApproval(ctx, tx, key.TenantID, key.EnrollmentID); err != nil {
		return "", err
	}
	conn := raw.UnwrapTx(tx)
	if _, err := s.q.CancelPortalApprovalByProof(ctx, conn, sqlcgen.CancelPortalApprovalByProofParams{
		TenantID: key.TenantID, AttemptID: attempt, PollProofSha256: digest,
	}); err != nil {
		return "", translateError(err)
	}
	row, err := s.q.GetPortalEnrollmentProgress(ctx, conn, sqlcgen.GetPortalEnrollmentProgressParams{
		AttemptID: attempt, PollProofSha256: digest,
	})
	return row.State, translateError(err)
}

func (s *Store) ListExpiredPortalApprovals(ctx context.Context, r db.GlobalReader, limit int) ([]PortalKey, error) {
	rows, err := s.q.ListExpiredPortalApprovals(ctx, raw.UnwrapGlobalReader(r))
	if err != nil {
		return nil, translateError(err)
	}
	keys := make([]PortalKey, 0, len(rows))
	for _, row := range rows {
		if len(keys) >= limit {
			break
		}
		keys = append(keys, PortalKey(row))
	}
	return keys, nil
}

func (s *Store) ExpirePortalApproval(ctx context.Context, tx db.Tx, key PortalKey) error {
	_, err := s.q.ExpirePortalApproval(ctx, raw.UnwrapTx(tx), sqlcgen.ExpirePortalApprovalParams(key))
	return translateError(err)
}
