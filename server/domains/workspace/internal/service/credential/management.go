package credential

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// NativeBindingInfo deliberately omits the parent session ID and identity.
type NativeBindingInfo struct {
	WorkspaceID          public.WorkspaceID
	OwnerScope           domain.OwnerScope
	AccessRevision       int64
	CredentialID         domain.CredentialID
	CreatedAt            time.Time
	BoundToCallerSession bool
}

func (s *Service) GetNativeBinding(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID) (NativeBindingInfo, error) {
	caller, err := shared.NativeBindingCaller(ctx, tenant)
	if err != nil {
		return NativeBindingInfo{}, err
	}
	var out NativeBindingInfo
	err = s.AccessTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		ws, readErr := s.VisibleRegistrationTx(c, tx, tenant, id, caller)
		if readErr != nil {
			return readErr
		}
		if checkErr := s.CheckTenantManageReadTx(c, tx, tenant, ws, caller); checkErr != nil {
			return checkErr
		}
		out = NativeBindingInfo{WorkspaceID: ws.ID, OwnerScope: ws.OwnerScope, AccessRevision: ws.AccessRevision}
		current, readErr := s.nativeStore.GetActiveCredential(c, tx, tenant, id)
		if isNotFoundErr(readErr) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		active, verifyErr := s.VerifyBindingAuthorizationTx(c, tx, tenant, current, ws)
		if verifyErr != nil || !active || current.Environment != s.environment {
			return verifyErr
		}
		out.CredentialID, out.CreatedAt = current.ID, current.CreatedAt
		out.BoundToCallerSession = *current.NativeSessionID == caller.SessionID.UUID()
		return nil
	})
	if err != nil {
		return NativeBindingInfo{}, err
	}
	return out, nil
}

func (s *Service) RevokeNativeBinding(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID, expected domain.CredentialID) (bool, error) {
	caller, err := shared.NativeBindingCaller(ctx, tenant)
	if err != nil {
		return false, err
	}
	if expected.IsZero() {
		return false, apperr.FieldError(public.CodeInvalidInput, "missing binding confirmation", "expected_credential_id", apperr.ViolationRequired, "binding ID is required")
	}
	var revoked []domain.WorkspaceCredential
	err = s.WriteTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		revoked = nil
		if _, lockErr := s.LockForChange(c, tx, tenant, id, caller); lockErr != nil {
			return lockErr
		}
		current, readErr := s.nativeStore.GetActiveCredential(c, tx, tenant, id)
		if isNotFoundErr(readErr) {
			return bindingConflict()
		}
		if readErr != nil {
			return readErr
		}
		if current.ID != expected || current.Environment != s.environment {
			return bindingConflict()
		}
		return s.revokeExactTx(c, tx, current, &revoked)
	})
	if err != nil {
		return false, err
	}
	return true, s.NotifyRevocation(ctx, revoked[0])
}
