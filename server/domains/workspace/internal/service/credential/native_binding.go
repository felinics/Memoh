package credential

import (
	"context"
	"errors"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type BindNativeSessionInput struct {
	TenantID                   uuid.UUID
	WorkspaceID                public.WorkspaceID
	NativeSessionID            iampub.SessionID
	ExpectedOwnerScope         domain.OwnerScope
	ExpectedContextGeneration  int64
	ExpectedAccessRevision     *int64
	ExpectedCredentialID       domain.CredentialID
	ReplaceSessionWorkspaceID  public.WorkspaceID
	ReplaceSessionCredentialID domain.CredentialID
}

type bindingMove struct {
	in             BindNativeSessionInput
	caller         domain.Caller
	previousTenant uuid.UUID
	previous       domain.WorkspaceCredential
	target         domain.Registration
}

func (in BindNativeSessionInput) validate() error {
	var field string
	switch {
	case in.WorkspaceID.IsZero():
		field = "workspace_id"
	case in.NativeSessionID.IsZero():
		field = "native_session_id"
	case !in.ExpectedOwnerScope.Valid():
		field = "expected_owner_scope"
	case in.ExpectedContextGeneration < 1:
		field = "expected_context_generation"
	case in.ExpectedAccessRevision == nil || *in.ExpectedAccessRevision < 0:
		field = "expected_access_revision"
	case in.ReplaceSessionWorkspaceID.IsZero() != in.ReplaceSessionCredentialID.IsZero():
		field = "replace_session_credential_id"
	default:
		return nil
	}
	return apperr.FieldError(public.CodeInvalidInput, "missing or invalid native binding confirmation", field, apperr.ViolationInvalidFormat, "confirm the workspace and session context")
}

func (in BindNativeSessionInput) checkParent(state spi.NativeSessionState, caller domain.Caller, now time.Time) error {
	if !state.Found || !state.Active || state.SessionID != caller.SessionID || state.UserID.UUID() != caller.MemberID ||
		state.LinkTenantID.UUID() != in.TenantID || !state.ExpiresAt.After(now) {
		return shared.Forbidden()
	}
	if state.ContextGeneration != in.ExpectedContextGeneration || state.ActiveTenantID.UUID() != in.TenantID {
		return bindingConflict()
	}
	return nil
}

// BindNativeSession serializes moves on the IAM parent. All tenant scopes share
// the same transaction, including any change to the session's link tenant.
func (s *Service) BindNativeSession(ctx context.Context, in BindNativeSessionInput) (domain.WorkspaceCredential, error) {
	caller, err := shared.NativeBindingCaller(ctx, in.TenantID)
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}
	if err = in.validate(); err != nil {
		return domain.WorkspaceCredential{}, err
	}
	if caller.SessionID != in.NativeSessionID {
		return domain.WorkspaceCredential{}, shared.Forbidden()
	}
	verifier := s.NativeSessionVerifier()
	if s.globalTx == nil || s.nativeStore == nil || verifier == nil {
		return domain.WorkspaceCredential{}, notConfigured()
	}
	var bound domain.WorkspaceCredential
	var revoked []domain.WorkspaceCredential
	err = s.globalTx.WithinGlobalTx(ctx, &db.TxOptions{IsoLevel: db.IsoReadCommitted}, func(c context.Context, tx db.GlobalTx) error {
		revoked = nil
		state, lockErr := verifier.LockAndBindLinkTenantTx(c, tx, caller.SessionID, iampub.UserIDFromUUID(caller.MemberID), iampub.TenantIDFromUUID(in.TenantID), s.Now())
		if lockErr != nil {
			return lockErr
		}
		if lockErr = in.checkParent(state, caller, s.Now()); lockErr != nil {
			return lockErr
		}
		move := bindingMove{in: in, caller: caller, previousTenant: state.PreviousLinkTenantID.UUID()}
		if lockErr = s.lockMove(c, tx, &move); lockErr != nil {
			return lockErr
		}
		if !state.ExpiresAt.After(s.Now()) {
			return shared.Forbidden()
		}
		if !move.previous.ID.IsZero() {
			if lockErr = db.WithTenantScope(c, tx, move.previousTenant, func(tc context.Context, t db.Tx) error {
				return s.revokeExactTx(tc, t, move.previous, &revoked)
			}); lockErr != nil {
				return lockErr
			}
		}
		return db.WithTenantScope(c, tx, in.TenantID, func(tc context.Context, t db.Tx) error {
			var bindErr error
			bound, bindErr = s.fenceAndRevokeActiveCredentialTx(tc, t, move, &revoked)
			return bindErr
		})
	})
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}
	for _, row := range revoked {
		err = errors.Join(err, s.NotifyRevocation(ctx, row))
	}
	return bound, err
}

// Lock the target membership first, then both registrations in stable order
// before touching either binding. Never take IAM write locks after this point.
func (s *Service) lockMove(ctx context.Context, g db.GlobalTx, m *bindingMove) error {
	in := m.in
	err := db.WithTenantScope(ctx, g, in.TenantID, func(c context.Context, tx db.Tx) error {
		return s.LockMemberPermission(c, tx, in.TenantID, m.caller, public.PermUse)
	})
	if err != nil {
		return err
	}
	if err = s.readPrevious(ctx, g, m); err != nil {
		return err
	}
	lockPrevious := func() error {
		return db.WithTenantScope(ctx, g, m.previousTenant, func(c context.Context, tx db.Tx) error {
			_, lockErr := s.nativeStore.LockRegistration(c, tx, m.previousTenant, m.previous.WorkspaceID)
			return lockErr
		})
	}
	hasPrevious := !m.previous.ID.IsZero()
	previousFirst := hasPrevious && m.previous.WorkspaceID.String() < in.WorkspaceID.String()
	if previousFirst {
		if err = lockPrevious(); err != nil {
			return err
		}
	}
	err = db.WithTenantScope(ctx, g, in.TenantID, func(c context.Context, tx db.Tx) error {
		ws, lockErr := s.nativeStore.LockRegistration(c, tx, in.TenantID, in.WorkspaceID)
		if lockErr != nil {
			return lockErr
		}
		if !ws.VisibleTo(m.caller) {
			return public.ErrNotFound()
		}
		if checkErr := s.CheckMember(c, tx, in.TenantID, m.caller); checkErr != nil {
			return checkErr
		}
		if checkErr := s.CheckTenantManageReadTx(c, tx, in.TenantID, ws, m.caller); checkErr != nil {
			return checkErr
		}
		if ws.OwnerScope != in.ExpectedOwnerScope || ws.AccessRevision != *in.ExpectedAccessRevision {
			return bindingConflict()
		}
		m.target = ws
		return ws.RequireActive()
	})
	if err == nil && hasPrevious && !previousFirst {
		return lockPrevious()
	}
	return err
}

func (s *Service) readPrevious(ctx context.Context, g db.GlobalTx, m *bindingMove) error {
	in := m.in
	var old domain.WorkspaceCredential
	if m.previousTenant != uuid.Nil() {
		err := db.WithTenantReadScope(ctx, g, m.previousTenant, func(c context.Context, r db.Reader) error {
			var readErr error
			old, readErr = s.nativeStore.GetActiveCredentialByNativeSession(c, r, m.previousTenant, in.NativeSessionID.UUID())
			if isNotFoundErr(readErr) {
				return nil
			}
			return readErr
		})
		if err != nil {
			return err
		}
	}
	if old.ID.IsZero() {
		if !in.ReplaceSessionCredentialID.IsZero() {
			return bindingConflict()
		}
		return nil
	}
	if old.TenantID != m.previousTenant || !old.IsNativeBinding() || *old.NativeSessionID != in.NativeSessionID.UUID() ||
		old.CreatedBy != m.caller.MemberID || old.Environment != s.environment {
		return shared.Forbidden()
	}
	if old.TenantID == in.TenantID && old.WorkspaceID == in.WorkspaceID {
		return nil // A retry after a committed move must return the same binding.
	}
	if old.ID != in.ReplaceSessionCredentialID || old.WorkspaceID != in.ReplaceSessionWorkspaceID {
		return bindingConflict()
	}
	m.previous = old
	return nil
}

func (s *Service) fenceAndRevokeActiveCredentialTx(ctx context.Context, tx db.Tx, move bindingMove, revoked *[]domain.WorkspaceCredential) (domain.WorkspaceCredential, error) {
	in := move.in
	current, err := s.nativeStore.GetActiveCredential(ctx, tx, in.TenantID, in.WorkspaceID)
	switch {
	case isNotFoundErr(err):
		if !in.ExpectedCredentialID.IsZero() {
			return domain.WorkspaceCredential{}, bindingConflict()
		}
		if err = s.nativeStore.RevokeLegacyStaticActiveCredentialByWorkspace(ctx, tx, in.TenantID, in.WorkspaceID, s.Now()); err != nil {
			return domain.WorkspaceCredential{}, err
		}
	case err != nil:
		return domain.WorkspaceCredential{}, err
	default:
		if !current.IsNativeBinding() || current.Environment != s.environment {
			return domain.WorkspaceCredential{}, bindingConflict()
		}
		active, verifyErr := s.VerifyBindingAuthorizationTx(ctx, tx, in.TenantID, current, move.target)
		if verifyErr != nil {
			return domain.WorkspaceCredential{}, verifyErr
		}
		if active && *current.NativeSessionID == in.NativeSessionID.UUID() {
			return current, nil
		}
		if (active || !in.ExpectedCredentialID.IsZero()) && current.ID != in.ExpectedCredentialID {
			return domain.WorkspaceCredential{}, bindingConflict()
		}
		if err = s.revokeExactTx(ctx, tx, current, revoked); err != nil {
			return domain.WorkspaceCredential{}, err
		}
	}
	return s.nativeStore.InsertNativeBindingCredential(ctx, tx, domain.WorkspaceCredential{
		ID: domain.NewCredentialID(), TenantID: in.TenantID, WorkspaceID: in.WorkspaceID,
		Environment: s.environment, CreatedBy: move.caller.MemberID, CreatedAt: s.Now(), NativeSessionID: new(in.NativeSessionID.UUID()),
	}, in.NativeSessionID.UUID())
}

func (s *Service) revokeExactTx(ctx context.Context, tx db.Tx, current domain.WorkspaceCredential, revoked *[]domain.WorkspaceCredential) error {
	row, changed, err := s.nativeStore.RevokeCredential(ctx, tx, current.TenantID, current.ID, s.Now())
	if err != nil {
		return err
	}
	if !changed {
		return bindingConflict()
	}
	if _, err = s.recordRevocation(ctx, tx, row); err != nil {
		return err
	}
	*revoked = append(*revoked, row)
	return nil
}

func bindingConflict() error {
	return apperr.New(apperr.KindConflict, public.CodeConflict, "workspace binding or confirmed context changed")
}

func isNotFoundErr(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == public.CodeNotFound
}
