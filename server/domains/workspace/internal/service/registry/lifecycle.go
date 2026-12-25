package registry

import (
	"context"
	"log/slog"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ChangeWorkspace serializes registration changes with role updates, grants
// and credential issuance. A revoked credential stays revoked after enabling.
func (s *Service) ChangeWorkspace(ctx context.Context, id public.WorkspaceID, change domain.Change, name string) (domain.WorkspaceInfo, error) {
	var empty domain.WorkspaceInfo
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return empty, err
	}
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession {
		return empty, shared.Forbidden()
	}
	if err = s.Enabled(ctx, ac.TenantID); err != nil {
		return empty, err
	}
	var saved domain.Registration
	var revoked domain.WorkspaceCredential
	err = s.WriteTx(ctx, ac.TenantID, func(c context.Context, tx db.Tx) error {
		// Discard the notification from any rolled-back attempt.
		revoked = domain.WorkspaceCredential{}
		record, e := s.LockForManagement(c, tx, ac.TenantID, id)
		if e != nil {
			return e
		}
		previous := record
		if e = record.Apply(change, name); e != nil {
			return e
		}
		if record == previous {
			saved = record
			return nil
		}
		if change == domain.Delete {
			if s.Credentials == nil {
				return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace revocation unavailable")
			}
			revoked, e = s.Credentials.RevokeForDeletionTx(c, tx, record)
			if e != nil {
				return e
			}
		}
		saved, e = s.Store.UpdateRegistration(c, tx, record)
		return e
	})
	if err != nil {
		return empty, err
	}
	if !revoked.ID.IsZero() {
		// Durable revocation is authoritative. Remote holders also poll for it;
		// a missed hint must not invite replaying a committed lifecycle change.
		if err = s.Credentials.NotifyRevocation(ctx, revoked); err != nil {
			s.Logger.WarnContext(ctx, "workspace_revocation_notification_failed", slog.String("workspace_id", id.String()))
		}
	}
	return s.describe(ctx, saved), nil
}
