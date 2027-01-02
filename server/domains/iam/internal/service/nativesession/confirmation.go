package nativesession

import (
	"context"
	"errors"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func confirmationRequired() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "native session confirmation required")
}

func (s *Service) requireConfirmed(ctx context.Context, r db.GlobalReader, id public.SessionID) error {
	p, err := s.store.GetPendingConfirmation(ctx, r, id)
	if err != nil {
		return err
	}
	if p != nil {
		return confirmationRequired()
	}
	return nil
}

func authorizePendingTicket(p *store.PendingConfirmation, sess domain.NativeSessionRecord, in public.IssueNativeTicketInput) error {
	if p == nil {
		return nil
	}
	if !p.Live || in.Audience != public.NativeTicketAudienceLink || in.WorkspaceCredentialID == nil ||
		*in.WorkspaceCredentialID != p.CredentialID || p.SessionID != in.SessionID || p.UserID != in.UserID ||
		sess.LinkTenantID == nil || *sess.LinkTenantID != p.TenantID || (in.TenantID != nil && *in.TenantID != p.TenantID) {
		return confirmationRequired()
	}
	return nil
}

func (s *Service) ReapExpiredPendingConfirmations(ctx context.Context, limit int) error {
	if limit <= 0 {
		return nil
	}
	var rows []store.ExpiredConfirmation
	scan := func(ctx context.Context, r db.GlobalReader) error {
		var err error
		rows, err = s.store.ListExpiredConfirmations(ctx, r)
		return err
	}
	var scanErr error
	switch {
	case s.systemReader != nil:
		scanErr = s.systemReader.WithinSystemRead(ctx, scan)
	case s.sessions != nil:
		// iam_native_session_pending_confirmations is a global non-RLS IAM table already
		// readable by role_app_tenant on split business API hosts where SystemReader is nil.
		scanErr = s.sessions.WithinGlobalRead(ctx, scan)
	default:
		return shared.NotConfigured("native confirmation system reader")
	}
	if scanErr != nil {
		return scanErr
	}
	var failures []error
	for _, row := range rows[:min(len(rows), limit)] {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if err := s.RevokeUnconfirmedEnrollmentSession(ctx, row.UserID, row.SessionID); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// RevokeUnconfirmedEnrollmentSession rechecks the deadline under the same
// parent locks as Complete. A stale scan can never revoke a confirmed session.
func (s *Service) RevokeUnconfirmedEnrollmentSession(ctx context.Context, user public.UserID, id public.SessionID) error {
	var revoked []store.RevokedSessionInfo
	var callbacks []iamspi.PostCommitFunc
	err := s.sessions.WithinGlobal(ctx, func(ctx context.Context, tx db.GlobalTx) error {
		revoked, callbacks = nil, nil
		if _, err := s.store.LockCustomer(ctx, tx, user); err != nil {
			if shared.HasCode(err, public.CodeUserNotFound) {
				return nil
			}
			return err
		}
		locked, at, err := s.store.LockUnconfirmedSession(ctx, tx, user, id)
		if err != nil || !locked {
			return err
		}
		p, err := s.store.GetPendingConfirmation(ctx, tx, id)
		if err != nil || !canReap(p, user, id) {
			return err
		}
		if at != nil {
			callbacks, err = s.nativeRevoker.FinishRevokedConfirmationTx(ctx, tx, p, *at)
			return err
		}
		now, err := s.store.EnrollmentTime(ctx, tx)
		if err != nil {
			return err
		}
		info, found, post, err := s.nativeRevoker.RevokeSingleSessionTx(ctx, tx, user, id.UUID(), now)
		if err != nil || !found {
			return err
		}
		revoked, callbacks = []store.RevokedSessionInfo{info}, post
		return s.recordEnrollmentEvent(ctx, tx, p.PortalCompletion, shared.AuditNativeSessionRevoke, now)
	})
	if err == nil {
		s.nativeRevoker.RunPostCommit(ctx, revoked, callbacks)
	}
	return err
}

func canReap(p *store.PendingConfirmation, user public.UserID, id public.SessionID) bool {
	return p != nil && !p.Live && p.UserID == user && p.SessionID == id
}
