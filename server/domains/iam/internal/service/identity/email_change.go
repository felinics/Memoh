package identity

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

const (
	emailChangeCancelPrefix        = "mc_ecc"
	rateLimitEmailChangeBeginIP    = "iam:email_change.begin:ip"
	rateLimitEmailChangeBeginUser  = "iam:email_change.begin:user"
	rateLimitEmailChangeBeginEmail = "iam:email_change.begin:email"
	rateLimitEmailChangeCancel     = "iam:email_change.cancel:ip"
	emailChangeCodeDigits          = 6
	emailChangeCancelRandomLen     = 32
	emailChangeSideNew             = "new"
	emailChangeSideOld             = "old"
	emailChangeSideChanged         = "changed"
	emailChangeDedupPrefix         = "iam.email_change:"
	emailChangeAlertTTL            = 24 * time.Hour
)

// BeginEmailChange starts a strong or double-confirmation mailbox change after fresh step-up.
// Rate-limiting happens before opening any PG FOR UPDATE transaction.
func (s *Service) BeginEmailChange(ctx context.Context, actor public.SessionActor, rawEmail, clientIP string) (public.EmailChange, error) {
	if !s.mailer.CanEnqueue() {
		s.mailer.LogUnavailable(ctx, "begin_email_change", slog.String("user_id", actor.UserID.String()))
		return public.EmailChange{}, shared.EmailDeliveryUnavailable("email change")
	}
	if s.emailChanges == nil || s.settings.OTPPepper.IsEmpty() || s.events == nil {
		return public.EmailChange{}, shared.NotConfigured("email change")
	}
	email, err := domain.NormalizeIdentityEmail(rawEmail)
	if err != nil {
		return public.EmailChange{}, err
	}
	// Charge independent IP, user, and target-email buckets outside any PG transaction so
	// IP rotation cannot bypass per-user caps and multiple accounts cannot mail-bomb one target address.
	if rateErr := s.limitBeginEmailChange(ctx, actor.UserID, email, clientIP); rateErr != nil {
		return public.EmailChange{}, rateErr
	}
	var out public.EmailChange
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		var txErr error
		out, txErr = s.beginEmailChangeTx(txCtx, tx, user, session, email)
		return txErr
	})
	if err != nil {
		return public.EmailChange{}, err
	}
	return out, nil
}

func (s *Service) limitBeginEmailChange(ctx context.Context, userID public.UserID, targetEmail, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitEmailChangeBeginIP, domain.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if err := s.rates.AllowBucket(ctx, rateLimitEmailChangeBeginUser, userID.String(), s.rates.PublicEmailLimit()); err != nil {
		return err
	}
	return s.rates.AllowBucket(ctx, rateLimitEmailChangeBeginEmail, targetEmail, s.rates.PublicEmailLimit())
}

func (s *Service) beginEmailChangeTx(
	txCtx context.Context,
	tx db.GlobalTx,
	user public.User,
	session public.Session,
	email string,
) (public.EmailChange, error) {
	now := s.clock.Now()
	if err := s.sessions.CheckSessionStepUp(txCtx, tx, user.ID, session, now); err != nil {
		return public.EmailChange{}, err
	}
	ttl := s.settings.EmailChangeTTLOrDefault()
	changeAgg, err := domain.NewEmailChange(uuid.NewV4(), user.ID, user.EmailNormalized, email, session.AAL != shared.AAL2, ttl, now)
	if err != nil {
		return public.EmailChange{}, err
	}
	out := changeAgg.Record.EmailChange
	found, owner, err := s.sessions.FindUser(txCtx, tx, email)
	if err != nil {
		return public.EmailChange{}, err
	}
	if found {
		// Zero-PII SecurityAlertV1: recipient resolved by UserID downstream.
		return out, s.events.PublishTx(txCtx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventSecurityAlertV1,
			Scope: events.ScopeGlobal, Subject: owner.ID.UUID().String(), Time: now,
			Data: public.SecurityAlertV1{
				AlertID:    out.RequestID,
				UserID:     owner.ID.UUID(),
				Locale:     s.locale.Normalize(owner.Locale),
				AlertKind:  public.SecurityAlertEmailChangeCollision,
				OccurredAt: now,
			},
		})
	}
	if err := s.stageEmailChangeTx(txCtx, tx, user, changeAgg, ttl, now); err != nil {
		return public.EmailChange{}, err
	}
	return out, nil
}

func (s *Service) stageEmailChangeTx(ctx context.Context, tx db.GlobalTx, user public.User, changeAgg *domain.EmailChange, ttl time.Duration, now time.Time) error {
	newCode, err := crypto.RandomDigits(emailChangeCodeDigits)
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate email change code")
	}
	token, _, digest, err := crypto.GenerateStructuredToken(emailChangeCancelPrefix, emailChangeCancelRandomLen)
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate email change cancel token")
	}
	change := changeAgg.Record
	change.NewCodeHMAC = s.emailChangeHMAC(change.RequestID, emailChangeSideNew, change.NewEmail, newCode)
	change.CancelDigest = digest[:]

	masked := domain.MaskEmail(change.NewEmail)
	validMinutes := max(1, int(ttl/time.Minute))
	locale := s.locale.Normalize(user.Locale)
	cancelURL := s.settings.PublicBaseURL + s.settings.EmailChangeCancelPathOrDefault() + "#" + token

	oldConfirm, oldAlert, err := s.prepareOldEmailChangeNotice(&change, user, locale, masked, cancelURL, validMinutes, now)
	if err != nil {
		return err
	}
	if err := s.emailChanges.InsertEmailChange(ctx, tx, change); err != nil {
		return err
	}
	newConfirm := iamspi.EmailChangeConfirmMail{
		DedupKey:       emailChangeDedupPrefix + change.RequestID.String() + ":" + emailChangeSideNew,
		ToEmail:        change.NewEmail,
		Locale:         locale,
		NewEmailMasked: masked,
		ExpiresAt:      change.ExpiresAt,
		VerifyCode:     crypto.NewBearer(newCode),
		ValidMinutes:   validMinutes,
	}
	return s.mailer.EnqueueEmailChangeBundleTx(ctx, tx, "begin_email_change", newConfirm, oldConfirm, oldAlert)
}

func (s *Service) prepareOldEmailChangeNotice(
	change *domain.EmailChangeRecord,
	user public.User,
	locale, masked, cancelURL string,
	validMinutes int,
	now time.Time,
) (*iamspi.EmailChangeConfirmMail, *iamspi.SecurityAlertMail, error) {
	dedupKey := emailChangeDedupPrefix + change.RequestID.String() + ":" + emailChangeSideOld
	if change.RequiresOldEmailConfirmation {
		oldCode, err := crypto.RandomDigits(emailChangeCodeDigits)
		if err != nil {
			return nil, nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate email change code")
		}
		change.OldCodeHMAC = s.emailChangeHMAC(change.RequestID, emailChangeSideOld, user.EmailNormalized, oldCode)
		return &iamspi.EmailChangeConfirmMail{
			DedupKey:       dedupKey,
			ToEmail:        user.Email,
			Locale:         locale,
			NewEmailMasked: masked,
			ExpiresAt:      change.ExpiresAt,
			VerifyCode:     crypto.NewBearer(oldCode),
			CancelURL:      crypto.NewBearer(cancelURL),
			ValidMinutes:   validMinutes,
		}, nil, nil
	}
	return nil, &iamspi.SecurityAlertMail{
		DedupKey:       dedupKey,
		ToEmail:        user.Email,
		Locale:         locale,
		AlertKind:      public.SecurityAlertEmailChangeRequested,
		NewEmailMasked: masked,
		OccurredAtUTC:  now.UTC().Format(time.RFC3339),
		ExpiresAt:      change.ExpiresAt,
		CancelURL:      crypto.NewBearer(cancelURL),
	}, nil
}

// GetPendingEmailChange returns the authenticated customer's active, unexpired email change request.
func (s *Service) GetPendingEmailChange(ctx context.Context, userID public.UserID) (public.PendingEmailChange, bool, error) {
	if userID.IsZero() {
		return public.PendingEmailChange{}, false, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.emailChanges == nil {
		return public.PendingEmailChange{}, false, shared.NotConfigured("email change")
	}
	var (
		pending public.PendingEmailChange
		found   bool
	)
	err := s.readGlobal(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var readErr error
		pending, found, readErr = s.emailChanges.GetPendingEmailChangeByUser(txCtx, r, userID, s.clock.Now())
		return readErr
	})
	if err != nil {
		return public.PendingEmailChange{}, false, err
	}
	return pending, found, nil
}

// ConfirmEmailChange verifies both required proofs and atomically cuts over email and sessions.
func (s *Service) ConfirmEmailChange(ctx context.Context, actor public.SessionActor, proof public.EmailChangeProof) (public.RotatedSession, error) {
	if !s.mailer.CanEnqueue() {
		s.mailer.LogUnavailable(ctx, "confirm_email_change", slog.String("user_id", actor.UserID.String()))
		return public.RotatedSession{}, shared.EmailDeliveryUnavailable("email change")
	}
	if s.emailChanges == nil || s.sessionRepo == nil || s.settings.OTPPepper.IsEmpty() {
		return public.RotatedSession{}, shared.NotConfigured("email change")
	}
	var (
		out    public.RotatedSession
		denied bool
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		denied = false
		row, lockErr := s.emailChanges.LockEmailChange(txCtx, tx, user.ID, proof.RequestID)
		if shared.HasCode(lockErr, public.CodeEmailChangeInvalid) {
			return domain.EmailChangeInvalid()
		}
		if lockErr != nil {
			return lockErr
		}
		now := s.clock.Now()
		changeAgg := domain.RehydrateEmailChange(row)
		if confirmErr := changeAgg.CanConfirm(user.EmailNormalized, now); confirmErr != nil {
			return confirmErr
		}
		oldOK := !row.RequiresOldEmailConfirmation || crypto.ConstantTimeEqual(row.OldCodeHMAC, s.emailChangeHMAC(row.RequestID, emailChangeSideOld, row.OldEmail, proof.OldCode))
		newOK := crypto.ConstantTimeEqual(row.NewCodeHMAC, s.emailChangeHMAC(row.RequestID, emailChangeSideNew, row.NewEmail, proof.NewCode))
		if completeErr := changeAgg.Complete(user.EmailNormalized, oldOK, newOK, now); completeErr != nil {
			denied = true
			return s.emailChanges.IncrementEmailChangeAttempts(txCtx, tx, row.RequestID)
		}
		var cutErr error
		out, cutErr = s.cutOverEmailChange(txCtx, tx, user, session, changeAgg.Record, now)
		return cutErr
	})
	if err != nil {
		return public.RotatedSession{}, err
	}
	if denied {
		return public.RotatedSession{}, domain.EmailChangeInvalid()
	}
	return out, nil
}

func (s *Service) cutOverEmailChange(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	session public.Session,
	change domain.EmailChangeRecord,
	now time.Time,
) (public.RotatedSession, error) {
	if err := s.emailChanges.CompleteEmailChange(ctx, tx, change, now); err != nil {
		return public.RotatedSession{}, err
	}
	if _, err := s.sessionRepo.RevokeOtherSessions(ctx, tx, user.ID, session.ID, now); err != nil {
		return public.RotatedSession{}, err
	}
	if s.users != nil {
		if err := s.users.BumpUserCredentialsRevokedAt(ctx, tx, user.ID, now); err != nil {
			return public.RotatedSession{}, err
		}
	}
	token, err := crypto.RandomBase62(public.SessionTokenLength)
	if err != nil {
		return public.RotatedSession{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate session token")
	}
	digest := crypto.SHA256Sum(token)
	if _, err := s.sessionRepo.RotateSessionDigest(ctx, tx, session.ID, digest[:]); err != nil {
		return public.RotatedSession{}, err
	}
	maskedNew := domain.MaskEmail(change.NewEmail)
	// Deliver the email-changed security alert directly to the superseded old mailbox because
	// CompleteEmailChange has already overwritten iam_users.email with change.NewEmail.
	oldAlert := iamspi.SecurityAlertMail{
		DedupKey:       emailChangeDedupPrefix + change.RequestID.String() + ":" + emailChangeSideChanged,
		ToEmail:        user.Email,
		Locale:         s.locale.Normalize(user.Locale),
		AlertKind:      public.SecurityAlertEmailChanged,
		NewEmailMasked: maskedNew,
		OccurredAtUTC:  now.UTC().Format(time.RFC3339),
		ExpiresAt:      now.Add(emailChangeAlertTTL),
	}
	if err := s.mailer.EnqueueSecurityAlertTx(ctx, tx, "confirm_email_change", oldAlert); err != nil {
		return public.RotatedSession{}, err
	}
	if err := s.security.EmitFactorAlert(ctx, tx, user, shared.AuditUserEmailChanged, shared.AuditTargetEmailChange, public.FormatEmailChangeID(change.RequestID),
		public.SecurityAlertEmailChanged, "", maskedNew, now); err != nil {
		return public.RotatedSession{}, err
	}
	return public.RotatedSession{Token: token, ExpiresAt: session.ExpiresAt}, nil
}

// AbortPendingEmailChange cancels the authenticated customer's own pending email change requests
// without requiring the emailed cancel token and without revoking any active sessions.
func (s *Service) AbortPendingEmailChange(ctx context.Context, actor public.SessionActor) error {
	if s.emailChanges == nil {
		return shared.NotConfigured("email change")
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		abortedIDs, err := s.emailChanges.AbortPendingEmailChanges(txCtx, tx, user.ID)
		if err != nil {
			return err
		}
		now := s.clock.Now()
		for _, id := range abortedIDs {
			if err := s.security.RecordEvent(txCtx, tx, ports.AuthSecurityEvent{
				ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer,
				ActorID: new(user.ID.UUID()), Action: shared.AuditUserEmailChangeAborted,
				TargetType: shared.AuditTargetEmailChange, TargetID: public.FormatEmailChangeID(id),
				Outcome: shared.SecurityOutcomeSuccess,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// CancelEmailChange redeems the old mailbox's short-lived emergency cancel capability under IP rate limiting.
func (s *Service) CancelEmailChange(ctx context.Context, token, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitEmailChangeCancel, domain.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if !public.IsEmailChangeCancelTokenShape(token) {
		return domain.FieldError("cancel_token", apperr.ViolationInvalidFormat, "invalid email change cancel token")
	}
	if s.emailChanges == nil || s.users == nil {
		return shared.NotConfigured("email change")
	}
	digest := crypto.SHA256Sum(token)
	return s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		id, user, findErr := s.emailChanges.FindEmailChangeByCancelDigest(txCtx, tx, digest[:])
		if shared.HasCode(findErr, public.CodeEmailChangeInvalid) {
			return nil
		}
		if findErr != nil {
			return findErr
		}
		if _, lockErr := s.users.LockCustomer(txCtx, tx, user); lockErr != nil {
			return lockErr
		}
		row, err := s.emailChanges.LockEmailChange(txCtx, tx, user, id)
		if shared.HasCode(err, public.CodeEmailChangeInvalid) {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.clock.Now()
		changeAgg := domain.RehydrateEmailChange(row)
		canceled, err := changeAgg.Cancel(now)
		if err != nil || !canceled {
			return err
		}
		if _, err := s.emailChanges.CancelEmailChange(txCtx, tx, row, now); err != nil {
			return err
		}
		if err := s.users.BumpUserCredentialsRevokedAt(txCtx, tx, user, now); err != nil {
			return err
		}
		return s.security.RecordEvent(txCtx, tx, ports.AuthSecurityEvent{
			ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorAnonymous,
			Action: shared.AuditUserEmailChangeCanceled, TargetType: shared.AuditTargetUser,
			TargetID: user.String(), Outcome: shared.SecurityOutcomeSuccess,
		})
	})
}

func (s *Service) emailChangeHMAC(id uuid.UUID, side, email, code string) []byte {
	return crypto.HMACSHA256([]byte(s.settings.OTPPepper.ExposeSecret()), id.String()+"\x00"+side+"\x00"+email+"\x00"+code)
}
