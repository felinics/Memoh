package tenant

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	metricTenantActionScheduleDeletion = "schedule_deletion"
	metricTenantActionRestore          = "restore"
	metricTenantActionPurge            = "purge"
	maxExpiredTenantScanPageSize       = 500
)

// ScheduleTenantDeletion disables tenant access and queues irreversible deletion after the grace period,
// passing active tx directly to SPI DeleteTenant guards.
func (s *Service) ScheduleTenantDeletion(ctx context.Context, actor public.TenantActor) (public.Tenant, error) {
	if err := s.requireMultiTenant(ctx, "schedule_tenant_deletion"); err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionScheduleDeletion, metrics.OutcomeDenied)
		return public.Tenant{}, err
	}
	if s.jobs == nil || s.settings.TenantDeletionGrace <= 0 {
		return public.Tenant{}, shared.NotConfigured("tenant deletion scheduling")
	}
	if err := s.checkTenantDeletion(ctx, actor); err != nil {
		return public.Tenant{}, err
	}
	tenant, err := s.scheduleTenantDeletionTx(ctx, actor)
	if err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionScheduleDeletion, metrics.OutcomeError)
		return public.Tenant{}, err
	}
	s.metrics.RecordTenantLifecycle(ctx, metricTenantActionScheduleDeletion, metrics.OutcomeSuccess)
	return tenant, nil
}

func (s *Service) scheduleTenantDeletionTx(ctx context.Context, actor public.TenantActor) (public.Tenant, error) {
	var tenant public.Tenant
	err := s.withSteppedUpTenantTx(ctx, actor, func(txCtx context.Context, tx db.Tx) error {
		if lockErr := s.tenants.LockTenantLifecycle(txCtx, tx, actor.TenantID); lockErr != nil {
			return lockErr
		}
		locked, lockErr := s.lockTenant(txCtx, tx, actor.TenantID)
		if lockErr != nil {
			return lockErr
		}
		if ownerErr := s.requireOwnerPermission(txCtx, tx, actor, public.PermTenantDelete); ownerErr != nil {
			return ownerErr
		}
		tenantAgg := domain.RehydrateTenant(locked, nil)
		evt, schedErr := tenantAgg.ScheduleDeletion(s.settings.TenantDeletionGrace, s.clock.Now())
		if schedErr != nil {
			return schedErr
		}
		return s.middlewares.RunDeleteTenant(txCtx, tx, actor.TenantID, actor.ActorID, func(mwCtx context.Context) error {
			if ctxErr := mwCtx.Err(); ctxErr != nil {
				return ctxErr
			}
			var updErr error
			tenant, updErr = s.tenants.UpdateTenantStatus(txCtx, tx, actor.TenantID, tenantAgg.Record.Status, tenantAgg.Record.DeleteAfter, evt.ScheduledAt)
			if updErr != nil {
				return updErr
			}
			jobArgs := ports.TenantPurgeJobArgs{TenantID: actor.TenantID.UUID()}
			if _, insErr := s.jobs.InsertTx(txCtx, tx, jobArgs, &jobs.InsertOpts{ScheduledAt: *tenant.DeleteAfter}); insErr != nil {
				return insErr
			}
			if pubErr := s.events.PublishTx(txCtx, tx, events.Envelope{
				ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantDeletionScheduledV1,
				Scope: events.ScopeTenant, TenantID: actor.TenantID.UUID(), Subject: actor.TenantID.String(), Time: evt.ScheduledAt,
				Data: evt,
			}); pubErr != nil {
				return pubErr
			}
			return s.security.RecordTenantAudit(txCtx, tx, actor.TenantID, actor.ActorID, shared.AuditTenantDeletionScheduled, shared.AuditTargetTenant, actor.TenantID.String(), nil)
		})
	})
	return tenant, err
}

// RestoreTenant reactivates a pending tenant only while its owner can still intervene.
func (s *Service) RestoreTenant(ctx context.Context, actor public.TenantActor) (public.Tenant, error) {
	if err := s.requireMultiTenant(ctx, "restore_tenant"); err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionRestore, metrics.OutcomeDenied)
		return public.Tenant{}, err
	}
	if err := s.checkTenantActor(actor); err != nil {
		return public.Tenant{}, err
	}
	if s.events == nil {
		return public.Tenant{}, shared.NotConfigured("tenant deletion ports")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTenantDelete); err != nil {
		return public.Tenant{}, err
	}
	if ac, ok := authctx.FromContext(ctx); ok && ac.TenantID != actor.TenantID.UUID() {
		return public.Tenant{}, domain.TenantForbidden()
	}
	var out public.Tenant
	err := s.withSteppedUpTenantTx(ctx, actor, func(txCtx context.Context, tx db.Tx) error {
		tenant, getErr := s.tenants.GetTenantForUpdate(txCtx, tx, actor.TenantID)
		if getErr != nil {
			return getErr
		}
		if tenant.Status == public.TenantDeleted {
			return domain.TenantNotFound()
		}
		if ownerErr := s.requireOwnerPermission(txCtx, tx, actor, public.PermTenantDelete); ownerErr != nil {
			return ownerErr
		}
		tenantAgg := domain.RehydrateTenant(tenant, nil)
		evt, err := tenantAgg.Restore(s.clock.Now())
		if err != nil {
			return err
		}
		out, err = s.tenants.UpdateTenantStatus(txCtx, tx, actor.TenantID, tenantAgg.Record.Status, nil, evt.RestoredAt)
		if err != nil {
			return err
		}
		if err := s.events.PublishTx(txCtx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantRestoredV1,
			Scope: events.ScopeTenant, TenantID: actor.TenantID.UUID(), Subject: actor.TenantID.String(), Time: evt.RestoredAt,
			Data: evt,
		}); err != nil {
			return err
		}
		return s.security.RecordTenantAudit(txCtx, tx, actor.TenantID, actor.ActorID, shared.AuditTenantRestore, shared.AuditTargetTenant, actor.TenantID.String(), nil)
	})
	if err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionRestore, metrics.OutcomeError)
		return public.Tenant{}, err
	}
	s.metrics.RecordTenantLifecycle(ctx, metricTenantActionRestore, metrics.OutcomeSuccess)
	return out, nil
}

// PurgeExpiredTenant finalizes only a currently pending tenant whose deadline has passed.
func (s *Service) PurgeExpiredTenant(ctx context.Context, id public.TenantID) error {
	if s.tx == nil || s.tenants == nil || s.tenantPurge == nil || s.events == nil {
		return shared.NotConfigured("tenant purge")
	}
	var (
		purged          bool
		purgedAvatarKey string
	)
	err := s.tx.WithinTenantTx(ctx, id.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		var txErr error
		purged, purgedAvatarKey, txErr = s.purgeExpiredTenantTx(txCtx, tx, id)
		return txErr
	})
	if err != nil {
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionPurge, metrics.OutcomeError)
		return err
	}
	if purged {
		if purgedAvatarKey != "" && s.avatars != nil {
			s.avatars.DeleteBestEffort(ctx, purgedAvatarKey)
		}
		s.metrics.RecordTenantLifecycle(ctx, metricTenantActionPurge, metrics.OutcomeSuccess)
	}
	return nil
}

func (s *Service) purgeExpiredTenantTx(ctx context.Context, tx db.Tx, id public.TenantID) (bool, string, error) {
	tenant, err := s.tenants.GetTenantForUpdate(ctx, tx, id)
	if shared.HasCode(err, public.CodeTenantNotFound) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	now := s.clock.Now()
	tenantAgg := domain.RehydrateTenant(tenant, nil)
	if !tenantAgg.IsPurgeDue(now) {
		return false, "", nil
	}
	evt, err := tenantAgg.FinalizeDeletion(now)
	if err != nil {
		return false, "", err
	}
	if _, _, err = s.PersistTenantDeletion(ctx, tx, tenantAgg.Record, evt); err != nil {
		return false, "", err
	}
	if tenant.AvatarObjectKey != "" {
		if jobErr := s.enqueueAvatarDeleteTx(ctx, tx, tenant.AvatarObjectKey); jobErr != nil {
			return false, "", jobErr
		}
	}
	return true, tenant.AvatarObjectKey, nil
}

// ScanExpiredPendingDeletionTenants fetches one keyset-paginated page of PENDING_DELETION tenants whose
// delete_after deadline has elapsed so the periodic sweeper can re-enqueue any missed or discarded purges.
func (s *Service) ScanExpiredPendingDeletionTenants(
	ctx context.Context,
	now time.Time,
	cursor ports.TenantPurgeCursor,
	limit int,
) ([]public.TenantID, ports.TenantPurgeCursor, bool, error) {
	if s.tenantPurge == nil {
		return nil, cursor, false, shared.NotConfigured("tenant purge repository")
	}
	if limit <= 0 {
		return nil, cursor, false, nil
	}
	bounded := min(limit, maxExpiredTenantScanPageSize)
	// #nosec G115 -- bounded is clamped to [1, maxExpiredTenantScanPageSize].
	pageLimit := int32(bounded + 1)

	var cursorPtr *ports.TenantPurgeCursor
	if !cursor.DeleteAfter.IsZero() && cursor.TenantID != uuid.Nil() {
		cp := cursor
		cursorPtr = &cp
	}

	rows, err := s.listExpiredPendingDeletionTenantsGlobal(ctx, now, cursorPtr, pageLimit)
	if err != nil {
		return nil, cursor, false, err
	}
	hasMore := len(rows) > bounded
	if hasMore {
		rows = rows[:bounded]
	}
	if len(rows) == 0 {
		return nil, cursor, false, nil
	}
	ids := make([]public.TenantID, len(rows))
	for i, row := range rows {
		ids[i] = row.TenantID
	}
	last := rows[len(rows)-1]
	nextCursor := ports.TenantPurgeCursor{
		DeleteAfter: last.DeleteAfter,
		TenantID:    last.TenantID.UUID(),
	}
	return ids, nextCursor, hasMore, nil
}

func (s *Service) listExpiredPendingDeletionTenantsGlobal(
	ctx context.Context,
	now time.Time,
	cursor *ports.TenantPurgeCursor,
	limit int32,
) ([]ports.ExpiredPendingDeletionTenant, error) {
	if s.crossRead == nil {
		// Single-tenant deployments forbid ScheduleTenantDeletion; treat an omitted worker/admin reader as an empty scan.
		if s.settings.IsSingleTenant() {
			return nil, nil
		}
		return nil, shared.NotConfigured("tenant global reader")
	}
	var rows []ports.ExpiredPendingDeletionTenant
	err := s.crossRead.WithinCrossTenantRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var listErr error
		rows, listErr = s.tenantPurge.ListExpiredPendingDeletionTenants(txCtx, r, now, cursor, limit)
		return listErr
	})
	return rows, err
}

// PersistTenantDeletion marks the tenant DELETED, revokes keys/invitations, and publishes TenantDeletedV1 inside tx.
func (s *Service) PersistTenantDeletion(ctx context.Context, tx db.Tx, tenant public.Tenant, evt public.TenantDeletedV1) (public.Tenant, [][]byte, error) {
	out, err := s.tenants.UpdateTenantStatus(ctx, tx, tenant.ID, tenant.Status, tenant.DeleteAfter, evt.DeletedAt)
	if err != nil {
		return public.Tenant{}, nil, err
	}
	digests, err := s.tenantPurge.RevokeTenantCredentialsForDeletion(ctx, tx, tenant.ID, evt.DeletedAt)
	if err != nil {
		return public.Tenant{}, nil, err
	}
	if s.events != nil {
		err = s.events.PublishTx(ctx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantDeletedV1,
			Scope: events.ScopeTenant, TenantID: tenant.ID.UUID(), Subject: tenant.ID.String(), Time: evt.DeletedAt,
			Data: evt,
		})
	}
	return out, digests, err
}

func (s *Service) checkTenantDeletion(ctx context.Context, actor public.TenantActor) error {
	if err := s.checkTenantActor(actor); err != nil {
		return err
	}
	if s.events == nil || s.tenants == nil {
		return shared.NotConfigured("tenant deletion ports")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTenantDelete); err != nil {
		return err
	}
	if ac, ok := authctx.FromContext(ctx); ok && ac.TenantID != actor.TenantID.UUID() {
		return domain.TenantForbidden()
	}
	return nil
}

func (s *Service) withSteppedUpTenantTx(
	ctx context.Context,
	actor public.TenantActor,
	fn func(context.Context, db.Tx) error,
) error {
	sessionID, needsStepUp, err := s.resolveSteppedUpSession(ctx, actor)
	if err != nil {
		return err
	}
	if !needsStepUp {
		return s.tx.WithinTenantTx(ctx, actor.TenantID.UUID(), nil, fn)
	}
	return s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		if stepErr := s.verifyActiveSessionStepUp(txCtx, tx, actor.ActorID, sessionID); stepErr != nil {
			return stepErr
		}
		return db.WithTenantScope(txCtx, tx, actor.TenantID.UUID(), fn)
	})
}

func (s *Service) resolveSteppedUpSession(ctx context.Context, actor public.TenantActor) (uuid.UUID, bool, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return uuid.Nil(), false, nil
	}
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession || ac.TenantID != actor.TenantID.UUID() {
		return uuid.Nil(), false, domain.TenantForbidden()
	}
	if ac.SessionID == "" {
		return uuid.Nil(), false, domain.TenantForbidden()
	}
	id, err := public.ParseSessionUUID(ac.SessionID)
	if err != nil || ac.ActorID != actor.ActorID.UUID() {
		return uuid.Nil(), false, domain.TenantForbidden()
	}
	return id, true, nil
}

func (s *Service) verifyActiveSessionStepUp(ctx context.Context, tx db.GlobalTx, actorID public.UserID, sessionID uuid.UUID) error {
	user, err := s.sessions.LockActiveCustomer(ctx, tx, actorID)
	if err != nil {
		return err
	}
	return s.verifyLockedSessionStepUp(ctx, tx, user, sessionID)
}

func (s *Service) verifyLockedActorStepUp(ctx context.Context, tx db.GlobalTx, user public.User, lockErr error, sessionID uuid.UUID) error {
	if shared.HasCode(lockErr, public.CodeUserNotFound) || (lockErr == nil && user.Status != public.UserActive) {
		return apperr.New(apperr.KindUnauthenticated, public.CodeUserInactive, "account is not active")
	}
	if lockErr != nil {
		return lockErr
	}
	return s.verifyLockedSessionStepUp(ctx, tx, user, sessionID)
}

func (s *Service) verifyLockedSessionStepUp(ctx context.Context, tx db.GlobalTx, user public.User, sessionID uuid.UUID) error {
	session, err := s.sessions.LockLiveSession(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if session.UserID != user.ID {
		return apperr.New(apperr.KindUnauthenticated, public.CodeSessionNotFound, "session is not active")
	}
	return s.sessions.CheckSessionStepUp(ctx, tx, user.ID, session, s.clock.Now())
}
