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

const metricTeamActionUserDelete = "user_delete"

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
		if err = s.sanitizeLastTeamID(txCtx, r, &user); err != nil {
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

// SetLastTeam persists the authenticated customer's preferred landing team after verifying live selectable membership.
func (s *Service) SetLastTeam(ctx context.Context, userID public.UserID, teamID public.TeamID) (public.TeamID, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "user_id and team_id are required")
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if teamID.IsZero() {
		v.Add("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if err := v.Err(); err != nil {
		return public.TeamID{}, err
	}
	if s.users == nil || s.teamMembers == nil {
		return public.TeamID{}, shared.NotConfigured("customer team preference ports")
	}
	if s.settings.IsSingleTenant() {
		defaultTeamID, ok, dtErr := s.DefaultTeamID(ctx)
		if dtErr != nil {
			return public.TeamID{}, dtErr
		}
		if !ok || teamID.UUID() != defaultTeamID {
			return public.TeamID{}, domain.TeamForbidden()
		}
	}
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userID.UUID(), func(aCtx context.Context) error {
			// Read active status without FOR UPDATE so UpdateUserLastTeamID only takes FOR NO KEY UPDATE
			// on iam_users and FOR KEY SHARE on iam_teams, avoiding AB-BA deadlocks with team write locks.
			if _, activeErr := s.sessions.ActiveUser(aCtx, tx, userID); activeErr != nil {
				return activeErr
			}
			membership, memErr := s.teamMembers.GetUserTeamMembership(aCtx, tx, userID, teamID)
			if shared.HasCode(memErr, public.CodeMemberNotFound) {
				return domain.TeamForbidden()
			}
			if memErr != nil {
				return memErr
			}
			if !domain.RehydrateTeam(membership.Team, nil).IsSelectableBy(membership.Member.Role) {
				return domain.TeamForbidden()
			}
			return s.users.UpdateUserLastTeamID(aCtx, tx, userID, &teamID)
		})
	})
	if err != nil {
		return public.TeamID{}, err
	}
	return teamID, nil
}

// DeleteMyAccount erases personal data while retaining the opaque user UUID for historical references.
// Expedites PENDING_DELETION sole-owned teams and detaches SUSPENDED sole-owned teams so GDPR erasure is never deadlocked.
func (s *Service) DeleteMyAccount(ctx context.Context, actor public.SessionActor) error {
	if s.users == nil || s.teams == nil || s.teamMembers == nil || s.globalEvents == nil {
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
		if err := s.globalEvents.PublishGlobalTx(txCtx, tx, events.Envelope{
			Source: public.EventSource, Type: public.EventUserDeletedV1, Subject: user.ID.UUID().String(), Time: now,
			Data: evt,
		}); err != nil {
			return err
		}
		return s.security.RecordEvent(txCtx, tx, ports.AuthSecurityEvent{
			ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer, ActorID: new(user.ID.UUID()),
			Action: shared.AuditUserDeletedTombstone, TargetType: shared.AuditTargetUser, TargetID: user.ID.UUID().String(),
			Outcome: shared.SecurityOutcomeSuccess,
		})
	})
	if err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionUserDelete, metrics.OutcomeError)
		return err
	}
	s.metrics.RecordTeamLifecycle(ctx, metricTeamActionUserDelete, metrics.OutcomeSuccess)
	return nil
}

func (s *Service) eraseCustomerAdmissionTx(ctx context.Context, tx db.GlobalTx, user public.User) error {
	if s.signupAdmission == nil || user.EmailNormalized == "" {
		return nil
	}
	return s.signupAdmission.EraseCustomerAdmissionTx(ctx, tx, user.ID, user.EmailNormalized)
}

func (s *Service) removeCustomerMemberships(ctx context.Context, tx db.GlobalTx, user public.UserID, now time.Time) ([]public.TeamID, error) {
	const membershipBatchLimit int32 = 200
	var memberships []public.Membership
	if err := db.WithActorScope(ctx, tx, user.UUID(), func(aCtx context.Context) error {
		var (
			cursorTs *time.Time
			cursorID *uuid.UUID
		)
		for {
			page, listErr := s.teamMembers.ListUserMemberships(aCtx, tx, ports.ListUserMembershipsFilter{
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
			tid := last.Team.ID.UUID()
			cursorTs, cursorID = &ts, &tid
		}
	}); err != nil {
		return nil, err
	}
	slices.SortFunc(memberships, func(x, y public.Membership) int { return strings.Compare(x.Team.ID.String(), y.Team.ID.String()) })
	var soleOwned []public.TeamID
	for _, membership := range memberships {
		teamID := membership.Team.ID
		if err := db.WithTeamScope(ctx, tx, teamID.UUID(), func(txCtx context.Context, teamTx db.Tx) error {
			isSole, rmErr := s.removeCustomerFromTeam(txCtx, teamTx, public.TeamActor{TeamID: teamID, ActorID: user}, now)
			if isSole {
				soleOwned = append(soleOwned, teamID)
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

func (s *Service) removeCustomerFromTeam(ctx context.Context, tx db.Tx, actor public.TeamActor, now time.Time) (bool, error) {
	teamRec, err := s.teams.GetTeamForUpdate(ctx, tx, actor.TeamID)
	if err != nil || teamRec.Status == public.TeamDeleted {
		return false, err
	}
	members, err := s.teamMembers.ListTeamMembers(ctx, tx, actor.TeamID)
	if err != nil {
		return false, err
	}
	teamAgg := domain.RehydrateTeam(teamRec, members)
	if _, ok := teamAgg.Member(actor.ActorID); !ok {
		return false, nil
	}
	_, expediteDeletion, detachErr := teamAgg.DetachOnAccountErasure(actor.ActorID)
	if detachErr != nil {
		if shared.HasCode(detachErr, public.CodeLastOwner) {
			return true, nil
		}
		return false, detachErr
	}
	if expediteDeletion {
		delEvt, finErr := teamAgg.FinalizeDeletion(now)
		if finErr != nil {
			return false, finErr
		}
		if _, _, persistErr := s.teamSvc.PersistTeamDeletion(ctx, tx, teamAgg.Record, delEvt); persistErr != nil {
			return false, persistErr
		}
	}
	return false, s.teamSvc.RemoveMemberTx(ctx, tx, actor, actor.ActorID, shared.AuditMemberRemovedOnAccountDelete)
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

func (s *Service) sanitizeLastTeamID(ctx context.Context, r db.GlobalReader, user *public.User) error {
	if user.LastTeamID == nil || user.LastTeamID.IsZero() || s.teamMembers == nil {
		return nil
	}
	if s.settings.IsSingleTenant() {
		defaultTeamID, ok, err := s.singleTenantDefaultTeamInTx(ctx, r)
		if err != nil {
			return err
		}
		if !ok || user.LastTeamID.UUID() != defaultTeamID {
			user.LastTeamID = nil
			return nil
		}
	}
	membership, err := s.teamMembers.GetUserTeamMembership(ctx, r, user.ID, *user.LastTeamID)
	switch {
	case shared.HasCode(err, public.CodeMemberNotFound):
		user.LastTeamID = nil
		return nil
	case err != nil:
		return err
	case !domain.RehydrateTeam(membership.Team, nil).IsSelectableBy(membership.Member.Role):
		user.LastTeamID = nil
	}
	return nil
}

func (s *Service) singleTenantDefaultTeamInTx(ctx context.Context, r db.GlobalReader) (uuid.UUID, bool, error) {
	if cached := s.defaultTeamID.Load(); cached != nil && *cached != uuid.Nil() {
		return *cached, true, nil
	}
	state, found, err := s.getInstanceStateInTx(ctx, r)
	if err != nil {
		return uuid.Nil(), false, err
	}
	if !found || state.DefaultTeamID.IsZero() {
		return uuid.Nil(), false, nil
	}
	return state.DefaultTeamID.UUID(), true, nil
}
