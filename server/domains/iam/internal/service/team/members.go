package team

import (
	"context"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// GetTeamMembership explicitly looks up the customer's membership in the requested team.
func (s *Service) GetTeamMembership(ctx context.Context, in public.TeamActor) (public.Membership, error) {
	var out public.Membership
	err := s.withTeamRead(ctx, in, func(txCtx context.Context, tx db.Reader, team public.Team) error {
		member, err := s.teamMembers.GetTeamMember(txCtx, tx, in.TeamID, in.ActorID)
		out = public.Membership{Team: team, Member: member}
		return err
	})
	if err != nil {
		return public.Membership{}, err
	}
	return out, nil
}

// ListTeamMembers returns a filtered, keyset-paginated page of team members to a caller with PermMemberRead.
func (s *Service) ListTeamMembers(ctx context.Context, in public.ListTeamMembersInput) (public.ListTeamMembersResult, error) {
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultTeamListPageSize, maxTeamListPageSize)
	if err != nil {
		return public.ListTeamMembersResult{}, err
	}
	roleStrings, err := normalizeRoleFilter(in.Roles)
	if err != nil {
		return public.ListTeamMembersResult{}, err
	}
	trimmedQuery := strings.TrimSpace(in.Query)
	digest := pagination.NewFilterHasher().
		StringSet("roles", roleStrings).
		String("query", trimmedQuery).
		Hex()
	baseFilter := ports.ListTeamMembersFilter{
		TeamID:    in.TeamID,
		Roles:     roleStrings,
		QueryLike: pagination.EscapeLike(trimmedQuery),
		Limit:     pageSize + 1,
	}

	page, err := paginateTeamRead(ctx, s, teamCursorPageSpec[public.TeamMember]{
		actor:        in.TeamActor,
		perm:         public.PermMemberRead,
		procedure:    procListTeamMembers,
		sortField:    "joined_at",
		sortDir:      pagination.SortAsc,
		filterDigest: digest,
		pageToken:    in.PageToken,
		pageSize:     pageSize,
		fetch: func(txCtx context.Context, tx db.Reader, cursorTs *time.Time, cursorID *uuid.UUID, backward bool) ([]public.TeamMember, error) {
			f := baseFilter
			f.CursorTs, f.CursorUserID, f.Backward = cursorTs, cursorID, backward
			return s.teamMembers.ListTeamMembersPaginated(txCtx, tx, f)
		},
		cursorFor: func(m public.TeamMember) pagination.Cursor {
			return pagination.TimeUUIDCursor(m.JoinedAt, m.UserID.UUID())
		},
	})
	if err != nil {
		return public.ListTeamMembersResult{}, err
	}
	return public.ListTeamMembersResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// UpdateMemberRole changes an ordinary member's role via SPI TeamRolePolicy with PAT scope enforcement.
func (s *Service) UpdateMemberRole(ctx context.Context, in public.UpdateMemberRoleInput) (public.TeamMember, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "user_id and a valid non-OWNER team role are required")
	if in.UserID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !s.policy.ValidOrdinaryTeamRole(in.Role) {
		v.Add("role", apperr.ViolationInvalidEnum, "a valid non-OWNER team role is required")
	}
	if err := v.Err(); err != nil {
		return public.TeamMember{}, err
	}
	var changed public.TeamMember
	err := s.withLockedTeam(ctx, in.TeamActor, func(txCtx context.Context, tx db.Tx, team public.Team) error {
		teamAgg, err := s.loadTeamAggregate(txCtx, tx, team)
		if err != nil {
			return err
		}
		if permErr := s.requireMemberPermissionOnAgg(txCtx, teamAgg, in.ActorID, public.PermMemberManage); permErr != nil {
			return permErr
		}
		existing, ok := teamAgg.Member(in.UserID)
		if ok && existing.Role == in.Role {
			changed = existing
			return nil
		}
		updated, err := teamAgg.ChangeMemberRole(in.UserID, in.Role)
		if err != nil {
			return err
		}
		changed, err = s.teamMembers.UpdateTeamMemberRole(txCtx, tx, in.TeamID, in.UserID, updated.Role)
		if err != nil {
			return err
		}
		return s.security.RecordTeamAudit(txCtx, tx, in.TeamID, in.ActorID, shared.AuditMemberUpdateRole, shared.AuditTargetUser, in.UserID.String(), map[string]any{
			"old_role": existing.Role,
			"new_role": in.Role,
		})
	})
	if err != nil {
		return public.TeamMember{}, err
	}
	return changed, nil
}

// RemoveMember removes an ordinary member with current PermMemberManage permission (enforcing PAT scope upper bound).
func (s *Service) RemoveMember(ctx context.Context, in public.TeamMemberInput) error {
	if in.UserID.IsZero() {
		return domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	return s.withLockedTeam(ctx, in.TeamActor, func(txCtx context.Context, tx db.Tx, team public.Team) error {
		teamAgg, err := s.loadTeamAggregate(txCtx, tx, team)
		if err != nil {
			return err
		}
		if permErr := s.requireMemberPermissionOnAgg(txCtx, teamAgg, in.ActorID, public.PermMemberManage); permErr != nil {
			return permErr
		}
		if _, err := teamAgg.RemoveMember(in.UserID); err != nil {
			return err
		}
		return s.RemoveMemberTx(txCtx, tx, in.TeamActor, in.UserID, shared.AuditMemberRemove)
	})
}

// LeaveTeam removes the caller's own membership unless they are the last owner.
func (s *Service) LeaveTeam(ctx context.Context, in public.TeamActor) error {
	if err := s.requireMultiTenant(ctx, "leave_team"); err != nil {
		return err
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTeamRead); err != nil {
		return err
	}
	return s.withLockedTeam(ctx, in, func(txCtx context.Context, tx db.Tx, team public.Team) error {
		teamAgg, err := s.loadTeamAggregate(txCtx, tx, team)
		if err != nil {
			return err
		}
		if _, err := teamAgg.Leave(in.ActorID); err != nil {
			return err
		}
		return s.RemoveMemberTx(txCtx, tx, in, in.ActorID, shared.AuditMemberLeave)
	})
}

// RemoveMemberTx deletes a team membership and emits a team audit event inside tx.
func (s *Service) RemoveMemberTx(ctx context.Context, tx db.Tx, in public.TeamActor, id public.UserID, action string) error {
	if _, err := s.teamMembers.DeleteTeamMember(ctx, tx, in.TeamID, id); err != nil {
		return err
	}
	return s.security.RecordTeamAudit(ctx, tx, in.TeamID, in.ActorID, action, shared.AuditTargetUser, id.String(), nil)
}

// TransferOwnership swaps member roles inside the locked team transaction, passing active tx to SPI guards.
func (s *Service) TransferOwnership(ctx context.Context, in public.TeamMemberInput) (public.TeamMember, error) {
	if in.UserID.IsZero() {
		return public.TeamMember{}, domain.FieldError("user_id", apperr.ViolationRequired, "new owner user_id is required")
	}
	if in.UserID == in.ActorID {
		return public.TeamMember{}, domain.FieldError("user_id", apperr.ViolationConflict, "a different new owner is required")
	}
	if err := s.checkTeamActor(in.TeamActor); err != nil {
		return public.TeamMember{}, err
	}
	if s.users == nil || s.sessions == nil {
		return public.TeamMember{}, shared.NotConfigured("user and session repositories")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTeamTransfer); err != nil {
		return public.TeamMember{}, err
	}

	sessionID, needsStepUp, err := s.resolveSteppedUpSession(ctx, in.TeamActor)
	if err != nil {
		return public.TeamMember{}, err
	}

	var owner public.TeamMember
	if needsStepUp {
		err = s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			actorUser, actorErr, targetUser, targetErr, lockErr := s.lockTransferParticipants(txCtx, tx, in.ActorID, in.UserID)
			if lockErr != nil {
				return lockErr
			}
			if stepErr := s.verifyLockedActorStepUp(txCtx, tx, actorUser, actorErr, sessionID); stepErr != nil {
				return stepErr
			}
			return db.WithTeamScope(txCtx, tx, in.TeamID.UUID(), func(teamCtx context.Context, teamTx db.Tx) error {
				var txErr error
				owner, txErr = s.transferOwnershipTx(teamCtx, teamTx, in, targetUser, targetErr)
				return txErr
			})
		})
	} else {
		err = s.tx.WithinTeamTx(ctx, in.TeamID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			_, _, targetUser, targetErr, lockErr := s.lockTransferParticipants(txCtx, tx, in.ActorID, in.UserID)
			if lockErr != nil {
				return lockErr
			}
			var txErr error
			owner, txErr = s.transferOwnershipTx(txCtx, tx, in, targetUser, targetErr)
			return txErr
		})
	}
	if err != nil {
		return public.TeamMember{}, err
	}
	return owner, nil
}

// lockTransferParticipants acquires the owner-pair advisory lock and both iam_users row locks
// in deterministic UUID order BEFORE any session or team lock to prevent AB-BA deadlocks with
// account erasure, invitation acceptance, and opposite-direction transfers.
func (s *Service) lockTransferParticipants(
	ctx context.Context,
	tx db.WriteTx,
	actorID, targetID public.UserID,
) (public.User, error, public.User, error, error) {
	if err := s.lockTeamOwnerPair(ctx, tx, actorID, targetID); err != nil {
		return public.User{}, nil, public.User{}, nil, err
	}
	first, second := actorID, targetID
	swapped := false
	if targetID.String() < actorID.String() {
		first, second = targetID, actorID
		swapped = true
	}
	u1, err1 := s.users.LockCustomer(ctx, tx, first)
	if err1 != nil && !shared.HasCode(err1, public.CodeUserNotFound) {
		return public.User{}, nil, public.User{}, nil, err1
	}
	u2, err2 := s.users.LockCustomer(ctx, tx, second)
	if err2 != nil && !shared.HasCode(err2, public.CodeUserNotFound) {
		return public.User{}, nil, public.User{}, nil, err2
	}
	if swapped {
		return u2, err2, u1, err1, nil
	}
	return u1, err1, u2, err2, nil
}

func (s *Service) transferOwnershipTx(
	txCtx context.Context,
	tx db.Tx,
	in public.TeamMemberInput,
	targetUser public.User,
	targetErr error,
) (public.TeamMember, error) {
	if lockErr := s.teams.LockTeamLifecycle(txCtx, tx, in.TeamID); lockErr != nil {
		return public.TeamMember{}, lockErr
	}
	team, err := s.lockTeam(txCtx, tx, in.TeamID)
	if err != nil {
		return public.TeamMember{}, err
	}
	teamAgg, err := s.loadTeamAggregate(txCtx, tx, team)
	if err != nil {
		return public.TeamMember{}, err
	}
	if permErr := s.requireMemberPermissionOnAgg(txCtx, teamAgg, in.ActorID, public.PermTeamTransfer); permErr != nil {
		return public.TeamMember{}, permErr
	}
	if targetErr != nil {
		return public.TeamMember{}, targetErr
	}
	if activeErr := domain.RehydrateUser(targetUser, domain.EnrolledFactors{}).RequireActive(); activeErr != nil {
		return public.TeamMember{}, activeErr
	}
	demoted, promoted, evt, err := teamAgg.TransferOwnership(in.ActorID, in.UserID, s.clock.Now())
	if err != nil {
		return public.TeamMember{}, err
	}
	toOwnerTeamIDs, err := s.enforceTransferOwnershipQuotaTx(txCtx, tx, in.UserID)
	if err != nil {
		return public.TeamMember{}, err
	}
	var owner public.TeamMember
	err = s.middlewares.RunTransferOwnership(txCtx, tx, in.TeamID, in.ActorID, in.UserID, toOwnerTeamIDs, func(mwCtx context.Context) error {
		if ctxErr := mwCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		var persistErr error
		owner, persistErr = s.persistOwnershipTransferTx(txCtx, tx, in, demoted, promoted, evt)
		return persistErr
	})
	return owner, err
}

func (s *Service) enforceTransferOwnershipQuotaTx(
	txCtx context.Context,
	tx db.Tx,
	newOwnerID public.UserID,
) ([]public.TeamID, error) {
	var toOwnerTeamIDs []public.TeamID
	if listErr := db.WithActorScope(txCtx, tx, newOwnerID.UUID(), func(aCtx context.Context) error {
		var qErr error
		toOwnerTeamIDs, qErr = s.teamMembers.ListOwnedActiveTeamIDsInTx(aCtx, tx, newOwnerID, s.policy.OwnerRoles())
		return qErr
	}); listErr != nil {
		return nil, listErr
	}
	if s.settings.MaxTeamsPerUser > 0 && len(toOwnerTeamIDs) >= s.settings.MaxTeamsPerUser {
		return nil, apperr.New(apperr.KindPermissionDenied, public.CodeTeamForbidden, "maximum owned teams limit reached")
	}
	return toOwnerTeamIDs, nil
}

func (s *Service) persistOwnershipTransferTx(
	txCtx context.Context,
	tx db.Tx,
	in public.TeamMemberInput,
	demoted public.TeamMember,
	promoted public.TeamMember,
	evt public.TeamOwnershipTransferredV1,
) (public.TeamMember, error) {
	owner, updErr := s.teamMembers.UpdateTeamMemberRole(txCtx, tx, in.TeamID, promoted.UserID, promoted.Role)
	if updErr != nil {
		return public.TeamMember{}, updErr
	}
	if _, demoteErr := s.teamMembers.UpdateTeamMemberRole(txCtx, tx, in.TeamID, demoted.UserID, demoted.Role); demoteErr != nil {
		return public.TeamMember{}, demoteErr
	}
	if s.events != nil {
		if pubErr := s.events.PublishTx(txCtx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTeamOwnershipTransferredV1,
			Scope: events.ScopeTenant, TeamID: in.TeamID.UUID(), Subject: in.TeamID.String(), Time: evt.TransferredAt,
			Data: evt,
		}); pubErr != nil {
			return public.TeamMember{}, pubErr
		}
	}
	if auditErr := s.security.RecordTeamAudit(txCtx, tx, in.TeamID, in.ActorID, shared.AuditTeamTransferOwnership, shared.AuditTargetUser, in.UserID.String(), nil); auditErr != nil {
		return public.TeamMember{}, auditErr
	}
	return owner, nil
}

// AddMemberToExistingTeamTx adds userID to an existing ACTIVE team inside an already-scoped team tx.
// Used by single-tenant OPEN admission to enroll new users into the default workspace without creating personal teams.
func (s *Service) AddMemberToExistingTeamTx(
	ctx context.Context,
	tx db.Tx,
	teamID public.TeamID,
	userID public.UserID,
	role public.Role,
	now time.Time,
) (public.Membership, error) {
	if s.teams == nil || s.teamMembers == nil {
		return public.Membership{}, shared.NotConfigured("team database ports")
	}
	team, err := s.lockTeam(ctx, tx, teamID)
	if err != nil {
		return public.Membership{}, err
	}
	member, err := s.teamMembers.GetTeamMember(ctx, tx, teamID, userID)
	if shared.HasCode(err, public.CodeMemberNotFound) {
		teamAgg, loadErr := s.loadTeamAggregate(ctx, tx, team)
		if loadErr != nil {
			return public.Membership{}, loadErr
		}
		candidate, evt, domErr := teamAgg.AddMember(userID, role, now)
		if domErr != nil {
			return public.Membership{}, domErr
		}
		member, err = s.persistAddedMember(ctx, tx, candidate, evt)
	}
	if err != nil {
		return public.Membership{}, err
	}
	return public.Membership{Team: team, Member: member}, nil
}

func (s *Service) persistAddedMember(ctx context.Context, tx db.Tx, in public.TeamMember, evt public.TeamMemberAddedV1) (public.TeamMember, error) {
	member, err := s.teamMembers.InsertTeamMember(ctx, tx, in)
	if err != nil || s.events == nil {
		return member, err
	}
	return member, s.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTeamMemberAddedV1,
		Scope: events.ScopeTenant, TeamID: member.TeamID.UUID(), Subject: member.UserID.String(), Time: evt.JoinedAt,
		Data: evt,
	})
}
