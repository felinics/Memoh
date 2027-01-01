package credential

import (
	"context"
	"crypto/subtle"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	portalNewSession = "new_session"
	portalBound      = "CLAIMED_BOUND"
)

type RouteLookup func(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, bool, error)

func value[T any](p *T) T {
	var v T
	if p != nil {
		return *p
	}
	return v
}

func (s *Service) portalContext(ctx context.Context, tenant iampub.TenantID, id uuid.UUID) (store.PortalClaimContext, error) {
	var row store.PortalClaimContext
	err := s.Tx.WithinTenantRead(ctx, tenant.UUID(), func(c context.Context, r db.Reader) error {
		var err error
		row, err = s.Store.GetPortalClaimContext(c, r, tenant.UUID(), id)
		return err
	})
	if err == nil && row.Environment != s.environment {
		return store.PortalClaimContext{}, public.ErrNotFound()
	}
	return row, err
}

func (s *Service) GetPortalApproval(ctx context.Context, tenant iampub.TenantID, enrollment, attempt uuid.UUID) (spi.PortalApproval, error) {
	row, err := s.portalContext(ctx, tenant, enrollment)
	if err != nil {
		return spi.PortalApproval{}, err
	}
	if row.AttemptID != attempt || row.State != "APPROVED" || row.DecidedAt == nil || row.InitiatorBrowserSessionID == nil || row.ClaimExpiresAt == nil {
		return spi.PortalApproval{}, public.ErrNotFound()
	}
	return spi.PortalApproval{
		TenantID: tenant, EnrollmentID: enrollment, AttemptID: attempt, WorkspaceID: row.ReservedWorkspaceID,
		UserID: iampub.UserIDFromUUID(row.CreatedByActorID), BrowserSessionID: iampub.SessionIDFromUUID(*row.InitiatorBrowserSessionID),
		ExpectedReuseSessionID: iampub.SessionIDFromUUID(value(row.ExpectedReuseSessionID)), ExpectedContextGeneration: value(row.ExpectedContextGeneration),
		Revision: row.Revision, OwnerScope: row.OwnerScope, SessionMode: row.SessionMode,
		CodeChallengeSHA256: row.CodeChallengeSha256, DecidedAt: *row.DecidedAt,
	}, nil
}

func matchesIssuer(rows store.PortalBindingRows, p spi.PortalApproval, env string) bool {
	e, a := rows.Enrollment, rows.Approval
	return e.Environment == env && e.CreatedByActorID == p.UserID.UUID() && value(e.InitiatorBrowserSessionID) == p.BrowserSessionID.UUID() &&
		e.PortalRedeemedAt != nil && e.PortalCanceledAt == nil && e.RedeemedAt == nil && e.WorkspaceID == nil &&
		e.OwnerScope == p.OwnerScope && e.DisplayName == a.WorkspaceDisplayName && a.InitiatorBrowserSessionID == p.BrowserSessionID.UUID()
}

func matchesApproval(a store.PortalApproval, p spi.PortalApproval) bool {
	return a.State == "APPROVED" && a.Revision == p.Revision && a.AttemptID == p.AttemptID && a.ReservedWorkspaceID == p.WorkspaceID &&
		a.OwnerScope == p.OwnerScope && a.SessionMode == p.SessionMode && value(a.DecidedAt).Equal(p.DecidedAt) &&
		!p.ClaimedAt.IsZero() && value(a.ClaimExpiresAt).After(p.ClaimedAt) &&
		len(a.CodeChallengeSha256) == 32 && subtle.ConstantTimeCompare(a.CodeChallengeSha256, p.CodeChallengeSHA256) == 1
}

func matchesClaim(rows store.PortalBindingRows, p spi.PortalApproval, session iampub.SessionID, env string) bool {
	a := rows.Approval
	if p.CredentialID == uuid.Nil() || session.IsZero() || !matchesIssuer(rows, p, env) || !matchesApproval(a, p) {
		return false
	}
	switch a.SessionMode {
	case portalNewSession:
		return a.ExpectedReuseSessionID == nil && a.ExpectedOldWorkspaceID == nil && a.ExpectedOldCredentialID == nil && a.ExpectedOldAccessRevision == nil
	case "reuse_session":
		return session == p.ExpectedReuseSessionID && session.UUID() == value(a.ExpectedReuseSessionID) &&
			p.ExpectedContextGeneration > 0 && value(a.ExpectedContextGeneration) == p.ExpectedContextGeneration
	default:
		return false
	}
}

// ClaimPortalTx consumes an already verified snapshot. The parent session and
// current membership are locked by IAM before the tenant scope is entered.
func (s *Service) ClaimPortalTx(ctx context.Context, tx db.Tx, p spi.PortalApproval, session iampub.SessionID) (spi.PortalBinding, func(context.Context) error, error) {
	tenant := p.TenantID.UUID()
	rows, err := s.Store.LockPortalBinding(ctx, tx, tenant, p.EnrollmentID)
	if err != nil {
		return spi.PortalBinding{}, nil, err
	}
	if !matchesClaim(rows, p, session, s.environment) {
		return spi.PortalBinding{}, nil, bindingConflict()
	}
	ws, err := domain.NewRegistrationWithID(public.WorkspaceIDFromUUID(p.WorkspaceID), tenant, rows.Approval.WorkspaceDisplayName, domain.OwnerScope(p.OwnerScope), p.UserID.UUID(), p.ClaimedAt)
	if err != nil {
		return spi.PortalBinding{}, nil, err
	}
	ws.RegistrationAttemptID = &p.AttemptID
	ws, err = s.Store.InsertWorkspace(ctx, tx, ws)
	if err != nil {
		return spi.PortalBinding{}, nil, err
	}
	var revoked []domain.WorkspaceCredential
	if err = s.movePortalBinding(ctx, tx, rows, session, &revoked); err != nil {
		return spi.PortalBinding{}, nil, err
	}
	_, err = s.nativeStore.InsertNativeBindingCredential(ctx, tx, domain.WorkspaceCredential{
		ID: domain.CredentialIDFromUUID(p.CredentialID), TenantID: tenant, WorkspaceID: ws.ID, Environment: s.environment,
		CreatedBy: p.UserID.UUID(), CreatedAt: p.ClaimedAt, NativeSessionID: session.UUID(),
	})
	if err != nil {
		return spi.PortalBinding{}, nil, err
	}
	deadline, err := s.Store.BindPortal(ctx, tx, p, session.UUID())
	if err != nil {
		return spi.PortalBinding{}, nil, err
	}
	var notify func(context.Context) error
	if len(revoked) != 0 {
		notify = func(c context.Context) error { return s.NotifyRevocation(c, revoked[0]) }
	}
	return spi.PortalBinding{CredentialID: p.CredentialID, WorkspaceName: ws.Name, AccessRevision: ws.AccessRevision, ConfirmExpiresAt: deadline}, notify, nil
}

func (s *Service) movePortalBinding(ctx context.Context, tx db.Tx, rows store.PortalBindingRows, session iampub.SessionID, revoked *[]domain.WorkspaceCredential) error {
	a := rows.Approval
	ids := []uuid.UUID{a.ReservedWorkspaceID}
	if a.ExpectedOldWorkspaceID != nil {
		ids = append(ids, *a.ExpectedOldWorkspaceID)
	}
	regs, err := s.Store.LockPortalRegistrations(ctx, tx, a.TenantID, ids)
	if err != nil || a.SessionMode == portalNewSession {
		return err
	}
	old, err := s.nativeStore.GetActiveCredentialByNativeSession(ctx, tx, a.TenantID, session.UUID())
	if isNotFoundErr(err) {
		if a.ExpectedOldWorkspaceID != nil || a.ExpectedOldCredentialID != nil || a.ExpectedOldAccessRevision != nil {
			return bindingConflict()
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !matchesOldBinding(rows, regs, old, s.environment) {
		return bindingConflict()
	}
	return s.revokeExactTx(ctx, tx, old, revoked)
}

func matchesOldBinding(rows store.PortalBindingRows, regs []domain.Registration, old domain.WorkspaceCredential, env string) bool {
	a := rows.Approval
	if a.ExpectedOldAccessRevision == nil || old.ID.UUID() != value(a.ExpectedOldCredentialID) || old.WorkspaceID.UUID() != value(a.ExpectedOldWorkspaceID) ||
		old.TenantID != a.TenantID || old.Environment != env || old.NativeSessionID != value(a.ExpectedReuseSessionID) ||
		old.CreatedBy != rows.Enrollment.CreatedByActorID || old.RevokedAt != nil {
		return false
	}
	for _, r := range regs {
		if r.ID == old.WorkspaceID {
			return r.AccessRevision == *a.ExpectedOldAccessRevision
		}
	}
	return false
}

func (s *Service) CheckPortalLink(ctx context.Context, c spi.PortalCompletion, lookup RouteLookup) (time.Time, error) {
	row, err := s.portalContext(ctx, c.TenantID, c.EnrollmentID)
	if err != nil {
		return time.Time{}, err
	}
	return checkPortalRoute(ctx, row, c, lookup)
}

// The preflight read has finished before any local or Redis route lookup.
func checkPortalRoute(ctx context.Context, row store.PortalClaimContext, c spi.PortalCompletion, lookup RouteLookup) (time.Time, error) {
	if row.CreatedByActorID != c.UserID.UUID() || value(row.NativeSessionID) != c.SessionID.UUID() ||
		row.ReservedWorkspaceID != c.WorkspaceID || value(row.WorkspaceCredentialID) != c.CredentialID {
		return time.Time{}, public.ErrNotFound()
	}
	if row.State == "COMPLETE" && row.CompletedAt != nil {
		return *row.CompletedAt, nil
	}
	if row.State != portalBound {
		return time.Time{}, bindingConflict()
	}
	if lookup != nil {
		route, found, err := lookup(ctx, c.TenantID.UUID(), public.WorkspaceIDFromUUID(c.WorkspaceID))
		if err != nil {
			return time.Time{}, err
		}
		if found && route.Valid() && route.Credential.UUID() == c.CredentialID {
			return time.Time{}, nil
		}
	}
	return time.Time{}, apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace link is not active")
}

func (s *Service) CompletePortalTx(ctx context.Context, tx db.Tx, c spi.PortalCompletion, pending bool) (time.Time, error) {
	tenant := c.TenantID.UUID()
	rows, err := s.Store.LockPortalBinding(ctx, tx, tenant, c.EnrollmentID)
	if err != nil {
		return time.Time{}, err
	}
	a := rows.Approval
	if rows.Enrollment.Environment != s.environment || rows.Enrollment.CreatedByActorID != c.UserID.UUID() ||
		value(a.NativeSessionID) != c.SessionID.UUID() || a.ReservedWorkspaceID != c.WorkspaceID ||
		value(a.WorkspaceCredentialID) != c.CredentialID {
		return time.Time{}, public.ErrNotFound()
	}
	if a.State == "COMPLETE" && a.CompletedAt != nil {
		return *a.CompletedAt, nil
	}
	if a.State != portalBound || (a.SessionMode == portalNewSession) != pending {
		return time.Time{}, bindingConflict()
	}
	locked, err := s.Store.LockSourceDetail(ctx, tx, tenant, public.WorkspaceIDFromUUID(c.WorkspaceID), domain.CredentialIDFromUUID(c.CredentialID))
	if err != nil {
		return time.Time{}, err
	}
	if locked.NativeSessionID != c.SessionID.UUID() || locked.CreatedBy != c.UserID.UUID() {
		return time.Time{}, bindingConflict()
	}
	return s.Store.CompletePortal(ctx, tx, c)
}

func (s *Service) ExpirePendingBindingTx(ctx context.Context, tx db.Tx, tenant iampub.TenantID, session iampub.SessionID, enrollment uuid.UUID) error {
	rows, err := s.Store.LockPortalBinding(ctx, tx, tenant.UUID(), enrollment)
	if err != nil {
		return err
	}
	a := rows.Approval
	if a.SessionMode != portalNewSession || a.State != portalBound || value(a.NativeSessionID) != session.UUID() || a.WorkspaceCredentialID == nil {
		return bindingConflict()
	}
	return s.Store.ExpirePendingBinding(ctx, tx, spi.PortalCompletion{
		TenantID: tenant, EnrollmentID: enrollment, SessionID: session, WorkspaceID: a.ReservedWorkspaceID, CredentialID: *a.WorkspaceCredentialID,
	})
}
