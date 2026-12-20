package identity

import (
	"context"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

const metricTenantActionUserDelete = "user_delete"

// GetMe returns the authenticated customer's profile and active browser session step-up expiry (if any)
// inside an actor-scoped read-only transaction.
func (s *Service) GetMe(ctx context.Context, actor public.UserID, sessionID uuid.UUID) (public.User, *time.Time, error) {
	if actor.IsZero() {
		return public.User{}, nil, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	var (
		user            public.User
		stepUpExpiresAt *time.Time
		sessionAAL      string
	)
	err := s.sessions.WithinActorRead(ctx, actor, func(txCtx context.Context, r db.GlobalReader) error {
		var err error
		user, err = s.sessions.ActiveUser(txCtx, r, actor)
		if err != nil {
			return err
		}
		if sessionID == uuid.Nil() || s.sessionRepo == nil {
			return nil
		}
		sess, sessErr := s.sessionRepo.GetSessionByID(txCtx, r, actor, sessionID)
		if shared.HasCode(sessErr, public.CodeSessionNotFound) {
			return nil
		}
		if sessErr != nil {
			return sessErr
		}
		now := s.clock.Now()
		if sess.RevokedAt == nil && sess.ExpiresAt.After(now) && domain.RecentAt(sess.StepUpVerifiedAt, now, s.settings.StepUpWindow) {
			exp := sess.StepUpVerifiedAt.UTC().Add(s.settings.StepUpWindow)
			if exp.After(sess.ExpiresAt) {
				exp = sess.ExpiresAt.UTC()
			}
			stepUpExpiresAt = &exp
			sessionAAL = sess.AAL
		}
		return nil
	})
	if err != nil {
		return public.User{}, nil, err
	}
	suppress, strongErr := s.shouldSuppressAAL1StepUp(ctx, actor, sessionAAL, stepUpExpiresAt)
	if strongErr != nil {
		return public.User{}, nil, strongErr
	}
	if suppress {
		stepUpExpiresAt = nil
	}
	return user, stepUpExpiresAt, nil
}

// UpdateMyProfile updates the authenticated customer's display name and/or preferred locale.
func (s *Service) UpdateMyProfile(ctx context.Context, in public.UpdateMyProfileInput) (public.User, error) {
	if in.UserID.IsZero() {
		return public.User{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.users == nil {
		return public.User{}, shared.NotConfigured("customer database ports")
	}
	var canonicalLocale *string
	if in.Locale != nil {
		canonical, locErr := s.locale.ValidateSupported(*in.Locale)
		if locErr != nil {
			return public.User{}, apperr.WrapFieldError(locErr, public.CodeInvalidInput, "unsupported or invalid locale", "locale", apperr.ViolationInvalidFormat, "unsupported or invalid locale")
		}
		canonicalLocale = &canonical
	}
	var updated public.User
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, in.UserID.UUID(), func(aCtx context.Context) error {
			user, err := s.sessions.ActiveUserForWrite(aCtx, tx, in.UserID)
			if err != nil {
				return err
			}
			userAgg := domain.RehydrateUser(user, domain.EnrolledFactors{})
			userAgg.Record.Locale = s.locale.Normalize(user.Locale)
			now := s.clock.Now()
			if updateErr := userAgg.UpdateProfile(in.DisplayName, canonicalLocale, now); updateErr != nil {
				return updateErr
			}
			updated, err = s.users.UpdateUserProfile(aCtx, tx, in.UserID, userAgg.Record.DisplayName, userAgg.Record.Locale, now)
			return err
		})
	})
	if err != nil {
		return public.User{}, err
	}
	return updated, nil
}

// DeleteMyAccount erases personal data while retaining the opaque user UUID for historical references.
// Expedites PENDING_DELETION sole-owned tenants and detaches SUSPENDED sole-owned tenants so GDPR erasure is never deadlocked.
func (s *Service) DeleteMyAccount(ctx context.Context, actor public.SessionActor) error {
	if s.users == nil || s.tenants == nil || s.tenantMembers == nil || s.events == nil {
		return shared.NotConfigured("account erasure ports")
	}
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		now := s.clock.Now()
		if err := s.sessions.CheckSessionStepUp(txCtx, tx, user.ID, session, now); err != nil {
			return err
		}
		soleOwned, err := s.removeCustomerMemberships(txCtx, tx, user.ID, now)
		if err != nil {
			return err
		}
		userAgg := domain.RehydrateUser(user, domain.EnrolledFactors{})
		evt, err := userAgg.Tombstone(soleOwned, now)
		if err != nil {
			return err
		}
		if err := s.eraseCustomerAdmissionTx(txCtx, tx, user); err != nil {
			return err
		}
		if _, err := s.users.EraseCustomerCredentials(txCtx, tx, user.ID); err != nil {
			return err
		}
		if err := s.users.BumpUserCredentialsRevokedAt(txCtx, tx, user.ID, now); err != nil {
			return err
		}
		if err := s.users.TombstoneCustomer(txCtx, tx, userAgg.Record, now); err != nil {
			return err
		}
		if err := s.events.PublishTx(txCtx, tx, events.Envelope{
			Source: public.EventSource, Type: public.EventUserDeletedV1, Scope: events.ScopeGlobal, Subject: user.ID.UUID().String(), Time: now,
			Data: evt,
		}); err != nil {
			return err
		}
		return s.security.RecordEvent(txCtx, tx, ports.AuthSecurityEvent{
			ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer, ActorID: new(user.ID.UUID()),
			Action: shared.AuditUserDeletedTombstone, TargetType: shared.AuditTargetUser, TargetID: user.ID.String(),
			Outcome: shared.SecurityOutcomeSuccess,
		})
	})
	if err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionUserDelete, metrics.OutcomeError)
		return err
	}
	s.metrics.RecordTenantLifecycle(ctx, metricTenantActionUserDelete, metrics.OutcomeSuccess)
	return nil
}

func (s *Service) eraseCustomerAdmissionTx(ctx context.Context, tx db.GlobalTx, user public.User) error {
	if s.signupAdmission == nil || user.EmailNormalized == "" {
		return nil
	}
	return s.signupAdmission.EraseCustomerAdmissionTx(ctx, tx, user.ID, user.EmailNormalized)
}

func (s *Service) removeCustomerMemberships(ctx context.Context, tx db.GlobalTx, user public.UserID, now time.Time) ([]public.TenantID, error) {
	const membershipBatchLimit int32 = 200
	var memberships []public.Membership
	if err := db.WithActorScope(ctx, tx, user.UUID(), func(aCtx context.Context) error {
		var (
			cursorTs *time.Time
			cursorID *uuid.UUID
		)
		for {
			page, listErr := s.tenantMembers.ListUserMemberships(aCtx, tx, ports.ListUserMembershipsFilter{
				UserID:   user,
				CursorTs: cursorTs,
				CursorID: cursorID,
				Limit:    membershipBatchLimit,
			})
			if listErr != nil {
				return listErr
			}
			memberships = append(memberships, page...)
			if len(page) < int(membershipBatchLimit) {
				return nil
			}
			last := page[len(page)-1]
			ts := last.Member.JoinedAt
			tid := last.Tenant.ID.UUID()
			cursorTs, cursorID = &ts, &tid
		}
	}); err != nil {
		return nil, err
	}
	slices.SortFunc(memberships, func(x, y public.Membership) int { return strings.Compare(x.Tenant.ID.String(), y.Tenant.ID.String()) })
	var soleOwned []public.TenantID
	for _, membership := range memberships {
		tenantID := membership.Tenant.ID
		if err := db.WithTenantScope(ctx, tx, tenantID.UUID(), func(txCtx context.Context, tenantTx db.Tx) error {
			isSole, rmErr := s.removeCustomerFromTenant(txCtx, tenantTx, public.TenantActor{TenantID: tenantID, ActorID: user}, now)
			if isSole {
				soleOwned = append(soleOwned, tenantID)
			}
			return rmErr
		}); err != nil {
			return nil, err
		}
		if len(soleOwned) > 0 {
			return soleOwned, nil
		}
	}
	return nil, nil
}

func (s *Service) removeCustomerFromTenant(ctx context.Context, tx db.Tx, actor public.TenantActor, now time.Time) (bool, error) {
	tenantRec, err := s.tenants.GetTenantForUpdate(ctx, tx, actor.TenantID)
	if err != nil || tenantRec.Status == public.TenantDeleted {
		return false, err
	}
	members, err := s.tenantMembers.ListTenantMembers(ctx, tx, actor.TenantID)
	if err != nil {
		return false, err
	}
	tenantAgg := domain.RehydrateTenant(tenantRec, members)
	if _, ok := tenantAgg.Member(actor.ActorID); !ok {
		return false, nil
	}
	_, expediteDeletion, detachErr := tenantAgg.DetachOnAccountErasure(actor.ActorID)
	if detachErr != nil {
		if shared.HasCode(detachErr, public.CodeLastOwner) {
			return true, nil
		}
		return false, detachErr
	}
	if expediteDeletion {
		delEvt, finErr := tenantAgg.FinalizeDeletion(now)
		if finErr != nil {
			return false, finErr
		}
		if _, _, persistErr := s.tenantSvc.PersistTenantDeletion(ctx, tx, tenantAgg.Record, delEvt); persistErr != nil {
			return false, persistErr
		}
	}
	return false, s.tenantSvc.RemoveMemberTx(ctx, tx, actor, actor.ActorID, shared.AuditMemberRemovedOnAccountDelete)
}

func (s *Service) shouldSuppressAAL1StepUp(
	ctx context.Context,
	actor public.UserID,
	sessionAAL string,
	stepUpExpiresAt *time.Time,
) (bool, error) {
	if stepUpExpiresAt == nil || sessionAAL == shared.AAL2 {
		return false, nil
	}
	var hasStrong bool
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var facErr error
		hasStrong, facErr = s.sessions.HasStrongFactor(txCtx, tx, actor)
		return facErr
	})
	return hasStrong, err
}
