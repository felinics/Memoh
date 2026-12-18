package team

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
	metricTeamActionScheduleDeletion = "schedule_deletion"
	metricTeamActionRestore          = "restore"
	metricTeamActionPurge            = "purge"
	maxExpiredTeamScanPageSize       = 500
)

// ScheduleTeamDeletion disables team access and queues irreversible deletion after the grace period,
// passing active tx directly to SPI DeleteTeam guards.
func (s *Service) ScheduleTeamDeletion(ctx context.Context, actor public.TeamActor) (public.Team, error) {
	if err := s.requireMultiTenant(ctx, "schedule_team_deletion"); err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionScheduleDeletion, metrics.OutcomeDenied)
		return public.Team{}, err
	}
	if s.jobs == nil || s.settings.TeamDeletionGrace <= 0 {
		return public.Team{}, shared.NotConfigured("team deletion scheduling")
	}
	if err := s.checkTeamDeletion(ctx, actor); err != nil {
		return public.Team{}, err
	}
	team, err := s.scheduleTeamDeletionTx(ctx, actor)
	if err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionScheduleDeletion, metrics.OutcomeError)
		return public.Team{}, err
	}
	s.metrics.RecordTeamLifecycle(ctx, metricTeamActionScheduleDeletion, metrics.OutcomeSuccess)
	return team, nil
}

func (s *Service) scheduleTeamDeletionTx(ctx context.Context, actor public.TeamActor) (public.Team, error) {
	var team public.Team
	err := s.withSteppedUpTeamTx(ctx, actor, func(txCtx context.Context, tx db.Tx) error {
		if lockErr := s.teams.LockTeamLifecycle(txCtx, tx, actor.TeamID); lockErr != nil {
			return lockErr
		}
		locked, lockErr := s.lockTeam(txCtx, tx, actor.TeamID)
		if lockErr != nil {
			return lockErr
		}
		if ownerErr := s.requireOwnerPermission(txCtx, tx, actor, public.PermTeamDelete); ownerErr != nil {
			return ownerErr
		}
		teamAgg := domain.RehydrateTeam(locked, nil)
		evt, schedErr := teamAgg.ScheduleDeletion(s.settings.TeamDeletionGrace, s.clock.Now())
		if schedErr != nil {
			return schedErr
		}
		return s.middlewares.RunDeleteTeam(txCtx, tx, actor.TeamID, actor.ActorID, func(mwCtx context.Context) error {
			if ctxErr := mwCtx.Err(); ctxErr != nil {
				return ctxErr
			}
			var updErr error
			team, updErr = s.teams.UpdateTeamStatus(txCtx, tx, actor.TeamID, teamAgg.Record.Status, teamAgg.Record.DeleteAfter, evt.ScheduledAt)
			if updErr != nil {
				return updErr
			}
			jobArgs := ports.TeamPurgeJobArgs{TeamID: actor.TeamID.UUID()}
			if _, insErr := s.jobs.InsertTx(txCtx, tx, jobArgs, &jobs.InsertOpts{ScheduledAt: *team.DeleteAfter}); insErr != nil {
				return insErr
			}
			if pubErr := s.events.PublishTx(txCtx, tx, events.Envelope{
				ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTeamDeletionScheduledV1,
				Scope: events.ScopeTenant, TeamID: actor.TeamID.UUID(), Subject: actor.TeamID.String(), Time: evt.ScheduledAt,
				Data: evt,
			}); pubErr != nil {
				return pubErr
			}
			return s.security.RecordTeamAudit(txCtx, tx, actor.TeamID, actor.ActorID, shared.AuditTeamDeletionScheduled, shared.AuditTargetTeam, actor.TeamID.String(), nil)
		})
	})
	return team, err
}

// RestoreTeam reactivates a pending team only while its owner can still intervene.
func (s *Service) RestoreTeam(ctx context.Context, actor public.TeamActor) (public.Team, error) {
	if err := s.requireMultiTenant(ctx, "restore_team"); err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionRestore, metrics.OutcomeDenied)
		return public.Team{}, err
	}
	if err := s.checkTeamActor(actor); err != nil {
		return public.Team{}, err
	}
	if s.events == nil {
		return public.Team{}, shared.NotConfigured("team deletion ports")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTeamDelete); err != nil {
		return public.Team{}, err
	}
	if ac, ok := authctx.FromContext(ctx); ok && ac.TeamID != actor.TeamID.UUID() {
		return public.Team{}, domain.TeamForbidden()
	}
	var out public.Team
	err := s.withSteppedUpTeamTx(ctx, actor, func(txCtx context.Context, tx db.Tx) error {
		team, getErr := s.teams.GetTeamForUpdate(txCtx, tx, actor.TeamID)
		if getErr != nil {
			return getErr
		}
		if team.Status == public.TeamDeleted {
			return domain.TeamNotFound()
		}
		if ownerErr := s.requireOwnerPermission(txCtx, tx, actor, public.PermTeamDelete); ownerErr != nil {
			return ownerErr
		}
		teamAgg := domain.RehydrateTeam(team, nil)
		evt, err := teamAgg.Restore(s.clock.Now())
		if err != nil {
			return err
		}
		out, err = s.teams.UpdateTeamStatus(txCtx, tx, actor.TeamID, teamAgg.Record.Status, nil, evt.RestoredAt)
		if err != nil {
			return err
		}
		if err := s.events.PublishTx(txCtx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTeamRestoredV1,
			Scope: events.ScopeTenant, TeamID: actor.TeamID.UUID(), Subject: actor.TeamID.String(), Time: evt.RestoredAt,
			Data: evt,
		}); err != nil {
			return err
		}
		return s.security.RecordTeamAudit(txCtx, tx, actor.TeamID, actor.ActorID, shared.AuditTeamRestore, shared.AuditTargetTeam, actor.TeamID.String(), nil)
	})
	if err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionRestore, metrics.OutcomeError)
		return public.Team{}, err
	}
	s.metrics.RecordTeamLifecycle(ctx, metricTeamActionRestore, metrics.OutcomeSuccess)
	return out, nil
}

// PurgeExpiredTeam finalizes only a currently pending team whose deadline has passed.
func (s *Service) PurgeExpiredTeam(ctx context.Context, id public.TeamID) error {
	if s.tx == nil || s.teams == nil || s.teamPurge == nil || s.events == nil {
		return shared.NotConfigured("team purge")
	}
	var purged bool
	err := s.tx.WithinTeamTx(ctx, id.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		purged = false
		team, err := s.teams.GetTeamForUpdate(txCtx, tx, id)
		if shared.HasCode(err, public.CodeTeamNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.clock.Now()
		teamAgg := domain.RehydrateTeam(team, nil)
		if !teamAgg.IsPurgeDue(now) {
			return nil
		}
		evt, err := teamAgg.FinalizeDeletion(now)
		if err != nil {
			return err
		}
		if _, _, err = s.PersistTeamDeletion(txCtx, tx, teamAgg.Record, evt); err != nil {
			return err
		}
		purged = true
		return nil
	})
	if err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionPurge, metrics.OutcomeError)
		return err
	}
	if purged {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionPurge, metrics.OutcomeSuccess)
	}
	return nil
}

// ScanExpiredPendingDeletionTeams fetches one keyset-paginated page of PENDING_DELETION teams whose
// delete_after deadline has elapsed so the periodic sweeper can re-enqueue any missed or discarded purges.
func (s *Service) ScanExpiredPendingDeletionTeams(
	ctx context.Context,
	now time.Time,
	cursor ports.TeamPurgeCursor,
	limit int,
) ([]public.TeamID, ports.TeamPurgeCursor, bool, error) {
	if s.teamPurge == nil {
		return nil, cursor, false, shared.NotConfigured("team purge repository")
	}
	if limit <= 0 {
		return nil, cursor, false, nil
	}
	bounded := min(limit, maxExpiredTeamScanPageSize)
	// #nosec G115 -- bounded is clamped to [1, maxExpiredTeamScanPageSize].
	pageLimit := int32(bounded + 1)

	var cursorPtr *ports.TeamPurgeCursor
	if !cursor.DeleteAfter.IsZero() && cursor.TeamID != uuid.Nil() {
		cp := cursor
		cursorPtr = &cp
	}

	rows, err := s.listExpiredPendingDeletionTeamsGlobal(ctx, now, cursorPtr, pageLimit)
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
	ids := make([]public.TeamID, len(rows))
	for i, row := range rows {
		ids[i] = row.TeamID
	}
	last := rows[len(rows)-1]
	nextCursor := ports.TeamPurgeCursor{
		DeleteAfter: last.DeleteAfter,
		TeamID:      last.TeamID.UUID(),
	}
	return ids, nextCursor, hasMore, nil
}

func (s *Service) listExpiredPendingDeletionTeamsGlobal(
	ctx context.Context,
	now time.Time,
	cursor *ports.TeamPurgeCursor,
	limit int32,
) ([]ports.ExpiredPendingDeletionTeam, error) {
	if s.crossRead == nil {
		// Single-tenant deployments forbid ScheduleTeamDeletion; treat an omitted worker/admin reader as an empty scan.
		if s.settings.IsSingleTenant() {
			return nil, nil
		}
		return nil, shared.NotConfigured("team global reader")
	}
	var rows []ports.ExpiredPendingDeletionTeam
	err := s.crossRead.WithinCrossTenantRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var listErr error
		rows, listErr = s.teamPurge.ListExpiredPendingDeletionTeams(txCtx, r, now, cursor, limit)
		return listErr
	})
	return rows, err
}

// PersistTeamDeletion marks the team DELETED, revokes keys/invitations, and publishes TeamDeletedV1 inside tx.
func (s *Service) PersistTeamDeletion(ctx context.Context, tx db.Tx, team public.Team, evt public.TeamDeletedV1) (public.Team, [][]byte, error) {
	out, err := s.teams.UpdateTeamStatus(ctx, tx, team.ID, team.Status, team.DeleteAfter, evt.DeletedAt)
	if err != nil {
		return public.Team{}, nil, err
	}
	digests, err := s.teamPurge.RevokeTeamCredentialsForDeletion(ctx, tx, team.ID, evt.DeletedAt)
	if err != nil {
		return public.Team{}, nil, err
	}
	if s.events != nil {
		err = s.events.PublishTx(ctx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTeamDeletedV1,
			Scope: events.ScopeTenant, TeamID: team.ID.UUID(), Subject: team.ID.String(), Time: evt.DeletedAt,
			Data: evt,
		})
	}
	return out, digests, err
}

func (s *Service) checkTeamDeletion(ctx context.Context, actor public.TeamActor) error {
	if err := s.checkTeamActor(actor); err != nil {
		return err
	}
	if s.events == nil || s.teams == nil {
		return shared.NotConfigured("team deletion ports")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTeamDelete); err != nil {
		return err
	}
	if ac, ok := authctx.FromContext(ctx); ok && ac.TeamID != actor.TeamID.UUID() {
		return domain.TeamForbidden()
	}
	return nil
}

func (s *Service) withSteppedUpTeamTx(
	ctx context.Context,
	actor public.TeamActor,
	fn func(context.Context, db.Tx) error,
) error {
	sessionID, needsStepUp, err := s.resolveSteppedUpSession(ctx, actor)
	if err != nil {
		return err
	}
	if !needsStepUp {
		return s.tx.WithinTeamTx(ctx, actor.TeamID.UUID(), nil, fn)
	}
	return s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		if stepErr := s.verifyActiveSessionStepUp(txCtx, tx, actor.ActorID, sessionID); stepErr != nil {
			return stepErr
		}
		return db.WithTeamScope(txCtx, tx, actor.TeamID.UUID(), fn)
	})
}

func (s *Service) resolveSteppedUpSession(ctx context.Context, actor public.TeamActor) (uuid.UUID, bool, error) {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return uuid.Nil(), false, nil
	}
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession || ac.TeamID != actor.TeamID.UUID() {
		return uuid.Nil(), false, domain.TeamForbidden()
	}
	if ac.SessionID == "" {
		return uuid.Nil(), false, domain.TeamForbidden()
	}
	id, err := uuid.Parse(ac.SessionID)
	if err != nil || id == uuid.Nil() || ac.ActorID != actor.ActorID.UUID() {
		return uuid.Nil(), false, domain.TeamForbidden()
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
