package events

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"math"
	"strings"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kernelevents "github.com/felinics/memoh/v2/server/kernel/events"
)

const securityAlertDedupPrefix = "iam.security.alert:"

// HandleUserDeletedTx sets actor RLS scope and idempotently erases personal inbox items
// and 4NF preferences on iam.user.deleted.v1.
func (s *Service) HandleUserDeletedTx(ctx context.Context, tx db.GlobalTx, evt kernelevents.StoredEvent) error {
	var payload iampub.UserDeletedV1
	if len(evt.Payload) > 0 {
		if err := json.Unmarshal(evt.Payload, &payload); err != nil {
			s.logger.WarnContext(ctx, "notifications_user_deleted_payload_invalid",
				slog.String("event_id", evt.ID.String()),
				slog.String("error", err.Error()),
			)
			return apperr.WrapFieldError(
				err,
				public.CodeInvalidInput,
				"invalid iam.user.deleted.v1 payload",
				"payload",
				apperr.ViolationInvalidSyntax,
				"must be valid JSON",
			)
		}
	}
	userID := resolveUserID(payload.UserID, evt.Subject)
	if userID == uuid.Nil() {
		return apperr.FieldError(
			public.CodeInvalidInput,
			"user_deleted event missing user_id",
			"user_id",
			apperr.ViolationRequired,
			"user_id is required",
		)
	}
	if s.store == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification persistence is not configured")
	}
	if err := db.WithActorScope(ctx, tx, userID, func(aCtx context.Context) error {
		return s.store.EraseUserNotifications(aCtx, tx, userID)
	}); err != nil {
		s.logger.ErrorContext(ctx, "notifications_user_erasure_failed",
			slog.String("user_id", userID.String()),
			slog.String("error", err.Error()),
		)
		return err
	}
	s.logger.InfoContext(ctx, "notifications_user_erased",
		slog.String("user_id", userID.String()),
	)
	return nil
}

// HandleTenantDeleted idempotently cleans up orphaned tenant-scoped personal inbox items
// and 4NF preferences in bounded global transactions on iam.tenant.deleted.v1.
func (s *Service) HandleTenantDeleted(ctx context.Context, evt kernelevents.StoredEvent) error {
	var payload iampub.TenantDeletedV1
	if len(evt.Payload) > 0 {
		if err := json.Unmarshal(evt.Payload, &payload); err != nil {
			s.logger.WarnContext(ctx, "notifications_tenant_deleted_payload_invalid",
				slog.String("event_id", evt.ID.String()),
				slog.String("error", err.Error()),
			)
			return apperr.WrapFieldError(
				err,
				public.CodeInvalidInput,
				"invalid iam.tenant.deleted.v1 payload",
				"payload",
				apperr.ViolationInvalidSyntax,
				"must be valid JSON",
			)
		}
	}
	tenantID := resolveTenantID(payload.TenantID, evt.TenantID, evt.Subject)
	if tenantID == uuid.Nil() {
		return apperr.FieldError(
			public.CodeInvalidInput,
			"tenant_deleted event missing tenant_id",
			"tenant_id",
			apperr.ViolationRequired,
			"tenant_id is required",
		)
	}
	if s.store == nil || s.globalTx == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification persistence is not configured")
	}

	deletedItems, err := s.drainTenantCleanup(ctx, func(txCtx context.Context, tx db.GlobalTx) (int64, error) {
		return s.store.DeleteTenantInboxItems(txCtx, tx, tenantID, s.tenantCleanupBatchLimit)
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "notifications_tenant_inbox_cleanup_failed",
			slog.String("tenant_id", tenantID.String()),
			slog.String("error", err.Error()),
		)
		return err
	}

	deletedPrefs, err := s.drainTenantCleanup(ctx, func(txCtx context.Context, tx db.GlobalTx) (int64, error) {
		return s.store.DeleteTenantPreferences(txCtx, tx, tenantID, s.tenantCleanupBatchLimit)
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "notifications_tenant_preferences_cleanup_failed",
			slog.String("tenant_id", tenantID.String()),
			slog.String("error", err.Error()),
		)
		return err
	}

	s.logger.InfoContext(ctx, "notifications_tenant_deleted_cleaned_up",
		slog.String("tenant_id", tenantID.String()),
		slog.Int64("deleted_inbox_items", deletedItems),
		slog.Int64("deleted_preferences", deletedPrefs),
	)
	return nil
}

// PurgeAgedInboxBatch deletes up to limit personal inbox items older than now - InboxRetention
// inside a global worker transaction (app.global_tx = 'on').
func (s *Service) PurgeAgedInboxBatch(ctx context.Context, now time.Time, limit int) (int64, error) {
	if s.store == nil || s.globalTx == nil {
		return 0, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification persistence is not configured")
	}
	if limit <= 0 {
		return 0, nil
	}
	batchLimit := clampInt32(limit)
	cutoff := now.UTC().Add(-s.inboxRetention)

	var deleted int64
	if err := s.withGlobalTx(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var purgeErr error
		deleted, purgeErr = s.store.PurgeAgedInboxItems(txCtx, tx, cutoff, batchLimit)
		return purgeErr
	}); err != nil {
		s.logger.ErrorContext(ctx, "notifications_inbox_retention_purge_failed",
			slog.String("cutoff", cutoff.Format(time.RFC3339)),
			slog.String("error", err.Error()),
		)
		return 0, err
	}
	if deleted > 0 {
		s.logger.InfoContext(ctx, "notifications_inbox_retention_purged",
			slog.Int64("deleted_count", deleted),
			slog.String("cutoff", cutoff.Format(time.RFC3339)),
		)
	}
	return deleted, nil
}

// HandleSecurityAlert resolves recipient locale via DirectoryReader outside any DB tx
// and writes an idempotent localized personal inbox security alert item on iam.security.alert.v1.
func (s *Service) HandleSecurityAlert(ctx context.Context, evt kernelevents.StoredEvent) error {
	var payload iampub.SecurityAlertV1
	if err := json.Unmarshal(evt.Payload, &payload); err != nil {
		s.logger.WarnContext(ctx, "notifications_security_alert_payload_invalid",
			slog.String("event_id", evt.ID.String()),
			slog.String("error", err.Error()),
		)
		return apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid iam.security.alert.v1 payload", "payload", apperr.ViolationInvalidSyntax, "must be valid JSON")
	}
	if payload.UserID == uuid.Nil() || s.inbox == nil {
		s.logger.WarnContext(ctx, "notifications_security_alert_skipped",
			slog.String("event_id", evt.ID.String()),
			slog.String("alert_kind", string(payload.AlertKind)),
		)
		return nil
	}

	userLocale, err := s.lookupUserLocale(ctx, payload.UserID)
	if err != nil {
		return err
	}

	occurredAt := resolveAlertTimestamp(payload.OccurredAt, evt.OccurredAt, s.now)
	alertID := resolveAlertID(payload.AlertID, evt.ID)
	loc := s.resolvePreferredLocale(payload.Locale, userLocale)
	var result public.CreateInboxItemResult
	input := buildSecurityAlertInboxInput(payload, loc, occurredAt, alertID)
	if txErr := s.withGlobalTx(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var createErr error
		result, createErr = s.inbox.CreateTemplatedInboxItemInTx(txCtx, tx, input)
		return createErr
	}); txErr != nil {
		s.logger.ErrorContext(ctx, "notifications_security_alert_inbox_failed",
			slog.String("user_id", payload.UserID.String()),
			slog.String("alert_id", alertID.String()),
			slog.String("alert_kind", string(payload.AlertKind)),
			slog.String("error", txErr.Error()),
		)
		return txErr
	}
	s.logger.InfoContext(ctx, "notifications_security_alert_inbox_handled",
		slog.String("user_id", payload.UserID.String()),
		slog.String("alert_id", alertID.String()),
		slog.String("alert_kind", string(payload.AlertKind)),
		slog.String("outcome", string(result.Outcome)),
	)
	return nil
}

func (s *Service) withGlobalTx(ctx context.Context, fn func(context.Context, db.GlobalTx) error) error {
	if s.globalTx == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification transaction runner is not configured")
	}
	return s.globalTx.WithinGlobalTx(ctx, nil, fn)
}

func (s *Service) lookupUserLocale(ctx context.Context, userID uuid.UUID) (string, error) {
	if s.users == nil {
		return "", nil
	}
	user, err := s.users.GetUserByIDGlobal(ctx, iampub.UserIDFromUUID(userID))
	if err != nil {
		if isNotFoundError(err) {
			return "", nil
		}
		return "", err
	}
	return user.Locale, nil
}

func (s *Service) resolvePreferredLocale(primary, fallback string) string {
	if strings.TrimSpace(primary) != "" {
		return s.localeMatcher.Normalize(primary)
	}
	return s.localeMatcher.Normalize(fallback)
}

func (s *Service) drainTenantCleanup(
	ctx context.Context,
	deleteBatch func(context.Context, db.GlobalTx) (int64, error),
) (int64, error) {
	var total int64
	limit := int64(s.tenantCleanupBatchLimit)
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		var batch int64
		if err := s.withGlobalTx(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			var delErr error
			batch, delErr = deleteBatch(txCtx, tx)
			return delErr
		}); err != nil {
			return total, err
		}
		total += batch
		if batch < limit {
			return total, nil
		}
	}
}

func resolveUserID(payloadID uuid.UUID, subject string) uuid.UUID {
	if payloadID != uuid.Nil() {
		return payloadID
	}
	if strings.TrimSpace(subject) != "" {
		if parsed, err := iampub.ParseUserUUID(subject); err == nil {
			return parsed
		}
	}
	return uuid.Nil()
}

func resolveTenantID(payloadID, eventTenantID uuid.UUID, subject string) uuid.UUID {
	if payloadID != uuid.Nil() {
		return payloadID
	}
	if eventTenantID != uuid.Nil() {
		return eventTenantID
	}
	if strings.TrimSpace(subject) != "" {
		if parsed, err := iampub.ParseTenantUUID(subject); err == nil {
			return parsed
		}
	}
	return uuid.Nil()
}

func clampInt32(v int) int32 {
	if v <= 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v)
}

func resolveAlertTimestamp(payloadAt, evtAt time.Time, nowFn func() time.Time) time.Time {
	if !payloadAt.IsZero() {
		return payloadAt
	}
	if !evtAt.IsZero() {
		return evtAt
	}
	return nowFn()
}

func buildSecurityAlertInboxInput(
	payload iampub.SecurityAlertV1,
	loc string,
	occurredAt time.Time,
	alertID uuid.UUID,
) public.CreateTemplatedInboxItemInput {
	return public.CreateTemplatedInboxItemInput{
		RecipientUserID: payload.UserID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityWarning,
		Locale:          loc,
		DedupKey:        securityAlertDedupPrefix + alertID.String(),
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:      public.SecurityAlertKind(payload.AlertKind),
			Provider:       payload.Provider,
			NewEmailMasked: payload.NewEmailMasked,
			DeviceSummary:  payload.DeviceSummary,
			IPMasked:       payload.IPMasked,
			OccurredAtUTC:  occurredAt.UTC().Format(time.RFC3339),
		},
	}
}

func resolveAlertID(payloadID, evtID uuid.UUID) uuid.UUID {
	if payloadID != uuid.Nil() {
		return payloadID
	}
	if evtID != uuid.Nil() {
		return evtID
	}
	return uuid.NewV7()
}

func isNotFoundError(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Kind == apperr.KindNotFound
}
