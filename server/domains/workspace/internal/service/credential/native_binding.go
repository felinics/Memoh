package credential

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const nativeSessionTokenPrefix = "native_session"

var _ spi.NativeBindingRevoker = (*Service)(nil)

// NativeBindingStore persists workspace registration locks and native-session credential bindings.
type NativeBindingStore interface {
	LockRegistration(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error)
	GetActiveCredential(ctx context.Context, r db.Reader, tenantID uuid.UUID, workspaceID public.WorkspaceID) (domain.WorkspaceCredential, error)
	RevokeCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID, now time.Time) (domain.WorkspaceCredential, bool, error)
	InsertNativeBindingCredential(ctx context.Context, tx db.Tx, credential domain.WorkspaceCredential, nativeSessionID uuid.UUID) (domain.WorkspaceCredential, error)
	RevokeActiveCredentialByNativeSession(ctx context.Context, tx db.Tx, tenantID, nativeSessionID uuid.UUID, revokedAt time.Time) (domain.WorkspaceCredential, bool, error)
}

// BindNativeSessionInput identifies the target workspace, optional CAS credential fence, and parent
// IAM native session to bind explicitly.
type BindNativeSessionInput struct {
	TenantID             uuid.UUID
	WorkspaceID          public.WorkspaceID
	ExpectedCredentialID domain.CredentialID
	NativeSessionID      iampub.SessionID
}

// BindNativeSession explicitly binds workspace_id to an active parent IAM native session owned by
// the authenticated human caller. It verifies workspace:use, workspace ownership (and workspace:manage
// for tenant-scoped shared workspaces), expected_credential_id compare-and-swap fencing, and parent
// native session liveness in a single database transaction following the global lock order
// (iam_users -> iam_sessions -> iam_tenants -> ws_workspaces -> ws_workspace_credentials).
// Any replaced prior credential is closed and broadcast strictly after commit.
func (s *Service) BindNativeSession(ctx context.Context, in BindNativeSessionInput) (domain.WorkspaceCredential, error) {
	caller, err := shared.NativeBindingCaller(ctx, in.TenantID)
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}
	if err = validateBindNativeSessionInput(in); err != nil {
		return domain.WorkspaceCredential{}, err
	}
	verifier := s.NativeSessionVerifier()
	if s.globalTx == nil || s.nativeStore == nil || verifier == nil {
		return domain.WorkspaceCredential{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace native session binding is not configured")
	}

	now := s.Now()
	env := cmp.Or(s.environment, iampub.EnvLive)
	var bound domain.WorkspaceCredential
	var replaced domain.WorkspaceCredential
	var hasReplaced bool

	txErr := s.globalTx.WithinGlobalTx(ctx, &db.TxOptions{IsoLevel: db.IsoReadCommitted}, func(globalCtx context.Context, gtx db.GlobalTx) error {
		bound = domain.WorkspaceCredential{}
		replaced = domain.WorkspaceCredential{}
		hasReplaced = false
		if lockErr := lockAndVerifyNativeSessionTx(globalCtx, gtx, verifier, in, caller.MemberID, now); lockErr != nil {
			return lockErr
		}
		return db.WithTenantScope(globalCtx, gtx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
			var bindErr error
			bound, replaced, hasReplaced, bindErr = s.bindNativeSessionTenantTx(txCtx, tx, in, caller, env, now)
			return bindErr
		})
	})
	if txErr != nil {
		return domain.WorkspaceCredential{}, txErr
	}

	if hasReplaced {
		s.Logger.InfoContext(ctx, "workspace_credential_revoked",
			slog.String("credential_id", replaced.ID.String()),
			slog.String("workspace_id", replaced.WorkspaceID.String()))
		if notifyErr := s.NotifyRevocation(ctx, replaced); notifyErr != nil {
			return bound, notifyErr
		}
	}
	return bound, nil
}

func validateBindNativeSessionInput(in BindNativeSessionInput) error {
	if in.WorkspaceID.IsZero() {
		return apperr.FieldError(
			public.CodeInvalidInput, "invalid workspace_id", "workspace_id",
			apperr.ViolationRequired, "workspace_id is required",
		)
	}
	if in.NativeSessionID.IsZero() {
		return apperr.FieldError(
			public.CodeInvalidInput, "invalid native_session_id", "native_session_id",
			apperr.ViolationRequired, "native_session_id is required",
		)
	}
	return nil
}

func lockAndVerifyNativeSessionTx(
	ctx context.Context,
	gtx db.GlobalTx,
	verifier spi.NativeSessionVerifier,
	in BindNativeSessionInput,
	userID uuid.UUID,
	now time.Time,
) error {
	state, err := verifier.LockAndBindLinkTenantTx(
		ctx,
		gtx,
		in.NativeSessionID,
		iampub.UserIDFromUUID(userID),
		iampub.TenantIDFromUUID(in.TenantID),
		now,
	)
	if err != nil {
		return err
	}
	if !state.Found || !state.Active || state.SessionID != in.NativeSessionID ||
		state.UserID.UUID() != userID || state.LinkTenantID.UUID() != in.TenantID {
		return shared.Forbidden()
	}
	if !state.ExpiresAt.IsZero() && !now.Before(state.ExpiresAt) {
		return shared.Forbidden()
	}
	return nil
}

func (s *Service) bindNativeSessionTenantTx(
	ctx context.Context,
	tx db.Tx,
	in BindNativeSessionInput,
	caller domain.Caller,
	env string,
	now time.Time,
) (domain.WorkspaceCredential, domain.WorkspaceCredential, bool, error) {
	w, regErr := s.lockRegistrationForBind(ctx, tx, in.TenantID, in.WorkspaceID, caller)
	if regErr != nil {
		return domain.WorkspaceCredential{}, domain.WorkspaceCredential{}, false, regErr
	}
	if activeErr := w.RequireActive(); activeErr != nil {
		return domain.WorkspaceCredential{}, domain.WorkspaceCredential{}, false, activeErr
	}
	replaced, hasReplaced, err := s.fenceAndRevokeActiveCredentialTx(ctx, tx, in, now)
	if err != nil {
		return domain.WorkspaceCredential{}, domain.WorkspaceCredential{}, false, err
	}
	bound, err := s.nativeStore.InsertNativeBindingCredential(ctx, tx, domain.WorkspaceCredential{
		ID:          domain.NewCredentialID(),
		TenantID:    in.TenantID,
		WorkspaceID: in.WorkspaceID,
		TokenPrefix: nativeSessionTokenPrefix,
		Environment: env,
		CreatedBy:   caller.MemberID,
		CreatedAt:   now,
	}, in.NativeSessionID.UUID())
	if err != nil {
		return domain.WorkspaceCredential{}, domain.WorkspaceCredential{}, false, err
	}
	return bound, replaced, hasReplaced, nil
}

func (s *Service) fenceAndRevokeActiveCredentialTx(
	ctx context.Context,
	tx db.Tx,
	in BindNativeSessionInput,
	now time.Time,
) (domain.WorkspaceCredential, bool, error) {
	current, err := s.nativeStore.GetActiveCredential(ctx, tx, in.TenantID, in.WorkspaceID)
	if isNotFoundErr(err) {
		if !in.ExpectedCredentialID.IsZero() {
			return domain.WorkspaceCredential{}, false, apperr.New(apperr.KindConflict, public.CodeConflict, "expected active credential not found")
		}
		return domain.WorkspaceCredential{}, false, nil
	}
	if err != nil {
		return domain.WorkspaceCredential{}, false, err
	}
	if in.ExpectedCredentialID.IsZero() {
		return domain.WorkspaceCredential{}, false, apperr.New(apperr.KindConflict, public.CodeConflict, "workspace already has an active credential")
	}
	if current.ID != in.ExpectedCredentialID {
		return domain.WorkspaceCredential{}, false, apperr.New(apperr.KindConflict, public.CodeConflict, "expected credential does not match active credential")
	}
	revoked, changed, revErr := s.nativeStore.RevokeCredential(ctx, tx, in.TenantID, current.ID, now)
	if revErr != nil {
		return domain.WorkspaceCredential{}, false, revErr
	}
	if !changed {
		return domain.WorkspaceCredential{}, false, apperr.New(apperr.KindConflict, public.CodeConflict, "expected credential is no longer active")
	}
	if pubErr := s.publishAccessRevoked(ctx, tx, in.TenantID, revoked.WorkspaceID, now); pubErr != nil {
		return domain.WorkspaceCredential{}, false, pubErr
	}
	return revoked, true, nil
}

func (s *Service) lockRegistrationForBind(
	ctx context.Context,
	tx db.Tx,
	tenant uuid.UUID,
	id public.WorkspaceID,
	caller domain.Caller,
) (domain.Registration, error) {
	if !caller.Session {
		return domain.Registration{}, shared.Forbidden()
	}
	if err := s.LockMemberPermission(ctx, tx, tenant, caller, public.PermUse); err != nil {
		return domain.Registration{}, err
	}
	record, err := s.nativeStore.LockRegistration(ctx, tx, tenant, id)
	if err != nil {
		return domain.Registration{}, err
	}
	if err = s.CheckMember(ctx, tx, tenant, caller); err != nil {
		return domain.Registration{}, err
	}
	if !record.VisibleTo(caller) {
		return domain.Registration{}, public.ErrNotFound()
	}
	if record.OwnerScope == domain.OwnerScopeTenant {
		if err = authctx.AuthorizeTenant(ctx, true, public.PermManage); err != nil {
			return domain.Registration{}, shared.Forbidden()
		}
		if err = s.CheckMemberPermission(ctx, tx, tenant, caller, public.PermManage); err != nil {
			return domain.Registration{}, err
		}
	}
	return record, nil
}

// RevokeNativeBindingTx revokes the exact active native-session workspace credential bound to
// sessionID in tenantID inside tx and records the tenant access revocation event. When sessionID
// has no active binding in tenantID, it returns Revoked=false and a nil error.
func (s *Service) RevokeNativeBindingTx(
	ctx context.Context,
	tx db.Tx,
	tenantID iampub.TenantID,
	sessionID iampub.SessionID,
	revokedAt time.Time,
) (spi.RevokedNativeBinding, error) {
	if s == nil || s.nativeStore == nil {
		return spi.RevokedNativeBinding{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	if tenantID.IsZero() || sessionID.IsZero() {
		return spi.RevokedNativeBinding{}, nil
	}
	ts := revokedAt.UTC()
	if ts.IsZero() {
		ts = s.Now()
	}
	revoked, changed, err := s.nativeStore.RevokeActiveCredentialByNativeSession(ctx, tx, tenantID.UUID(), sessionID.UUID(), ts)
	if err != nil {
		return spi.RevokedNativeBinding{}, err
	}
	if !changed {
		return spi.RevokedNativeBinding{}, nil
	}
	actualRevokedAt := ts
	if revoked.RevokedAt != nil {
		actualRevokedAt = *revoked.RevokedAt
	}
	if err := s.publishAccessRevoked(ctx, tx, revoked.TenantID, revoked.WorkspaceID, actualRevokedAt); err != nil {
		return spi.RevokedNativeBinding{}, err
	}
	return spi.RevokedNativeBinding{
		Revoked:         true,
		TenantID:        iampub.TenantIDFromUUID(revoked.TenantID),
		WorkspaceID:     revoked.WorkspaceID,
		CredentialID:    revoked.ID.UUID(),
		NativeSessionID: sessionID,
		RevokedAt:       actualRevokedAt,
	}, nil
}

// NotifyNativeBindingRevoked closes local WSS connections authenticated with binding.CredentialID
// and broadcasts cross-replica revocation notices strictly after commit.
func (s *Service) NotifyNativeBindingRevoked(ctx context.Context, binding spi.RevokedNativeBinding) error {
	if s == nil || !binding.Revoked || binding.CredentialID == uuid.Nil() {
		return nil
	}
	credID := domain.CredentialIDFromUUID(binding.CredentialID)
	s.Logger.InfoContext(ctx, "workspace_native_binding_revoked",
		slog.String("credential_id", credID.String()),
		slog.String("workspace_id", binding.WorkspaceID.String()),
		slog.String("native_session_id", binding.NativeSessionID.String()))
	return s.NotifyRevocation(ctx, domain.WorkspaceCredential{
		ID:          credID,
		TenantID:    binding.TenantID.UUID(),
		WorkspaceID: binding.WorkspaceID,
	})
}

func isNotFoundErr(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == public.CodeNotFound
}
