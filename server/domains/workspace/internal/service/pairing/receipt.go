package pairing

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// EnrollmentReceipt identifies a registration, not a credential or a live connection.
type EnrollmentReceipt struct {
	WorkspaceID    public.WorkspaceID
	WorkspaceName  string
	TenantID       uuid.UUID
	OwnerScope     domain.OwnerScope
	AttemptID      uuid.UUID
	AccessRevision int64
}

func receiptFromRegistration(ws domain.Registration, attemptID uuid.UUID) EnrollmentReceipt {
	return EnrollmentReceipt{
		WorkspaceID:    ws.ID,
		WorkspaceName:  ws.Name,
		TenantID:       ws.TenantID,
		OwnerScope:     ws.OwnerScope,
		AttemptID:      attemptID,
		AccessRevision: ws.AccessRevision,
	}
}

func invalidAttemptID() error {
	return fieldInvalid("attempt_id", apperr.ViolationInvalidFormat, "attempt_id must be a nonzero UUID")
}

// GetWorkspaceEnrollmentReceipt recovers a lost response from the registration
// even after the short-lived enrollment record has been purged.
func (s *Service) GetWorkspaceEnrollmentReceipt(ctx context.Context, tenant, attemptID uuid.UUID) (EnrollmentReceipt, error) {
	caller, err := shared.SessionCaller(ctx, tenant)
	if err != nil {
		return EnrollmentReceipt{}, err
	}
	if attemptID == uuid.Nil() {
		return EnrollmentReceipt{}, invalidAttemptID()
	}
	var ws domain.Registration
	err = s.AccessTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		var getErr error
		ws, getErr = s.Store.GetWorkspaceByRegistrationAttempt(c, tx, tenant, attemptID)
		if getErr != nil {
			return getErr
		}
		return s.checkReceiptAccess(c, tx, caller, tenant, attemptID, ws)
	})
	if err != nil {
		return EnrollmentReceipt{}, err
	}
	return receiptFromRegistration(ws, attemptID), nil
}

func (s *Service) checkReceiptAccess(ctx context.Context, r db.Reader, caller domain.Caller, tenant, attemptID uuid.UUID, ws domain.Registration) error {
	// Never let a pre-transfer attempt identify a subsequent owner's workspace.
	if ws.TenantID != tenant || ws.RegistrationAttemptID == nil || *ws.RegistrationAttemptID != attemptID ||
		ws.AccessRevision != 0 || !ws.VisibleTo(caller) {
		return public.ErrNotFound()
	}
	err := s.CheckMember(ctx, r, tenant, caller)
	if err == nil {
		err = s.CheckTenantManageReadTx(ctx, r, tenant, ws, caller)
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindPermissionDenied {
		return public.ErrNotFound()
	}
	return err
}
