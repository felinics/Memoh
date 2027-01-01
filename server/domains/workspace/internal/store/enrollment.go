package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	// EnrollmentStatusPending indicates an unredeemed, unexpired enrollment token.
	EnrollmentStatusPending = "pending"
	// EnrollmentStatusRedeemed indicates an enrollment token exchanged for a workspace credential.
	EnrollmentStatusRedeemed = "redeemed"
	// EnrollmentStatusExpired is derived from the database clock when unredeemed past expires_at.
	EnrollmentStatusExpired = "expired"

	gucEnrollmentDigest       = "app.workspace_enrollment_sha256"
	enrollmentTTL             = 15 * time.Minute
	enrollmentReceiptWindow   = 24 * time.Hour
	maxActiveEnrollments      = 100
	enrollmentPruneBatchLimit = 50
)

// Enrollment represents a single one-time workspace enrollment token record and its derived status.
type Enrollment struct {
	ID               uuid.UUID
	TenantID         uuid.UUID
	TokenPrefix      string
	Environment      string
	DisplayName      string
	OwnerScope       domain.OwnerScope
	CreatedByActorID uuid.UUID
	CreatedAt        time.Time
	ExpiresAt        time.Time
	RedeemedAt       *time.Time
	WorkspaceID      uuid.UUID
	WorkspaceName    string
	Status           string
}

// CreateEnrollment serializes creation per tenant, prunes expired rows in bounded batches,
// enforces the in-flight cap, and inserts an enrollment row using the database clock.
func (s *Store) CreateEnrollment(ctx context.Context, tx db.Tx, e Enrollment, digest []byte) (Enrollment, error) {
	return s.issueEnrollment(ctx, tx, e, digest, uuid.Nil())
}

func (s *Store) issueEnrollment(ctx context.Context, tx db.Tx, e Enrollment, digest []byte, browser uuid.UUID) (Enrollment, error) {
	conn := raw.UnwrapTx(tx)
	if err := s.q.LockEnrollmentTenant(ctx, conn, e.TenantID.String()); err != nil {
		return Enrollment{}, translateError(err)
	}
	dbNow, err := s.q.GetEnrollmentDBClock(ctx, conn)
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	if _, err = s.q.PruneExpiredEnrollments(ctx, conn, sqlcgen.PruneExpiredEnrollmentsParams{
		TenantID:   e.TenantID,
		Before:     dbNow.Add(-enrollmentReceiptWindow),
		BatchLimit: enrollmentPruneBatchLimit,
	}); err != nil {
		return Enrollment{}, translateError(err)
	}
	if browser != uuid.Nil() {
		if err = s.replaceIssuedPortal(ctx, tx, e, browser); err != nil {
			return Enrollment{}, err
		}
	}
	active, err := s.q.CountActiveEnrollments(ctx, conn, sqlcgen.CountActiveEnrollmentsParams{TenantID: e.TenantID, DbNow: dbNow})
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	if err = checkEnrollmentCapacity(active, maxActiveEnrollments); err != nil {
		return Enrollment{}, err
	}
	if browser != uuid.Nil() {
		row, insertErr := s.q.InsertPortalEnrollment(ctx, conn, sqlcgen.InsertPortalEnrollmentParams{
			ID: e.ID, TenantID: e.TenantID, TokenSha256: digest, TokenPrefix: e.TokenPrefix,
			Environment: e.Environment, DisplayName: e.DisplayName, OwnerScope: string(e.OwnerScope),
			CreatedByActorID: e.CreatedByActorID, InitiatorBrowserSessionID: browser,
		})
		if insertErr != nil {
			return Enrollment{}, translateError(insertErr)
		}
		e.CreatedAt, e.ExpiresAt = row.CreatedAt, row.ExpiresAt
		return e, nil
	}
	ownerScope := e.OwnerScope
	if ownerScope == "" {
		ownerScope = domain.OwnerScopeUser
	}
	row, err := s.q.InsertEnrollment(ctx, conn, sqlcgen.InsertEnrollmentParams{
		ID:               e.ID,
		TenantID:         e.TenantID,
		TokenSha256:      bytes.Clone(digest),
		TokenPrefix:      e.TokenPrefix,
		Environment:      e.Environment,
		DisplayName:      e.DisplayName,
		OwnerScope:       string(ownerScope),
		CreatedByActorID: e.CreatedByActorID,
		CreatedAt:        dbNow,
		ExpiresAt:        dbNow.Add(enrollmentTTL),
	})
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	return toEnrollment(row, "", dbNow), nil
}

// GetEnrollment reads an enrollment record by tenant and ID, deriving status from the DB clock.
func (s *Store) GetEnrollment(ctx context.Context, r db.Reader, tenant, id uuid.UUID) (Enrollment, error) {
	conn := raw.UnwrapReader(r)
	row, err := s.q.GetEnrollmentByID(ctx, conn, sqlcgen.GetEnrollmentByIDParams{
		TenantID: tenant,
		ID:       id,
	})
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	dbNow, err := s.q.GetEnrollmentDBClock(ctx, conn)
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	return materializeEnrollment(sqlcgen.InsertEnrollmentRow{
		ID:               row.ID,
		TenantID:         row.TenantID,
		TokenPrefix:      row.TokenPrefix,
		Environment:      row.Environment,
		DisplayName:      row.DisplayName,
		OwnerScope:       row.OwnerScope,
		CreatedByActorID: row.CreatedByActorID,
		CreatedAt:        row.CreatedAt,
		ExpiresAt:        row.ExpiresAt,
		RedeemedAt:       row.RedeemedAt,
		WorkspaceID:      row.WorkspaceID,
	}, row.WorkspaceName, dbNow)
}

// FindEnrollmentByDigest locates an enrollment token globally without knowing its tenant first.
func (s *Store) FindEnrollmentByDigest(ctx context.Context, r db.GlobalReader, digest []byte) (Enrollment, error) {
	var found Enrollment
	err := db.WithScopedGUC(ctx, r, gucEnrollmentDigest, hex.EncodeToString(digest), func(scopeCtx context.Context) error {
		conn := raw.UnwrapActiveGlobalTx(r)
		row, err := s.q.FindEnrollmentByDigest(scopeCtx, conn, digest)
		if err != nil {
			return translateError(err)
		}
		dbNow, err := s.q.GetEnrollmentDBClock(scopeCtx, conn)
		if err != nil {
			return translateError(err)
		}
		found = toEnrollment(sqlcgen.InsertEnrollmentRow(row), "", dbNow)
		return nil
	})
	return found, err
}

// LockEnrollmentForRedeem locks the enrollment row inside its tenant transaction and computes status from the DB clock.
func (s *Store) LockEnrollmentForRedeem(ctx context.Context, tx db.Tx, tenant, id uuid.UUID) (Enrollment, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.LockEnrollmentForRedeem(ctx, conn, sqlcgen.LockEnrollmentForRedeemParams{
		TenantID: tenant,
		ID:       id,
	})
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	dbNow, err := s.q.GetEnrollmentDBClock(ctx, conn)
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	return toEnrollment(sqlcgen.InsertEnrollmentRow(row), "", dbNow), nil
}

// RedeemEnrollment atomically marks an active enrollment row as redeemed and links its workspace ID.
func (s *Store) RedeemEnrollment(ctx context.Context, tx db.Tx, tenant, id, workspaceID uuid.UUID) (Enrollment, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.RedeemEnrollment(ctx, conn, sqlcgen.RedeemEnrollmentParams{
		TenantID:    tenant,
		ID:          id,
		WorkspaceID: &workspaceID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Enrollment{}, apperr.New(apperr.KindConflict, public.CodeConflict, "connect token is already used or expired")
	}
	if err != nil {
		return Enrollment{}, translateError(err)
	}
	return toEnrollment(sqlcgen.InsertEnrollmentRow(row), "", row.ExpiresAt), nil
}

func materializeEnrollment(row sqlcgen.InsertEnrollmentRow, workspaceName string, dbNow time.Time) (Enrollment, error) {
	if row.RedeemedAt == nil {
		if !dbNow.Before(row.ExpiresAt.Add(enrollmentReceiptWindow)) {
			return Enrollment{}, public.ErrNotFound()
		}
	} else if !dbNow.Before(row.RedeemedAt.Add(enrollmentReceiptWindow)) {
		return Enrollment{}, public.ErrNotFound()
	}
	return toEnrollment(row, workspaceName, dbNow), nil
}

func toEnrollment(row sqlcgen.InsertEnrollmentRow, workspaceName string, dbNow time.Time) Enrollment {
	e := Enrollment{
		ID:               row.ID,
		TenantID:         row.TenantID,
		TokenPrefix:      row.TokenPrefix,
		Environment:      row.Environment,
		DisplayName:      row.DisplayName,
		OwnerScope:       domain.OwnerScope(row.OwnerScope),
		CreatedByActorID: row.CreatedByActorID,
		CreatedAt:        row.CreatedAt.UTC(),
		ExpiresAt:        row.ExpiresAt.UTC(),
		RedeemedAt:       row.RedeemedAt,
		WorkspaceName:    workspaceName,
		Status:           EnrollmentStatusPending,
	}
	if row.WorkspaceID != nil {
		e.WorkspaceID = *row.WorkspaceID
	}
	switch {
	case row.RedeemedAt != nil:
		e.Status = EnrollmentStatusRedeemed
	case !dbNow.Before(row.ExpiresAt):
		e.Status = EnrollmentStatusExpired
	}
	return e
}
