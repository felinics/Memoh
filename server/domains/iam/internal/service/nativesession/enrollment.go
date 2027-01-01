package nativesession

import (
	"context"
	"encoding/base64"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	modeNew            = "new_session"
	modeReuse          = "reuse_session"
	confirmationWindow = 5 * time.Minute
	scopeUser          = "user"
	scopeTenant        = "tenant"
)

func (s *Service) IsEnrollmentBrowserSession(ctx context.Context, r db.GlobalReader, user public.UserID, id public.SessionID) (bool, error) {
	if user.IsZero() || id.IsZero() {
		return false, nil
	}
	return s.store.IsEnrollmentBrowserSession(ctx, r, user, id)
}

func (s *Service) IsEnrollmentReuseSession(ctx context.Context, r db.GlobalReader, user public.UserID, tenant public.TenantID, id public.SessionID, generation int64) (bool, error) {
	if user.IsZero() || tenant.IsZero() || id.IsZero() || generation < 1 {
		return false, nil
	}
	session, found, err := s.store.GetNativeSessionSnapshot(ctx, r, id)
	if err != nil || !found {
		return false, err
	}
	p, err := s.store.GetPendingConfirmation(ctx, r, id)
	if err != nil || p != nil {
		return false, err
	}
	now, err := s.store.EnrollmentTime(ctx, r)
	return err == nil && reusable(session, user, tenant, generation, now), err
}

func reusable(session domain.NativeSessionRecord, user public.UserID, tenant public.TenantID, generation int64, now time.Time) bool {
	return session.IsActiveAt(now) && session.UserID == user && session.ContextGeneration == generation &&
		session.ActiveTenantID != nil && *session.ActiveTenantID == tenant &&
		(session.LinkTenantID == nil || *session.LinkTenantID == tenant)
}

func (s *Service) ClaimWorkspaceEnrollment(ctx context.Context, in public.EnrollmentClaim) (public.NewEnrollmentReceipt, error) {
	if _, ok := authctx.FromContext(ctx); ok {
		return public.NewEnrollmentReceipt{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "anonymous access required")
	}
	return s.claim(ctx, in, public.UserID{}, public.SessionID{})
}

func (s *Service) ClaimWorkspaceEnrollmentReuse(ctx context.Context, in public.EnrollmentClaim, user public.UserID, id public.SessionID) (public.EnrollmentReceipt, error) {
	if user.IsZero() || id.IsZero() {
		return public.EnrollmentReceipt{}, domain.TenantForbidden()
	}
	out, err := s.claim(ctx, in, user, id)
	return out.EnrollmentReceipt, err
}

func (s *Service) claim(ctx context.Context, in public.EnrollmentClaim, user public.UserID, id public.SessionID) (public.NewEnrollmentReceipt, error) {
	if s.portal == nil {
		return public.NewEnrollmentReceipt{}, shared.NotConfigured("portal enrollment")
	}
	if err := s.rates.LimitPublicRequest(ctx, "native.enrollment.claim", in.ClientIP, ""); err != nil {
		return public.NewEnrollmentReceipt{}, err
	}
	a, err := s.portal.GetPortalApproval(ctx, in.TenantID, in.EnrollmentID, in.AttemptID)
	if err != nil {
		return public.NewEnrollmentReceipt{}, err
	}
	if !validClaimProof(in.CodeVerifier, a.CodeChallengeSHA256) {
		if rateErr := s.rates.AllowBucket(ctx, "iam:enrollment.invalid_verifier", in.EnrollmentID.String(), s.rates.AuthActionLimit()); rateErr != nil {
			return public.NewEnrollmentReceipt{}, rateErr
		}
		return public.NewEnrollmentReceipt{}, apperr.New(apperr.KindUnauthenticated, public.CodeNativeLoginInvalidVerifier, "invalid enrollment proof")
	}
	if !matchesClaim(a, in, user, id) {
		return public.NewEnrollmentReceipt{}, domain.TenantForbidden()
	}
	var out public.NewEnrollmentReceipt
	var post iamspi.PostCommitFunc
	err = s.sessions.WithinGlobal(ctx, func(ctx context.Context, tx db.GlobalTx) error {
		var txErr error
		out, post, txErr = s.claimTx(ctx, tx, a)
		return txErr
	})
	if err != nil {
		return public.NewEnrollmentReceipt{}, err
	}
	s.nativeRevoker.ExecutePostCommits(ctx, []iamspi.PostCommitFunc{post})
	return out, nil
}

func validClaimProof(verifier string, challenge []byte) bool {
	if len(verifier) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(verifier)
	return err == nil && len(raw) == 32 && domain.VerifyPKCEVerifier(verifier, challenge) == nil
}

func matchesClaim(a iamspi.PortalApproval, in public.EnrollmentClaim, user public.UserID, id public.SessionID) bool {
	if !validApproval(a) || a.TenantID != in.TenantID || a.EnrollmentID != in.EnrollmentID ||
		a.AttemptID != in.AttemptID || a.ExpectedReuseSessionID != id {
		return false
	}
	if id.IsZero() {
		return user.IsZero() && a.SessionMode == modeNew && a.ExpectedContextGeneration == 0
	}
	return a.SessionMode == modeReuse && a.UserID == user && id != a.BrowserSessionID && a.ExpectedContextGeneration > 0
}

func validApproval(a iamspi.PortalApproval) bool {
	return !a.TenantID.IsZero() && a.EnrollmentID != uuid.Nil() && a.AttemptID != uuid.Nil() &&
		a.WorkspaceID != uuid.Nil() && !a.UserID.IsZero() && !a.BrowserSessionID.IsZero() &&
		!a.DecidedAt.IsZero() && a.Revision > 0
}

func (s *Service) claimTx(ctx context.Context, tx db.GlobalTx, a iamspi.PortalApproval) (public.NewEnrollmentReceipt, iamspi.PostCommitFunc, error) {
	user, err := s.store.LockCustomer(ctx, tx, a.UserID)
	if err != nil {
		return public.NewEnrollmentReceipt{}, nil, err
	}
	if !canClaim(user, a) {
		return public.NewEnrollmentReceipt{}, nil, domain.TenantForbidden()
	}
	locked, err := s.store.LockEnrollmentSessions(ctx, tx, a)
	if err != nil {
		return public.NewEnrollmentReceipt{}, nil, err
	}
	a.ClaimedAt, err = s.store.EnrollmentTime(ctx, tx)
	if err != nil {
		return public.NewEnrollmentReceipt{}, nil, err
	}
	if !validClaimSessions(a, locked) {
		return public.NewEnrollmentReceipt{}, nil, domain.TenantForbidden()
	}
	a.CredentialID = uuid.NewV7()
	out, err := s.prepareClaimSession(ctx, tx, a, user)
	if err != nil {
		return public.NewEnrollmentReceipt{}, nil, err
	}
	var binding iamspi.PortalBinding
	var post iamspi.PostCommitFunc
	err = db.WithTenantScope(ctx, tx, a.TenantID.UUID(), func(ctx context.Context, tenantTx db.Tx) error {
		if memberErr := s.lockEnrollmentMember(ctx, tenantTx, a.TenantID, a.UserID, a.OwnerScope); memberErr != nil {
			return memberErr
		}
		if _, linkErr := s.store.UpdateNativeSessionLinkTenant(ctx, tx, out.SessionID.UUID(), a.UserID, a.TenantID); linkErr != nil {
			return linkErr
		}
		var bindErr error
		binding, post, bindErr = s.portal.ClaimPortalTx(ctx, tenantTx, a, out.SessionID)
		return bindErr
	})
	if err != nil {
		return public.NewEnrollmentReceipt{}, nil, err
	}
	if binding.CredentialID != a.CredentialID || !binding.ConfirmExpiresAt.Equal(out.ConfirmExpiresAt) {
		return public.NewEnrollmentReceipt{}, nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "inconsistent enrollment binding")
	}
	out.AccessRevision = binding.AccessRevision
	out.WorkspaceName = binding.WorkspaceName
	action := shared.AuditEnrollmentClaim
	if a.SessionMode == modeReuse {
		action = shared.AuditEnrollmentReuse
	}
	return out, post, s.recordEnrollmentEvent(ctx, tx, completionFor(a, out.SessionID), action, a.ClaimedAt)
}

func canClaim(user public.User, a iamspi.PortalApproval) bool {
	return user.ID == a.UserID && user.Status == public.UserActive &&
		(user.CredentialsRevokedAt == nil || a.DecidedAt.After(*user.CredentialsRevokedAt))
}

func validClaimSessions(a iamspi.PortalApproval, locked map[public.SessionID]store.EnrollmentSession) bool {
	browser := locked[a.BrowserSessionID]
	if browser.Source != domain.SessionSourceBrowser || browser.UserID != a.UserID || browser.ActiveTenantID != nil ||
		browser.RevokedAt != nil || !a.ClaimedAt.Before(browser.ExpiresAt) || !a.ClaimedAt.Before(browser.AbsoluteExpiresAt) {
		return false
	}
	if a.SessionMode == modeNew {
		return a.ExpectedReuseSessionID.IsZero()
	}
	native := locked[a.ExpectedReuseSessionID]
	// The owner was checked under FOR UPDATE before locking either session.
	native.UserStatus = public.UserActive
	return a.SessionMode == modeReuse && native.Source == domain.SessionSourceNative &&
		reusable(native.NativeSessionRecord, a.UserID, a.TenantID, a.ExpectedContextGeneration, a.ClaimedAt)
}

func completionFor(a iamspi.PortalApproval, id public.SessionID) iamspi.PortalCompletion {
	return iamspi.PortalCompletion{
		UserID: a.UserID, TenantID: a.TenantID, SessionID: id,
		EnrollmentID: a.EnrollmentID, WorkspaceID: a.WorkspaceID, CredentialID: a.CredentialID,
	}
}

func (s *Service) prepareClaimSession(ctx context.Context, tx db.GlobalTx, a iamspi.PortalApproval, user public.User) (public.NewEnrollmentReceipt, error) {
	out := public.NewEnrollmentReceipt{
		SessionID: a.ExpectedReuseSessionID, UserID: a.UserID, TenantID: a.TenantID, ContextGeneration: a.ExpectedContextGeneration,
		WorkspaceID: a.WorkspaceID, CredentialID: a.CredentialID, OwnerScope: a.OwnerScope, ConfirmExpiresAt: a.ClaimedAt.Add(confirmationWindow),
	}
	if a.SessionMode == modeReuse {
		return out, s.requireConfirmed(ctx, tx, out.SessionID)
	}
	grant, err := s.mintNativeSessionTx(ctx, tx, user, nativeClient{}, &a.TenantID, a.ClaimedAt)
	if err != nil {
		return public.NewEnrollmentReceipt{}, err
	}
	out.RootGrant, out.ExpiresAt = grant.GrantToken, grant.ExpiresAt
	out.SessionID, out.ContextGeneration = grant.SessionID, grant.ContextGeneration
	return out, s.store.InsertPendingConfirmation(ctx, tx, completionFor(a, out.SessionID), out.ConfirmExpiresAt)
}

func (s *Service) lockEnrollmentMember(ctx context.Context, tx db.Tx, tenant public.TenantID, user public.UserID, scope string) error {
	if err := s.store.LockTenantLifecycle(ctx, tx, tenant); err != nil {
		return err
	}
	team, err := s.store.GetTenantForUpdate(ctx, tx, tenant)
	if err != nil {
		return err
	}
	if team.Status != public.TenantActive || team.IsSuspended() {
		return domain.TenantForbidden()
	}
	member, err := s.store.GetTenantMember(ctx, tx, tenant, user)
	if err != nil {
		return err
	}
	use, manage := shared.WorkspacePermissions(s.policy, member.Role)
	if !s.policy.ValidTenantRole(member.Role) || !use || (scope != scopeUser && (scope != scopeTenant || !manage)) {
		return domain.TenantForbidden()
	}
	return nil
}

func (s *Service) recordEnrollmentEvent(ctx context.Context, tx db.GlobalTx, c iamspi.PortalCompletion, action string, at time.Time) error {
	event := domain.AuthSecurityEvent{
		ID: uuid.NewV7(), OccurredAt: at, ActorType: shared.SecurityActorCustomer, ActorID: new(c.UserID.UUID()),
		ContextTenantID: new(c.TenantID.UUID()), Action: action, TargetType: shared.AuditTargetSession,
		TargetID: c.SessionID.String(), Outcome: shared.SecurityOutcomeSuccess,
	}
	if action == shared.AuditNativeSessionRevoke {
		event.ActorType, event.ActorID = shared.SecurityActorSystem, nil
	}
	return s.security.RecordEvent(ctx, tx, event)
}
