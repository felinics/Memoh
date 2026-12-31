package credential

import (
	"context"
	"errors"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// VerifyNativeLinkCredentialTx runs inside IAM's ticket issuance transaction.
func (s *Service) VerifyNativeLinkCredentialTx(ctx context.Context, r db.Reader, tenant iampub.TenantID, session iampub.SessionID, id uuid.UUID) (bool, error) {
	if tenant.IsZero() || session.IsZero() || id == uuid.Nil() {
		return false, nil
	}
	_, err := s.VerifiedBindingTx(ctx, r, tenant.UUID(), domain.CredentialIDFromUUID(id), session)
	if ae, ok := errors.AsType[*apperr.Error](err); ok && (ae.Code == public.CodeNotFound || ae.Code == public.CodeCredentialRevoked) {
		return false, nil
	}
	return err == nil, err
}

// VerifiedBindingTx applies the same checks at ticket issuance and at connection time.
func (s *Service) VerifiedBindingTx(ctx context.Context, r db.Reader, tenant uuid.UUID, id domain.CredentialID, session iampub.SessionID) (domain.WorkspaceCredential, error) {
	if s.CredStore == nil {
		return domain.WorkspaceCredential{}, notConfigured()
	}
	cred, err := s.CredStore.GetCredential(ctx, r, tenant, id)
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}
	if !cred.IsNativeBinding() || *cred.NativeSessionID != session.UUID() || cred.Environment != s.environment {
		return domain.WorkspaceCredential{}, public.ErrNotFound()
	}
	ws, err := s.CredStore.GetWorkspace(ctx, r, tenant, cred.WorkspaceID)
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}
	valid, err := s.VerifyBindingAuthorizationTx(ctx, r, tenant, cred, ws)
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}
	if valid {
		return cred, nil
	}
	if ws.Lifecycle == domain.Disabled {
		exitOK, exitErr := s.VerifyBindingForConnectedExitTx(ctx, r, tenant, cred, ws)
		if exitErr != nil {
			return domain.WorkspaceCredential{}, exitErr
		}
		if exitOK {
			return domain.WorkspaceCredential{}, apperr.New(apperr.KindPrecondition, public.CodeWorkspaceDisabled, "workspace is disabled")
		}
	}
	return domain.WorkspaceCredential{}, public.ErrCredentialRevoked()
}
