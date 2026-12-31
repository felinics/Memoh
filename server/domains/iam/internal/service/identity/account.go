package identity

import (
	"context"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	metricTenantActionUserDelete = "user_delete"
	rateLimitUserAvatar          = "iam:account.avatar:user"
)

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
		if sessionID == uuid.Nil() || s.store == nil {
			return nil
		}
		sess, sessErr := s.store.GetSessionByID(txCtx, r, actor, sessionID)
		if shared.HasCode(sessErr, public.CodeSessionNotFound) {
			return nil
		}
		if sessErr != nil {
			return sessErr
		}
		now := s.clock.Now()
		if sess.RevokedAt == nil {
			if exp := domain.StepUpExpiresAt(sess.StepUpVerifiedAt, sess.ExpiresAt, s.settings.StepUpWindow, now); exp != nil {
				stepUpExpiresAt = exp
				sessionAAL = sess.AAL
			}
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

// UpdateMyProfile updates the authenticated customer's display name, preferred locale, and/or handle.
func (s *Service) UpdateMyProfile(ctx context.Context, in public.UpdateMyProfileInput) (public.User, error) {
	if in.UserID.IsZero() {
		return public.User{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.store == nil {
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
			if updateErr := userAgg.UpdateProfile(in.DisplayName, canonicalLocale, in.Handle, now); updateErr != nil {
				return updateErr
			}
			updated, err = s.store.UpdateUserProfile(aCtx, tx, in.UserID, userAgg.Record.DisplayName, userAgg.Record.Locale, in.Handle != nil, userAgg.Record.Handle, now)
			return err
		})
	})
	if err != nil {
		return public.User{}, err
	}
	return updated, nil
}

// UploadMyAvatar sanitizes and uploads a new avatar image for the authenticated customer,
// scheduling delayed deletion of any superseded avatar object in the committing transaction.
func (s *Service) UploadMyAvatar(ctx context.Context, in public.UploadMyAvatarInput) (public.User, error) {
	if in.UserID.IsZero() {
		return public.User{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.avatars == nil {
		return public.User{}, apperr.New(apperr.KindPrecondition, public.CodeAvatarUploadDisabled, "avatar upload is not enabled")
	}
	if s.store == nil {
		return public.User{}, shared.NotConfigured("customer database ports")
	}
	if err := s.rates.AllowBucket(ctx, rateLimitUserAvatar, in.UserID.String(), s.rates.AuthActionLimit()); err != nil {
		return public.User{}, err
	}
	webpBytes, err := s.avatars.Process(ctx, in.ImageData, in.ContentType)
	if err != nil {
		return public.User{}, err
	}
	newKey, err := s.avatars.NewUserKey(in.UserID)
	if err != nil {
		return public.User{}, err
	}
	if putErr := s.avatars.Put(ctx, newKey, webpBytes); putErr != nil {
		return public.User{}, putErr
	}
	updated, err := s.commitUserAvatarUpdate(ctx, in.UserID, newKey)
	if err != nil {
		s.avatars.DeleteBestEffort(ctx, newKey)
		return public.User{}, err
	}
	return updated, nil
}

func (s *Service) commitUserAvatarUpdate(ctx context.Context, userID public.UserID, newKey string) (public.User, error) {
	var updated public.User
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userID.UUID(), func(aCtx context.Context) error {
			user, userErr := s.sessions.ActiveUserForWrite(aCtx, tx, userID)
			if userErr != nil {
				return userErr
			}
			previousKey := user.AvatarObjectKey
			now := s.clock.Now()
			var saveErr error
			updated, saveErr = s.store.UpdateUserAvatar(aCtx, tx, userID, newKey, now)
			if saveErr != nil {
				return saveErr
			}
			if previousKey != "" && previousKey != newKey {
				if jobErr := s.enqueueAvatarDeleteTx(aCtx, tx, previousKey, now.Add(shared.AvatarReplaceDeleteDelay)); jobErr != nil {
					return jobErr
				}
			}
			return s.security.RecordEvent(aCtx, tx, domain.AuthSecurityEvent{
				ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer, ActorID: new(userID.UUID()),
				Action: shared.AuditUserAvatarUpdated, TargetType: shared.AuditTargetUser, TargetID: userID.String(),
				Outcome: shared.SecurityOutcomeSuccess,
			})
		})
	})
	return updated, err
}

// DeleteMyAvatar clears the authenticated customer's avatar and removes the previous object from storage.
func (s *Service) DeleteMyAvatar(ctx context.Context, userID public.UserID) (public.User, error) {
	if userID.IsZero() {
		return public.User{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.avatars == nil {
		return public.User{}, apperr.New(apperr.KindPrecondition, public.CodeAvatarUploadDisabled, "avatar upload is not enabled")
	}
	if s.store == nil {
		return public.User{}, shared.NotConfigured("customer database ports")
	}
	if err := s.rates.AllowBucket(ctx, rateLimitUserAvatar, userID.String(), s.rates.AuthActionLimit()); err != nil {
		return public.User{}, err
	}
	var (
		updated     public.User
		previousKey string
	)
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		previousKey = ""
		return db.WithActorScope(txCtx, tx, userID.UUID(), func(aCtx context.Context) error {
			user, userErr := s.sessions.ActiveUserForWrite(aCtx, tx, userID)
			if userErr != nil {
				return userErr
			}
			previousKey = user.AvatarObjectKey
			if previousKey == "" {
				updated = user
				return nil
			}
			now := s.clock.Now()
			var saveErr error
			updated, saveErr = s.store.UpdateUserAvatar(aCtx, tx, userID, "", now)
			if saveErr != nil {
				return saveErr
			}
			if jobErr := s.enqueueAvatarDeleteTx(aCtx, tx, previousKey, time.Time{}); jobErr != nil {
				return jobErr
			}
			return s.security.RecordEvent(aCtx, tx, domain.AuthSecurityEvent{
				ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer, ActorID: new(userID.UUID()),
				Action: shared.AuditUserAvatarDeleted, TargetType: shared.AuditTargetUser, TargetID: userID.String(),
				Outcome: shared.SecurityOutcomeSuccess,
			})
		})
	})
	if err != nil {
		return public.User{}, err
	}
	if previousKey != "" {
		s.avatars.DeleteBestEffort(ctx, previousKey)
	}
	return updated, nil
}

// DeleteMyAccount erases personal data while retaining the opaque user UUID for historical references.
// Expedites PENDING_DELETION sole-owned tenants and detaches SUSPENDED sole-owned tenants so GDPR erasure is never deadlocked.
func (s *Service) DeleteMyAccount(ctx context.Context, actor public.SessionActor) error {
	if s.store == nil || s.events == nil {
		return shared.NotConfigured("account erasure ports")
	}
	var (
		avatarKeysToDelete []string
		revokedNative      []store.RevokedSessionInfo
		postCommits        []iamspi.PostCommitFunc
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		avatarKeysToDelete, revokedNative, postCommits = nil, nil, nil
		var txErr error
		avatarKeysToDelete, revokedNative, postCommits, txErr = s.deleteAccountInTx(txCtx, tx, user, session)
		return txErr
	})
	if err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionUserDelete, metrics.OutcomeError)
		return err
	}
	s.nativeRevoker.RunPostCommit(ctx, revokedNative, postCommits)
	s.deleteAvatarsBestEffort(ctx, avatarKeysToDelete)
	s.metrics.RecordTenantLifecycle(ctx, metricTenantActionUserDelete, metrics.OutcomeSuccess)
	return nil
}

func (s *Service) deleteAccountInTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	session public.Session,
) ([]string, []store.RevokedSessionInfo, []iamspi.PostCommitFunc, error) {
	now := s.clock.Now()
	if err := s.sessions.CheckSessionStepUp(ctx, tx, user.ID, session, now); err != nil {
		return nil, nil, nil, err
	}
	// Lock and revoke active native sessions BEFORE acquiring iam_tenants locks in removeCustomerMemberships
	// to strictly preserve iam_users -> iam_sessions -> iam_tenants -> ws_workspaces -> ws_workspace_credentials lock order.
	revokedNative, nativeTargets, err := s.nativeRevoker.RevokeAllNativeSessionsBeforeEraseTx(ctx, tx, user.ID, now)
	if err != nil {
		return nil, nil, nil, err
	}
	var memberCallbacks iamspi.PostCommitCollector
	soleOwned, deletedTenantAvatars, err := s.removeCustomerMemberships(iamspi.WithPostCommitCollector(ctx, &memberCallbacks), tx, user.ID, now)
	if err != nil {
		return nil, nil, nil, err
	}
	userAgg := domain.RehydrateUser(user, domain.EnrolledFactors{})
	evt, err := userAgg.Tombstone(soleOwned, now)
	if err != nil {
		return nil, nil, nil, err
	}
	postCommits, err := s.nativeRevoker.RunNativeRevocationHooksTx(ctx, tx, nativeTargets)
	if err != nil {
		return nil, nil, nil, err
	}
	if eraseErr := s.finalizeAccountErasureTx(ctx, tx, user, userAgg.Record, now); eraseErr != nil {
		return nil, nil, nil, eraseErr
	}
	if pubErr := s.events.PublishTx(ctx, tx, events.Envelope{
		Source: public.EventSource, Type: public.EventUserDeletedV1, Scope: events.ScopeGlobal, Subject: user.ID.UUID().String(), Time: now,
		Data: evt,
	}); pubErr != nil {
		return nil, nil, nil, pubErr
	}
	if auditErr := s.security.RecordEvent(ctx, tx, domain.AuthSecurityEvent{
		ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer, ActorID: new(user.ID.UUID()),
		Action: shared.AuditUserDeletedTombstone, TargetType: shared.AuditTargetUser, TargetID: user.ID.String(),
		Outcome: shared.SecurityOutcomeSuccess,
	}); auditErr != nil {
		return nil, nil, nil, auditErr
	}
	avatarKeys, err := s.enqueueDeletedAccountAvatarsTx(ctx, tx, user.AvatarObjectKey, deletedTenantAvatars)
	if err != nil {
		return nil, nil, nil, err
	}
	return avatarKeys, revokedNative, append(memberCallbacks.Callbacks(), postCommits...), nil
}

func (s *Service) finalizeAccountErasureTx(ctx context.Context, tx db.GlobalTx, user, tombstoned public.User, now time.Time) error {
	if err := s.eraseCustomerAdmissionTx(ctx, tx, user); err != nil {
		return err
	}
	if _, err := s.store.EraseCustomerCredentials(ctx, tx, user.ID); err != nil {
		return err
	}
	if err := s.store.BumpUserCredentialsRevokedAt(ctx, tx, user.ID, now); err != nil {
		return err
	}
	return s.store.TombstoneCustomer(ctx, tx, tombstoned, now)
}

func (s *Service) enqueueDeletedAccountAvatarsTx(ctx context.Context, tx db.WriteTx, userKey string, tenantKeys []string) ([]string, error) {
	avatarKeys := make([]string, 0, 1+len(tenantKeys))
	if userKey != "" {
		avatarKeys = append(avatarKeys, userKey)
	}
	avatarKeys = append(avatarKeys, tenantKeys...)
	for _, key := range avatarKeys {
		if jobErr := s.enqueueAvatarDeleteTx(ctx, tx, key, time.Time{}); jobErr != nil {
			return nil, jobErr
		}
	}
	return avatarKeys, nil
}

func (s *Service) enqueueAvatarDeleteTx(ctx context.Context, tx db.WriteTx, key string, scheduledAt time.Time) error {
	if s.jobs == nil || key == "" {
		return nil
	}
	var opts *jobs.InsertOpts
	if !scheduledAt.IsZero() {
		opts = &jobs.InsertOpts{ScheduledAt: scheduledAt}
	}
	_, err := s.jobs.InsertTx(ctx, tx, shared.AvatarDeleteJobArgs{ObjectKey: key}, opts)
	return err
}

func (s *Service) deleteAvatarsBestEffort(ctx context.Context, keys []string) {
	if s.avatars == nil {
		return
	}
	for _, key := range keys {
		s.avatars.DeleteBestEffort(ctx, key)
	}
}

func (s *Service) eraseCustomerAdmissionTx(ctx context.Context, tx db.GlobalTx, user public.User) error {
	if s.signupAdmission == nil || user.EmailNormalized == "" {
		return nil
	}
	return s.signupAdmission.EraseCustomerAdmissionTx(ctx, tx, user.ID, user.EmailNormalized)
}

func (s *Service) removeCustomerMemberships(ctx context.Context, tx db.GlobalTx, user public.UserID, now time.Time) ([]public.TenantID, []string, error) {
	const membershipBatchLimit int32 = 200
	var memberships []public.Membership
	if err := db.WithActorScope(ctx, tx, user.UUID(), func(aCtx context.Context) error {
		var (
			cursorTs *time.Time
			cursorID *uuid.UUID
		)
		for {
			page, listErr := s.store.ListUserMemberships(aCtx, tx, store.ListUserMembershipsFilter{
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
		return nil, nil, err
	}
	slices.SortFunc(memberships, func(x, y public.Membership) int { return strings.Compare(x.Tenant.ID.String(), y.Tenant.ID.String()) })
	var (
		soleOwned            []public.TenantID
		deletedTenantAvatars []string
	)
	for _, membership := range memberships {
		tenantID := membership.Tenant.ID
		if err := db.WithTenantScope(ctx, tx, tenantID.UUID(), func(txCtx context.Context, tenantTx db.Tx) error {
			isSole, deletedAvatarKey, rmErr := s.removeCustomerFromTenant(txCtx, tenantTx, public.TenantActor{TenantID: tenantID, ActorID: user}, now)
			if isSole {
				soleOwned = append(soleOwned, tenantID)
			}
			if deletedAvatarKey != "" {
				deletedTenantAvatars = append(deletedTenantAvatars, deletedAvatarKey)
			}
			return rmErr
		}); err != nil {
			return nil, nil, err
		}
		if len(soleOwned) > 0 {
			return soleOwned, nil, nil
		}
	}
	return nil, deletedTenantAvatars, nil
}

func (s *Service) removeCustomerFromTenant(ctx context.Context, tx db.Tx, actor public.TenantActor, now time.Time) (bool, string, error) {
	tenantRec, err := s.store.GetTenantForUpdate(ctx, tx, actor.TenantID)
	if err != nil || tenantRec.Status == public.TenantDeleted {
		return false, "", err
	}
	members, err := s.store.ListTenantMembers(ctx, tx, actor.TenantID)
	if err != nil {
		return false, "", err
	}
	tenantAgg := domain.RehydrateTenant(tenantRec, members)
	if _, ok := tenantAgg.Member(actor.ActorID); !ok {
		return false, "", nil
	}
	_, expediteDeletion, detachErr := tenantAgg.DetachOnAccountErasure(actor.ActorID)
	if detachErr != nil {
		if shared.HasCode(detachErr, public.CodeLastOwner) {
			return true, "", nil
		}
		return false, "", detachErr
	}
	deletedAvatarKey := ""
	if expediteDeletion {
		delEvt, finErr := tenantAgg.FinalizeDeletion(now)
		if finErr != nil {
			return false, "", finErr
		}
		if _, _, persistErr := s.tenantSvc.PersistTenantDeletion(ctx, tx, tenantAgg.Record, delEvt); persistErr != nil {
			return false, "", persistErr
		}
		deletedAvatarKey = tenantRec.AvatarObjectKey
	}
	return false, deletedAvatarKey, s.tenantSvc.RemoveMemberTx(ctx, tx, actor, actor.ActorID, shared.AuditMemberRemovedOnAccountDelete)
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
