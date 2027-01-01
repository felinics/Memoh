package nativesession

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// CompleteWorkspaceEnrollment checks the route after releasing the preflight
// reader. Only the exact binding can consume the pending row in the write phase.
func (s *Service) CompleteWorkspaceEnrollment(ctx context.Context, c iamspi.PortalCompletion) (time.Time, error) {
	if s.portal == nil {
		return time.Time{}, shared.NotConfigured("portal enrollment")
	}
	if !validCompletion(c) {
		return time.Time{}, domain.TenantForbidden()
	}
	err := s.sessions.WithinGlobalRead(ctx, func(ctx context.Context, r db.GlobalReader) error {
		sess, found, err := s.store.GetNativeSessionSnapshot(ctx, r, c.SessionID)
		if err != nil {
			return err
		}
		if !found || sess.UserID != c.UserID || sess.LinkTenantID == nil || !sess.IsActiveAt(s.clock.Now()) {
			return domain.TenantForbidden()
		}
		c.TenantID = *sess.LinkTenantID
		p, err := s.store.GetPendingConfirmation(ctx, r, c.SessionID)
		if err != nil {
			return err
		}
		return checkCompletion(p, c)
	})
	if err != nil {
		return time.Time{}, err
	}
	at, err := s.portal.CheckPortalLink(ctx, c)
	if err != nil || !at.IsZero() {
		return at, err
	}
	err = s.sessions.WithinGlobal(ctx, func(ctx context.Context, tx db.GlobalTx) error {
		var txErr error
		at, txErr = s.completeTx(ctx, tx, c)
		return txErr
	})
	if err != nil {
		return time.Time{}, err
	}
	return at, nil
}

func validCompletion(c iamspi.PortalCompletion) bool {
	return !c.SessionID.IsZero() && !c.UserID.IsZero() && c.WorkspaceID != uuid.Nil() && c.CredentialID != uuid.Nil() && c.EnrollmentID != uuid.Nil()
}

func checkCompletion(p *store.PendingConfirmation, c iamspi.PortalCompletion) error {
	if p != nil && (!p.Live || p.PortalCompletion != c) {
		return confirmationRequired()
	}
	return nil
}

func (s *Service) completeTx(ctx context.Context, tx db.GlobalTx, c iamspi.PortalCompletion) (time.Time, error) {
	sess, err := s.lockActiveNativeSessionTx(ctx, tx, c.UserID, c.SessionID, 0, false, s.clock.Now())
	if err != nil {
		return time.Time{}, err
	}
	now, err := s.store.EnrollmentTime(ctx, tx)
	if err != nil {
		return time.Time{}, err
	}
	if sess.LinkTenantID == nil || *sess.LinkTenantID != c.TenantID || !now.Before(sess.ExpiresAt) || !now.Before(sess.AbsoluteExpiresAt) {
		return time.Time{}, domain.TenantForbidden()
	}
	p, err := s.store.DeletePendingConfirmation(ctx, tx, c)
	if err != nil {
		return time.Time{}, err
	}
	if checkErr := checkCompletion(p, c); checkErr != nil {
		return time.Time{}, checkErr
	}
	var at time.Time
	err = db.WithTenantScope(ctx, tx, c.TenantID.UUID(), func(ctx context.Context, tenantTx db.Tx) error {
		// Workspace rechecks the locked binding's owner scope before committing.
		if memberErr := s.lockEnrollmentMember(ctx, tenantTx, c.TenantID, c.UserID, scopeUser); memberErr != nil {
			return memberErr
		}
		var completeErr error
		at, completeErr = s.portal.CompletePortalTx(ctx, tenantTx, c, p != nil)
		return completeErr
	})
	if err != nil {
		return time.Time{}, err
	}
	if at.IsZero() {
		return time.Time{}, domain.TenantForbidden()
	}
	return at, s.recordEnrollmentEvent(ctx, tx, c, shared.AuditEnrollmentComplete, at)
}
